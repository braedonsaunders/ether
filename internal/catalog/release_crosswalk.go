package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/store"
)

var tvdbAired = core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderAired}

const releaseCrosswalkVersion = 5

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
	display := c.metadataSources.Get(order.Source)
	unknownOrder := core.ReleaseNumbering{Explicit: true, PackTargetsKnown: true, Crosswalk: &core.EpisodeCrosswalkMatch{}}
	unknown := unknownOrder
	// With no published comparison, a canonical TMDB request is not a
	// cross-order request. Retain normal TMDB, XEM, and pack handling.
	if order == tmdbAired {
		unknown = core.ReleaseNumbering{}
	}
	if showKey.Kind() != core.KindShow || scene == nil || !scene.Configured() || display == nil || !display.Configured() {
		return unknown, nil
	}
	ctx = c.bindOrderAccount(ctx, display)
	if err := c.checkOrderAccount(ctx, order.Source); err != nil {
		return unknown, nil
	}
	walk, _, err := c.readReleaseCrosswalk(ctx, showKey, order)
	if c.checkOrderAccount(ctx, order.Source) != nil {
		return unknown, nil
	}
	if err != nil || walk.Version != releaseCrosswalkVersion || len(walk.Episodes) == 0 {
		return unknown, err
	}
	numbering := walk.numbering(req)
	if numbering.Crosswalk == nil {
		for _, ep := range walk.Episodes {
			if ep.Number == (core.EpisodeNumber{Season: req.Season, Episode: req.Episode}) && ep.Scene == ep.Number {
				return numbering, nil
			}
		}
		return unknownOrder, nil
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
			_, seasons, bySeason, err := crosswalkEpisodes(ctx, scene, sceneRef, tvdbAired)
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
		}
		return c.storeCommittedCrosswalk(ctx, show, order)
	})
}

func (c *Catalog) publishCommittedCrosswalk(ctx context.Context, show *core.Title, order core.EpisodeOrder) error {
	if !crosswalkOrder(order) {
		return nil
	}
	_, err := c.storeCommittedCrosswalk(ctx, show, order)
	return err
}

func (c *Catalog) storeCommittedCrosswalk(ctx context.Context, show *core.Title, order core.EpisodeOrder) (releaseCrosswalk, error) {
	var walk releaseCrosswalk
	release, err := c.acquireOrderPublication(ctx, order.Source)
	if err != nil {
		return walk, err
	}
	defer release()
	// A concurrent membership write or claim change cannot resurrect an
	// older translation. There are no provider calls in this transaction.
	tx, err := c.beginOrderWrite(ctx, show.Key)
	if err != nil {
		return walk, err
	}
	defer tx.Rollback()
	if err := c.checkOrderAccount(ctx, order.Source); err != nil {
		return walk, err
	}
	walk, err = c.writeReleaseCrosswalk(ctx, tx, show, order)
	if err != nil {
		return releaseCrosswalk{}, err
	}
	return walk, c.commitOrderWrite(tx)
}

// writeReleaseCrosswalk derives the translation from the two layouts as this
// transaction sees them. Layouts that are missing or not fully read prove
// nothing, and publish an empty translation.
func (c *Catalog) writeReleaseCrosswalk(ctx context.Context, tx *sql.Tx, show *core.Title, order core.EpisodeOrder) (releaseCrosswalk, error) {
	var walk releaseCrosswalk
	shown, showExists, err := c.readEpisodeLayoutFrom(ctx, tx, show, order)
	if err != nil {
		return walk, err
	}
	aired, sceneExists, err := c.readEpisodeLayoutFrom(c.bindOrderAccount(ctx, c.metadataSources.Get(core.MetadataTVDB)), tx, show, tvdbAired)
	if err != nil {
		return walk, err
	}
	if showExists && sceneExists && watchLayoutComplete(shown) && watchLayoutComplete(aired) {
		walk = buildReleaseCrosswalk(crosswalkDetails(shown), crosswalkDetails(aired), false)
	}
	walk.Version = releaseCrosswalkVersion
	payload, err := json.Marshal(walk)
	if err != nil {
		return releaseCrosswalk{}, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO catalog_release_crosswalk(show_key,provider,order_kind,fetched_at,payload,account_scope)
 VALUES(?,?,?,?,?,?) ON CONFLICT(show_key,provider,order_kind) DO UPDATE SET fetched_at=excluded.fetched_at,payload=excluded.payload,account_scope=excluded.account_scope`,
		show.Key, order.Source, order.Kind, c.now().Unix(), string(payload), orderAccountScope(ctx))
	return walk, err
}

// republishReleaseCrosswalk runs in the transaction that changed a layout's
// episodes. The translations derived from the old rows are replaced there
// and then, so a refresh in progress never leaves a show without the
// translation its committed layouts still prove. A show that had none gets
// its first from the publication job.
func (c *Catalog) republishReleaseCrosswalk(ctx context.Context, tx *sql.Tx, show *core.Title, changed core.EpisodeOrder) error {
	query, args := `SELECT provider,order_kind,account_scope FROM catalog_release_crosswalk WHERE show_key=?`, []any{show.Key}
	if changed != tvdbAired {
		query += ` AND provider=? AND order_kind=?`
		args = append(args, changed.Source, changed.Kind)
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	type translation struct {
		order core.EpisodeOrder
		scope string
	}
	var stale []translation
	for rows.Next() {
		var row translation
		if err := rows.Scan(&row.order.Source, &row.order.Kind, &row.scope); err != nil {
			rows.Close()
			return err
		}
		stale = append(stale, row)
	}
	err = rows.Err()
	rows.Close()
	if err != nil || len(stale) == 0 {
		return err
	}
	if err := invalidateReleaseCrosswalk(ctx, tx, show.Key, changed); err != nil {
		return err
	}
	scene := c.metadataSources.Get(core.MetadataTVDB)
	for _, row := range stale {
		display := c.metadataSources.Get(row.order.Source)
		work := context.WithValue(ctx, orderAccountScopeKey{}, row.scope)
		if !crosswalkOrder(row.order) || scene == nil || !scene.Configured() || display == nil || !display.Configured() ||
			c.checkOrderAccount(work, row.order.Source) != nil {
			continue
		}
		if _, err := c.writeReleaseCrosswalk(work, tx, show, row.order); err != nil {
			return err
		}
	}
	return nil
}

func crosswalkDetails(layout EpisodeLayout) []core.EpisodeDetail {
	out := make([]core.EpisodeDetail, 0, len(layout.Episodes))
	for _, ep := range layout.Episodes {
		var date string
		if !ep.AirDate.IsZero() {
			date = ep.AirDate.Format(time.DateOnly)
		}
		out = append(out, core.EpisodeDetail{IDs: ep.IDs, Season: ep.Season, Episode: ep.Episode,
			Absolute: ep.Absolute, Title: ep.Title, AirDate: date})
	}
	return out
}

func invalidateReleaseCrosswalk(ctx context.Context, tx *sql.Tx, show core.RatingKey, order core.EpisodeOrder) error {
	if order == tvdbAired {
		_, err := tx.ExecContext(ctx, `DELETE FROM catalog_release_crosswalk WHERE show_key=?`, show)
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM catalog_release_crosswalk WHERE show_key=? AND provider=? AND order_kind=?`, show, order.Source, order.Kind)
	return err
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

func buildReleaseCrosswalk(shown, aired []core.EpisodeDetail, _ bool) releaseCrosswalk {
	if len(shown) == 0 || len(aired) == 0 {
		return releaseCrosswalk{}
	}
	walk := releaseCrosswalk{Different: len(shown) != len(aired)}
	for _, ep := range aired {
		walk.SceneEpisodes = append(walk.SceneEpisodes, crosswalkEpisode{Number: numberOf(ep), Title: ep.Title, Date: ep.AirDate})
	}
	pairs := pairEpisodes(shown, aired)
	for i, ep := range shown {
		row := crosswalkEpisode{Number: numberOf(ep), Title: ep.Title, Date: episodeDay(ep)}
		if j := pairs[i]; j >= 0 {
			row.Scene = numberOf(aired[j])
			row.Absolute = aired[j].Absolute
		}
		walk.Different = walk.Different || row.Number != row.Scene
		walk.Episodes = append(walk.Episodes, row)
	}
	return walk
}

func episodeDay(ep core.EpisodeDetail) string {
	if _, err := time.Parse(time.DateOnly, ep.AirDate); err == nil {
		return ep.AirDate
	}
	return ""
}

// pairEpisodes is the one proof that an episode of one layout is an episode
// of another: a provider ID they share, or an air date and name that each
// side holds once. It returns, for each shown episode, the index of its
// counterpart in aired, or -1.
func pairEpisodes(shown, aired []core.EpisodeDetail) []int {
	index := func(episodes []core.EpisodeDetail) map[episodeMatchFact][]int {
		out := make(map[episodeMatchFact][]int)
		for i, ep := range episodes {
			for _, fact := range episodeFacts(ep.IDs, episodeDay(ep), ep.Title) {
				out[fact] = append(out[fact], i)
			}
		}
		return out
	}
	left, right := index(shown), index(aired)
	// Each direction needs one undisputed candidate. When ID evidence
	// exists, never discard a rejected ID match in favor of date and name.
	candidate := func(ep core.EpisodeDetail, own, other map[episodeMatchFact][]int) int {
		pick := -1
		for _, fact := range episodeFacts(ep.IDs, "", "") {
			matches := other[fact]
			if len(matches) == 0 {
				continue
			}
			if len(matches) != 1 || len(own[fact]) != 1 || (pick >= 0 && pick != matches[0]) {
				return -1
			}
			pick = matches[0]
		}
		if pick >= 0 {
			return pick
		}
		for _, fact := range episodeFacts(core.IDs{}, episodeDay(ep), ep.Title) {
			if len(own[fact]) == 1 && len(other[fact]) == 1 {
				return other[fact][0]
			}
		}
		return -1
	}
	pairs := make([]int, len(shown))
	for i, ep := range shown {
		pairs[i] = -1
		if j := candidate(ep, left, right); j >= 0 && compatibleEpisodeIDs(ep.IDs, aired[j].IDs) && candidate(aired[j], right, left) == i {
			pairs[i] = j
		}
	}
	return pairs
}

// PairListedEpisodes binds each episode of a published layout to its
// counterpart in the list another system keeps for the same show (Sonarr's
// own episodes). It returns one index into listed per layout episode, or -1.
//
// Release translation's proof comes first. An episode it leaves unpaired is
// bound when both sides give it the same number and the same air date, and
// neither side has another unpaired episode there: providers often differ
// on the name of an episode that has not aired, and agree on the rest. A
// number on its own never pairs, and an ID the two sides dispute still
// forbids the pair.
func PairListedEpisodes(layout EpisodeLayout, listed []core.EpisodeDetail) []int {
	shown := crosswalkDetails(layout)
	pairs := pairEpisodes(shown, listed)
	type slot struct {
		number core.EpisodeNumber
		day    string
	}
	taken := make(map[int]bool, len(pairs))
	for _, j := range pairs {
		if j >= 0 {
			taken[j] = true
		}
	}
	free := map[slot][]int{}
	for j, ep := range listed {
		if day := episodeDay(ep); day != "" && !taken[j] {
			free[slot{numberOf(ep), day}] = append(free[slot{numberOf(ep), day}], j)
		}
	}
	claims := map[slot]int{}
	for i, ep := range shown {
		if day := episodeDay(ep); day != "" && pairs[i] < 0 {
			claims[slot{numberOf(ep), day}]++
		}
	}
	for i, ep := range shown {
		at := slot{numberOf(ep), episodeDay(ep)}
		if pairs[i] >= 0 || at.day == "" || claims[at] != 1 || len(free[at]) != 1 {
			continue
		}
		if j := free[at][0]; compatibleEpisodeIDs(ep.IDs, listed[j].IDs) {
			pairs[i] = j
		}
	}
	return pairs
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
		rules.Possible = append(rules.Possible, n)
		if n != target.Number {
			out.Aliases = append(out.Aliases, n)
		}
		if (n == target.Scene || !sceneNumbers[n]) && (n == target.Number || !displayNumbers[n]) {
			rules.Safe = append(rules.Safe, n)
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
