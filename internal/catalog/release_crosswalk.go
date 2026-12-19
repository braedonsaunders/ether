package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/store"
)

var tvdbAired = core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderAired}

const releaseCrosswalkVersion = 4

func init() {
	// Keep this derived cache separate from episode identities and rating keys.
	store.Register("catalog", 99, `
CREATE TABLE catalog_release_crosswalk (
 show_key INTEGER NOT NULL,
 provider TEXT NOT NULL,
 order_kind TEXT NOT NULL,
 fetched_at INTEGER NOT NULL,
 payload TEXT NOT NULL,
 PRIMARY KEY(show_key,provider,order_kind)
);`)
}

type crosswalkEpisode struct {
	Number   core.EpisodeNumber
	Scene    core.EpisodeNumber
	Title    string
	Date     string
	Absolute int
}

type releaseCrosswalk struct {
	Version       int
	Episodes      []crosswalkEpisode
	SceneEpisodes []crosswalkEpisode
	Different     bool
}

func crosswalkOrder(order core.EpisodeOrder) bool {
	return order.Source != "" && order.Source != core.MetadataManual &&
		!(order.Source == core.MetadataTVDB && (order.Kind == core.OrderAired || order.Kind == "official"))
}

// ReleaseCrosswalk reads the last published translation. Only metadata refresh
// jobs can replace it.
func (c *Catalog) ReleaseCrosswalk(ctx context.Context, showKey core.RatingKey, req core.SearchRequest, _ bool) (core.ReleaseNumbering, error) {
	order := req.EffectiveEpisodeOrder()
	if !crosswalkOrder(order) || req.ManualQuery != "" {
		return core.ReleaseNumbering{}, nil
	}
	scene := c.metadataSources.Get(core.MetadataTVDB)
	unknown := core.ReleaseNumbering{}
	if order != tmdbAired {
		unknown = core.ReleaseNumbering{Explicit: true, PackTargetsKnown: true, Crosswalk: &core.EpisodeCrosswalkMatch{}}
	}
	if showKey.Kind() != core.KindShow || scene == nil || !scene.Configured() {
		return unknown, nil
	}
	ctx = c.bindOrderAccount(ctx, c.metadataSources.Get(order.Source))
	if err := c.checkOrderAccount(ctx, order.Source); err != nil {
		return unknown, nil
	}
	walk, _, err := c.readReleaseCrosswalk(ctx, showKey, order)
	if err != nil || walk.Version != releaseCrosswalkVersion || len(walk.Episodes) == 0 {
		return unknown, err
	}
	numbering := walk.numbering(req)
	if order != tmdbAired && numbering.Crosswalk == nil {
		for _, ep := range walk.Episodes {
			if ep.Number == (core.EpisodeNumber{Season: req.Season, Episode: req.Episode}) && ep.Scene == ep.Number {
				return numbering, nil
			}
		}
		return unknown, nil
	}
	return numbering, nil
}

func (c *Catalog) readReleaseCrosswalk(ctx context.Context, show core.RatingKey, order core.EpisodeOrder) (releaseCrosswalk, bool, error) {
	var walk releaseCrosswalk
	var payload string
	var stamp int64
	err := c.db.QueryRowContext(ctx, `SELECT fetched_at,payload FROM catalog_release_crosswalk
 WHERE show_key=? AND provider=? AND order_kind=? AND account_scope=?`, show, order.Source, order.Kind, orderAccountScope(ctx)).Scan(&stamp, &payload)
	if errors.Is(err, sql.ErrNoRows) {
		return walk, false, nil
	}
	if err != nil {
		return walk, false, err
	}
	err = json.Unmarshal([]byte(payload), &walk)
	return walk, err == nil && walk.Version == releaseCrosswalkVersion && c.orderFresh(stamp), err
}

func (c *Catalog) ensureReleaseCrosswalk(ctx context.Context, show *core.Title, order core.EpisodeOrder) (releaseCrosswalk, error) {
	scene := c.metadataSources.Get(core.MetadataTVDB)
	display := c.metadataSources.Get(order.Source)
	if !crosswalkOrder(order) || scene == nil || display == nil || !scene.Configured() || !display.Configured() {
		return releaseCrosswalk{}, nil
	}
	fresh := core.MetadataRefreshRequested(ctx)
	if walk, found, err := c.readReleaseCrosswalk(ctx, show.Key, order); err != nil || found && !fresh {
		return walk, err
	}
	return c.crosswalkFlights.Do(ctx, orderFetchKey{show.Key, order, -1}, func(ctx context.Context) (releaseCrosswalk, error) {
		if walk, found, err := c.readReleaseCrosswalk(ctx, show.Key, order); err != nil || found && !fresh {
			return walk, err
		}
		sceneRef, err := c.providerShow(ctx, show, scene)
		var walk releaseCrosswalk
		switch {
		case errors.Is(err, core.ErrNotFound):
			// Cache a missing provider link until metadata is due for refresh.
		case err != nil:
			return walk, err
		default:
			aired, seasons, bySeason, err := crosswalkEpisodes(ctx, scene, sceneRef, tvdbAired)
			if err != nil {
				return walk, err
			}
			// Publish the independently named TVDB layout without changing
			// the selected order. A TVDB GUID then joins the identity by
			// key; it does not rely on the release crosswalk's date/title.
			named := c.bindOrderAccount(ctx, scene)
			named = context.WithValue(named, publishResolvedOrderKey{}, nil)
			named = context.WithValue(named, editOrderOverrideKey{}, nil)
			if err := c.storeOrderTree(named, show, tvdbAired, seasons, bySeason); err != nil {
				return walk, err
			}
			layout, exists, err := c.readEpisodeLayout(ctx, show, order)
			if err != nil {
				return walk, err
			}
			if exists && watchLayoutComplete(layout) {
				shown := make([]core.EpisodeDetail, 0, len(layout.Episodes))
				for _, ep := range layout.Episodes {
					date := ""
					if !ep.AirDate.IsZero() {
						date = ep.AirDate.Format(time.DateOnly)
					}
					shown = append(shown, core.EpisodeDetail{IDs: ep.IDs, Season: ep.Season, Episode: ep.Episode,
						Absolute: ep.Absolute, Title: ep.Title, AirDate: date})
				}
				walk = buildReleaseCrosswalk(shown, aired, order == tmdbAired)
			}
		}
		walk.Version = releaseCrosswalkVersion
		payload, err := json.Marshal(walk)
		if err != nil {
			return releaseCrosswalk{}, err
		}
		if err := c.checkOrderAccount(ctx, order.Source); err != nil {
			return releaseCrosswalk{}, err
		}
		_, err = c.db.ExecContext(ctx, `INSERT INTO catalog_release_crosswalk(show_key,provider,order_kind,fetched_at,payload,account_scope)
 VALUES(?,?,?,?,?,?) ON CONFLICT(show_key,provider,order_kind) DO UPDATE SET fetched_at=excluded.fetched_at,payload=excluded.payload,account_scope=excluded.account_scope`,
			show.Key, order.Source, order.Kind, c.now().Unix(), string(payload), orderAccountScope(ctx))
		return walk, err
	})
}

func crosswalkEpisodes(ctx context.Context, source core.MetadataSource, ref core.ProviderRef, order core.EpisodeOrder) ([]core.EpisodeDetail, []core.SeasonSummary, map[int][]core.EpisodeDetail, error) {
	seasons, err := source.Seasons(ctx, ref, order)
	if err != nil {
		return nil, nil, nil, err
	}
	var out []core.EpisodeDetail
	bySeason := make(map[int][]core.EpisodeDetail, len(seasons))
	numbers := map[core.EpisodeNumber]bool{}
	for _, season := range seasons {
		episodes, err := core.MetadataSeasonEpisodes(ctx, source, ref, order, season)
		if err != nil {
			return nil, nil, nil, err
		}
		bySeason[season.Season] = episodes
		for _, ep := range episodes {
			n := numberOf(ep)
			if n.Season != season.Season || numbers[n] {
				return nil, nil, nil, core.ErrMetadataIdentity
			}
			numbers[n] = true
			out = append(out, ep)
		}
	}
	slices.SortFunc(out, func(a, b core.EpisodeDetail) int {
		if a.Season != b.Season {
			return a.Season - b.Season
		}
		return a.Episode - b.Episode
	})
	return out, seasons, bySeason, nil
}

func numberOf(ep core.EpisodeDetail) core.EpisodeNumber {
	return core.EpisodeNumber{Season: ep.Season, Episode: ep.Episode}
}

func buildReleaseCrosswalk(shown, aired []core.EpisodeDetail, inferAbsolute bool) releaseCrosswalk {
	if len(shown) == 0 || len(aired) == 0 {
		return releaseCrosswalk{}
	}
	walk := releaseCrosswalk{Different: len(shown) != len(aired)}
	for _, ep := range aired {
		walk.SceneEpisodes = append(walk.SceneEpisodes, crosswalkEpisode{Number: numberOf(ep), Title: ep.Title, Date: ep.AirDate})
	}
	matched, used := map[int]int{}, map[int]bool{}
	// Every tier requires a unique match in both directions. A provider
	// episode ID (when supplied) is stronger than any presentation field.
	match := func(left, right func(int) string, compatible func(int, int) bool) {
		leftCounts, rightSlots := map[string]int{}, map[string][]int{}
		for i := range shown {
			leftCounts[left(i)]++
		}
		for j := range aired {
			key := right(j)
			rightSlots[key] = append(rightSlots[key], j)
		}
		for i := range shown {
			key := left(i)
			slots := rightSlots[key]
			if _, exists := matched[i]; exists || key == "" || leftCounts[key] != 1 || len(slots) != 1 {
				continue
			}
			j := slots[0]
			if !used[j] && compatible(i, j) {
				matched[i], used[j] = j, true
			}
		}
	}
	compatible := func(i, j int) bool { return compatibleEpisodeIDs(shown[i].IDs, aired[j].IDs) }
	tvdbID := func(ep core.EpisodeDetail) string {
		if ep.IDs.TVDB > 0 {
			return strconv.FormatInt(ep.IDs.TVDB, 10)
		}
		return ""
	}
	match(func(i int) string { return tvdbID(shown[i]) }, func(j int) string { return tvdbID(aired[j]) }, compatible)
	name := func(ep core.EpisodeDetail) string { return releaseparse.NormalizeTitle(ep.Title) }
	day := func(ep core.EpisodeDetail) string {
		if _, err := time.Parse(time.DateOnly, ep.AirDate); err == nil {
			return ep.AirDate
		}
		return ""
	}
	dateAndName := func(ep core.EpisodeDetail) string {
		if d, n := day(ep), name(ep); d != "" && n != "" {
			return d + " " + n
		}
		return ""
	}
	match(func(i int) string { return dateAndName(shown[i]) }, func(j int) string { return dateAndName(aired[j]) }, compatible)
	for i, ep := range shown {
		row := crosswalkEpisode{Number: numberOf(ep), Title: ep.Title, Date: day(ep)}
		if j, ok := matched[i]; ok {
			row.Scene = numberOf(aired[j])
			row.Absolute = aired[j].Absolute
		}
		walk.Different = walk.Different || row.Number != row.Scene
		walk.Episodes = append(walk.Episodes, row)
	}
	return walk
}

// matchSameSeasonNumbers pairs regular seasons with identical coordinates
// and compatible IDs when the existing matches support the shared order.
func matchSameSeasonNumbers(shown, aired []core.EpisodeDetail, matched map[int]int, dateOnly map[int]bool, compatible func(int, int) bool) {
	index := func(eps []core.EpisodeDetail) (map[int]map[core.EpisodeNumber]int, map[int]bool) {
		seasons, repeated := map[int]map[core.EpisodeNumber]int{}, map[int]bool{}
		for i, ep := range eps {
			n := numberOf(ep)
			if seasons[n.Season] == nil {
				seasons[n.Season] = map[core.EpisodeNumber]int{}
			}
			if _, ok := seasons[n.Season][n]; ok {
				repeated[n.Season] = true
			}
			seasons[n.Season][n] = i
		}
		return seasons, repeated
	}
	shownSeasons, shownRepeated := index(shown)
	airedSeasons, airedRepeated := index(aired)
	moved := map[int]bool{}
	kept, dateMoves := map[int]int{}, map[int]int{}
	for i, j := range matched {
		a, b := numberOf(shown[i]), numberOf(aired[j])
		switch {
		case a == b:
			kept[a.Season]++
		case a.Season == b.Season && dateOnly[i]:
			dateMoves[a.Season]++
		default:
			moved[a.Season], moved[b.Season] = true, true
		}
	}
	for season, left := range shownSeasons {
		right := airedSeasons[season]
		if season <= 0 || moved[season] || shownRepeated[season] || airedRepeated[season] || len(left) != len(right) {
			continue
		}
		// Shifted air dates can cause a stray join in an otherwise aligned
		// season. Keep date-only moves when the matched evidence is split.
		if weak := dateMoves[season]; weak > 0 && weak >= kept[season] {
			continue
		}
		same := true
		for n, i := range left {
			if j, ok := right[n]; !ok || n.Episode <= 0 || !compatible(i, j) {
				same = false
				break
			}
		}
		if !same {
			continue
		}
		// No joins enter or leave this season. Replacing each pair together
		// also reclaims the slots held by the discarded date-only moves.
		for n, i := range left {
			matched[i] = right[n]
		}
	}
}

func regularCount(eps []core.EpisodeDetail) int {
	count := 0
	for _, ep := range eps {
		if ep.Season > 0 && ep.Episode > 0 {
			count++
		}
	}
	return count
}

func crosswalkAbsolute(eps []core.EpisodeDetail, infer bool) []string {
	out := make([]string, len(eps))
	position := 0
	for i, ep := range eps {
		if ep.Season <= 0 || ep.Episode <= 0 {
			continue
		}
		position++
		absolute := ep.Absolute
		if infer && absolute <= 0 {
			absolute = position
		}
		if absolute > 0 {
			out[i] = strconv.Itoa(absolute)
		}
	}
	return out
}

func (walk releaseCrosswalk) numbering(req core.SearchRequest) core.ReleaseNumbering {
	if !walk.Different {
		return core.ReleaseNumbering{}
	}
	number := core.EpisodeNumber{Season: req.Season, Episode: req.Episode}
	var target crosswalkEpisode
	for _, row := range walk.Episodes {
		if row.Number == number {
			target = row
			break
		}
	}
	out := core.ReleaseNumbering{Explicit: true, PackTargetsKnown: true, Crosswalk: &core.EpisodeCrosswalkMatch{}}
	rules := out.Crosswalk
	if target.Number.Episode == 0 {
		// A retained catalogue special may live outside both provider
		// layouts. Keep its existing special-title checks in that case.
		if number.Season == 0 && !slices.ContainsFunc(walk.SceneEpisodes, func(row crosswalkEpisode) bool {
			return row.Number == number
		}) {
			return core.ReleaseNumbering{}
		}
		return out
	}
	if target.Date != "" && !req.Released.IsZero() && target.Date != req.Released.UTC().Format(time.DateOnly) &&
		target.Title != "" && req.EpisodeTitle != "" &&
		releaseparse.NormalizeTitle(target.Title) != releaseparse.NormalizeTitle(req.EpisodeTitle) {
		return out
	}
	if target.Number == target.Scene {
		// This episode is identified by the same coordinate in both
		// layouts. Independent anime and daily naming still applies.
		return core.ReleaseNumbering{}
	}
	if target.Scene.Episode <= 0 {
		return out
	}
	coordinates := []core.EpisodeNumber{target.Number}
	if target.Scene.Episode > 0 && target.Scene != target.Number {
		coordinates = append([]core.EpisodeNumber{target.Scene}, coordinates...)
	}
	sceneNumbers, displayNumbers := map[core.EpisodeNumber]bool{}, map[core.EpisodeNumber]bool{}
	sceneSeasons, displaySeasons := map[int]bool{}, map[int]bool{}
	sceneTitleCount, sceneDateCount := 0, 0
	title := releaseparse.NormalizeTitle(target.Title)
	for _, row := range walk.SceneEpisodes {
		n := row.Number
		sceneNumbers[n], sceneSeasons[n.Season] = true, true
		if n == target.Scene {
			continue
		}
		if title != "" && releaseparse.NormalizeTitle(row.Title) == title {
			sceneTitleCount++
		}
		if target.Date != "" && row.Date == target.Date {
			sceneDateCount++
		}
	}
	titleCount, dateCount := 0, 0
	for _, row := range walk.Episodes {
		displayNumbers[row.Number], displaySeasons[row.Number.Season] = true, true
		if title != "" && releaseparse.NormalizeTitle(row.Title) == title {
			titleCount++
		}
		if target.Date != "" && row.Date == target.Date {
			dateCount++
		}
	}
	if titleCount == 1 && sceneTitleCount == 0 {
		rules.Title = target.Title
	}
	rules.ExpectedDate = target.Date
	if target.Absolute > 0 && target.Absolute == req.AbsoluteEpisode {
		rules.Absolute = target.Absolute
	}
	if dateCount == 1 && sceneDateCount == 0 {
		rules.AirDate = target.Date
	}
	for _, n := range coordinates {
		if (n == target.Scene || !sceneNumbers[n]) && (n == target.Number || !displayNumbers[n]) {
			rules.Safe = append(rules.Safe, n)
			rules.Possible = append(rules.Possible, n)
			if n != target.Number {
				out.Aliases = append(out.Aliases, n)
			}
		}
		if n == target.Scene && n == target.Number ||
			n == target.Scene && !displaySeasons[n.Season] ||
			n == target.Number && !sceneSeasons[n.Season] {
			out.PackTargets = append(out.PackTargets, n)
		}
	}
	return out
}

// Populate the cache after an explicit tree refresh. Provider errors never
// prevent the catalogue from publishing the requested episodes.
func (c *Catalog) cacheReleaseCrosswalk(ctx context.Context, show *core.Title, order core.EpisodeOrder) {
	if core.MetadataRefreshRequested(ctx) && !publishedMetadata(ctx) {
		_, _ = c.ensureReleaseCrosswalk(ctx, show, order)
	}
}
