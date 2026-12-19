package catalog

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"sort"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type EpisodeCoordinate struct {
	Key, ParentKey            core.RatingKey
	IDs                       core.IDs
	Title                     string
	Season, Episode, Absolute int
	AirDate                   time.Time
}

type EpisodeLayout struct {
	Order    core.EpisodeOrder
	Seasons  map[int]core.RatingKey
	Episodes []EpisodeCoordinate
	Complete map[int]bool
}

func providerLayout(show *core.Title, order core.EpisodeOrder) bool {
	return order != tmdbAired || show.Key.Allocated()
}

func (c *Catalog) CachedEpisodeLayout(ctx context.Context, show core.RatingKey) (EpisodeLayout, bool, error) {
	if show.Kind() != core.KindShow {
		return EpisodeLayout{}, false, core.ErrNotFound
	}
	t, err := c.storedTitle(ctx, show)
	if err != nil {
		return EpisodeLayout{}, false, err
	}
	effective, err := c.effectiveEpisodeOrder(ctx, t)
	if err != nil {
		return EpisodeLayout{}, false, err
	}
	return c.readEpisodeLayout(ctx, t, effective.Order)
}

func (c *Catalog) EpisodeLayout(ctx context.Context, show core.RatingKey) (EpisodeLayout, error) {
	if show.Kind() != core.KindShow {
		return EpisodeLayout{}, core.ErrNotFound
	}
	t, err := c.storedTitle(ctx, show)
	if err != nil {
		return EpisodeLayout{}, err
	}
	effective, err := c.effectiveEpisodeOrder(ctx, t)
	if err != nil {
		return EpisodeLayout{}, err
	}
	layout, _, err := c.readEpisodeLayout(ctx, t, effective.Order)
	return layout, err
}

func (c *Catalog) readEpisodeLayout(ctx context.Context, show *core.Title, order core.EpisodeOrder) (EpisodeLayout, bool, error) {
	ctx = c.bindOrderAccount(ctx, c.metadataSources.Get(order.Source))
	return c.readEpisodeLayoutFrom(ctx, c.metadataReader(ctx), show, order)
}

func (c *Catalog) readEpisodeLayoutFrom(ctx context.Context, db identityQueryDB, show *core.Title, order core.EpisodeOrder) (EpisodeLayout, bool, error) {
	out := EpisodeLayout{Order: order, Seasons: map[int]core.RatingKey{}, Complete: map[int]bool{}}
	if !providerLayout(show, order) {
		legacy, err := readCanonicalReleaseEpisodeLayout(ctx, db, show.Key)
		if err != nil {
			return out, false, err
		}
		rows, err := db.QueryContext(ctx, `SELECT t.key,t.tmdb_id,t.tvdb,t.imdb,t.season,t.episode,t.title,
 COALESCE(p.air_ts,CASE WHEN evidence.earliest_ts=t.released_ts THEN 0 ELSE t.released_ts END)
	 FROM catalog_titles t`+c.indexedBy("catalog_titles_show")+`
 LEFT JOIN catalog_episode_provider_air p ON p.key=t.key
 LEFT JOIN catalog_episode_release evidence ON evidence.key=t.key
 WHERE t.show_key=? AND t.type='episode' AND `+canonicalEpisode("t")+` AND `+canonicalSeasonMembership("t")+` ORDER BY t.season,t.episode,t.key`, show.Key)
		if err != nil {
			return out, false, err
		}
		defer rows.Close()
		for rows.Next() {
			var ep EpisodeCoordinate
			var stamp int64
			if err := rows.Scan(&ep.Key, &ep.IDs.TMDB, &ep.IDs.TVDB, &ep.IDs.IMDB, &ep.Season, &ep.Episode, &ep.Title, &stamp); err != nil {
				return out, false, err
			}
			if stamp != 0 {
				ep.AirDate = time.Unix(stamp, 0).UTC()
			}
			ep.ParentKey = core.SeasonKey(show.IDs.TMDB, ep.Season)
			ep.Absolute = legacy.Numbers[core.EpisodeNumber{Season: ep.Season, Episode: ep.Episode}]
			out.Seasons[ep.Season] = ep.ParentKey
			out.Episodes = append(out.Episodes, ep)
		}
		for n := range legacy.Seasons {
			if n >= 0 && n < 1000 {
				out.Seasons[n] = core.SeasonKey(show.IDs.TMDB, n)
			}
		}
		out.Complete = legacy.Complete
		if err := rows.Err(); err != nil {
			return out, false, err
		}
		rows.Close()
		if len(out.Seasons) == 0 {
			_, stamp, err := readOrderManifest(ctx, db, show.Key, order)
			return out, stamp != 0, err
		}
		return out, true, nil
	}
	if c.checkOrderAccount(ctx, order.Source) != nil {
		return out, false, nil
	}
	seasons, stamp, err := readOrderManifest(ctx, db, show.Key, order)
	if err != nil || stamp == 0 {
		return out, false, err
	}
	for _, season := range seasons {
		out.Seasons[season.Season] = season.key
		out.Complete[season.Season] = season.fetched > 0
	}
	rows, err := db.QueryContext(ctx, `SELECT e.episode_key,e.season,e.episode,e.absolute,e.air_date,t.tmdb_id,t.tvdb,t.imdb,COALESCE(NULLIF(e.title,''),t.title),
 CASE WHEN d.key IS NOT NULL THEN t.released_ts ELSE 0 END, COALESCE(d.key,0)
 FROM catalog_order_episodes e JOIN catalog_titles t ON t.key=e.episode_key
 JOIN catalog_order_manifest m ON m.show_key=e.show_key AND m.provider=e.provider AND m.order_kind=e.order_kind
 LEFT JOIN catalog_title_overrides d ON d.key=t.key AND d.field='releaseDate'
 WHERE e.show_key=? AND e.provider=? AND e.order_kind=? AND m.account_scope=? ORDER BY e.season,e.episode`, show.Key, order.Source, order.Kind, orderAccountScope(ctx))
	if err != nil {
		return out, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var ep EpisodeCoordinate
		var date string
		var stamp, dateLock int64
		if err := rows.Scan(&ep.Key, &ep.Season, &ep.Episode, &ep.Absolute, &date, &ep.IDs.TMDB, &ep.IDs.TVDB, &ep.IDs.IMDB, &ep.Title, &stamp, &dateLock); err != nil {
			return out, false, err
		}
		if dateLock == 0 {
			ep.AirDate = metadataDate(date)
		} else if stamp != 0 {
			ep.AirDate = time.Unix(stamp, 0).UTC()
		}
		ep.ParentKey = out.Seasons[ep.Season]
		out.Episodes = append(out.Episodes, ep)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return out, false, err
	}
	if c.checkOrderAccount(ctx, order.Source) != nil {
		return EpisodeLayout{Order: order}, false, nil
	}
	return out, true, nil
}

func (l EpisodeLayout) EpisodeAt(season, episode int) (EpisodeCoordinate, bool) {
	i := sort.Search(len(l.Episodes), func(i int) bool {
		e := l.Episodes[i]
		return e.Season > season || e.Season == season && e.Episode >= episode
	})
	if i < len(l.Episodes) && l.Episodes[i].Season == season && l.Episodes[i].Episode == episode {
		return l.Episodes[i], true
	}
	return EpisodeCoordinate{}, false
}

// EpisodeOn returns only an unambiguous match on the provider's calendar date.
func (l EpisodeLayout) EpisodeOn(date time.Time) (EpisodeCoordinate, bool) {
	var found EpisodeCoordinate
	if date.IsZero() {
		return found, false
	}
	day := date.Format(time.DateOnly)
	for _, ep := range l.Episodes {
		if !ep.AirDate.IsZero() && ep.AirDate.Format(time.DateOnly) == day {
			if found.Key != 0 {
				return EpisodeCoordinate{}, false
			}
			found = ep
		}
	}
	return found, found.Key != 0
}

type EpisodeGap struct {
	Order             core.EpisodeOrder
	Count, Difference int
	Known             bool
}

func (c *Catalog) EpisodeGap(ctx context.Context, show core.RatingKey) ([]EpisodeGap, error) {
	if show.Kind() != core.KindShow {
		return nil, core.ErrNotFound
	}
	title, err := c.storedTitle(ctx, show)
	if err != nil {
		return nil, err
	}
	current, err := c.effectiveEpisodeOrder(ctx, title)
	if err != nil {
		return nil, err
	}
	orders := []core.EpisodeOrder{current.Order}
	for _, source := range c.metadataSources.Configured() {
		if !source.Capabilities().Shows || !validSourceOrder(source, core.OrderAired) {
			continue
		}
		order := core.EpisodeOrder{Source: source.ID(), Kind: core.OrderAired}
		if order != current.Order {
			orders = append(orders, order)
		}
	}
	out := make([]EpisodeGap, 0, len(orders))
	for _, order := range orders {
		item := EpisodeGap{Order: order}
		seasons, stamp, err := c.orderManifest(ctx, show, order)
		if err != nil {
			return nil, err
		}
		if order == tmdbAired && !show.Allocated() {
			var n int
			err = c.db.QueryRowContext(ctx, `SELECT count(*),COALESCE(sum(child_count),0) FROM catalog_titles s WHERE show_key=? AND type='season' AND `+canonicalSeason("s"), show).Scan(&n, &item.Count)
			if err != nil {
				return nil, err
			}
			item.Known = n > 0 || stamp != 0
		} else if stamp != 0 {
			item.Known = true
			for _, season := range seasons {
				if season.EpisodeCount < 0 {
					item.Known = false
					break
				}
				item.Count += season.EpisodeCount
			}
		}
		if !item.Known {
			item.Count = 0
		}
		if len(out) > 0 && item.Known && out[0].Known {
			item.Difference = item.Count - out[0].Count
		}
		out = append(out, item)
	}
	return out, nil
}

// EpisodeMatchRanges moves episode history only when external IDs prove a
// unique identity in both layouts.
func (c *Catalog) EpisodeMatchRanges(ctx context.Context, from, to core.RatingKey) ([]core.TitleKeyRange, error) {
	out := []core.TitleKeyRange{{First: int64(from), Last: int64(from), Delta: int64(to - from)}}
	if from == to || from.Kind() != core.KindShow || to.Kind() != core.KindShow {
		return out, nil
	}
	old, _, err := c.CachedEpisodeLayout(ctx, from)
	if err != nil {
		return nil, err
	}
	next, _, err := c.CachedEpisodeLayout(ctx, to)
	if err != nil {
		return nil, err
	}
	return appendEpisodeMatchRanges(out, old, next), nil
}

func appendEpisodeMatchRanges(out []core.TitleKeyRange, old, next EpisodeLayout) []core.TitleKeyRange {
	appendPair := func(a, b core.RatingKey) {
		if a != 0 && b != 0 && a != b {
			out = append(out, core.TitleKeyRange{First: int64(a), Last: int64(a), Delta: int64(b - a)})
		}
	}
	for n, key := range old.Seasons {
		appendPair(key, next.Seasons[n])
	}
	oldCounts := map[episodeMatchFact]int{}
	facts := map[episodeMatchFact][]EpisodeCoordinate{}
	for _, ep := range old.Episodes {
		for _, fact := range episodeFacts(ep.IDs, "", "") {
			oldCounts[fact]++
		}
	}
	for _, ep := range next.Episodes {
		for _, fact := range episodeFacts(ep.IDs, "", "") {
			facts[fact] = append(facts[fact], ep)
		}
	}
	proposed := map[core.RatingKey]core.RatingKey{}
	targetCounts := map[core.RatingKey]int{}
	for _, ep := range old.Episodes {
		var target core.RatingKey
		disputed := false
		for _, fact := range episodeFacts(ep.IDs, "", "") {
			matches := facts[fact]
			if len(matches) == 0 {
				continue
			}
			if len(matches) != 1 || oldCounts[fact] != 1 || !compatibleEpisodeIDs(ep.IDs, matches[0].IDs) || target != 0 && target != matches[0].Key {
				disputed = true
				break
			}
			target = matches[0].Key
		}
		if !disputed && target != 0 {
			proposed[ep.Key] = target
			targetCounts[target]++
		}
	}
	for from, to := range proposed {
		if targetCounts[to] == 1 {
			appendPair(from, to)
		}
	}
	sort.Slice(out[1:], func(i, j int) bool { return out[i+1].First < out[j+1].First })
	return out
}

// HydrateEpisodeLayout loads the selected layout on explicit use, including
// the destination tree of a user-requested match correction. It publishes
// the episode order and nothing else: the show's own details come from
// their own source, which numbering episodes neither needs nor waits for.
func (c *Catalog) HydrateEpisodeLayout(ctx context.Context, show core.RatingKey) (EpisodeLayout, error) {
	if show.Kind() != core.KindShow {
		return EpisodeLayout{}, core.ErrNotFound
	}
	t, err := c.storedTitle(ctx, show)
	if err != nil {
		return EpisodeLayout{}, err
	}
	if t.ManualType == "" {
		order, err := c.episodeOrderPolicy(ctx, t)
		if err != nil {
			return EpisodeLayout{}, err
		}
		publish := context.WithValue(ctx, expectedOrderOverrideKey{}, order.Override)
		if err := c.refreshSelectedOrder(publish, t, order.Override, order.LibraryDefault, true); err != nil {
			return EpisodeLayout{}, err
		}
	}
	return c.EpisodeLayout(ctx, show)
}

// ResolveEpisodeAt joins a displayed coordinate to committed membership.
func (c *Catalog) ResolveEpisodeAt(ctx context.Context, show core.RatingKey, season, episode int) (EpisodeCoordinate, error) {
	if show.Kind() != core.KindShow || season < 0 || episode < 0 {
		return EpisodeCoordinate{}, core.ErrNotFound
	}
	parent, err := c.StoredTitle(ctx, show)
	if err != nil {
		return EpisodeCoordinate{}, err
	}
	order := parent.EpisodeOrder
	scope, args := episodeScope([]core.RatingKey{parent.Key}, map[core.RatingKey]showOrder{parent.Key: c.showOrder(*parent, order)})
	args = append(args, season, episode)
	var key core.RatingKey
	err = c.db.QueryRowContext(ctx, scope+`SELECT e.key FROM scoped_episodes e WHERE e.season=? AND e.episode=? ORDER BY e.key LIMIT 1`, args...).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return EpisodeCoordinate{}, core.ErrNotFound
	}
	if err != nil {
		return EpisodeCoordinate{}, err
	}
	t, err := c.CachedTitle(ctx, key)
	if err != nil {
		return EpisodeCoordinate{}, err
	}
	return EpisodeCoordinate{Key: t.Key, ParentKey: t.ParentKey, IDs: t.IDs, Season: t.Season, Episode: t.Episode, Absolute: t.AbsoluteEpisode, AirDate: t.EpisodeAirDate}, nil
}

// ResolveProviderEpisode translates the named provider's committed coordinate
// to an identity before admitting that identity in the active order.
func (c *Catalog) ResolveProviderEpisode(ctx context.Context, provider core.MetadataSourceID, id string, season, episode int) (core.RatingKey, error) {
	show, err := c.providerGUIDShow(ctx, provider, id)
	if err != nil {
		return 0, err
	}
	shows := []core.RatingKey{show}
	selected, err := c.readShowOrders(ctx, shows)
	if err != nil {
		return 0, err
	}
	choice := selected[show]
	if choice.title.Key == 0 {
		return 0, core.ErrNotFound
	}
	named := core.EpisodeOrder{Source: provider, Kind: core.OrderAired}
	scope, args := episodeScope(shows, selected)
	var identity string
	if named == tmdbAired && !choice.title.Key.Allocated() {
		identity = `SELECT t.key FROM catalog_titles t WHERE t.show_key=? AND t.type='episode'
 AND t.season=? AND t.episode=? AND ` + canonicalEpisode("t") + ` AND ` + canonicalSeasonMembership("t")
		args = append(args, choice.title.Key, season, episode)
	} else {
		identity = `SELECT e.episode_key FROM catalog_order_episodes e JOIN catalog_order_manifest m
 ON m.show_key=e.show_key AND m.provider=e.provider AND m.order_kind=e.order_kind
 WHERE e.show_key=? AND e.season=? AND e.episode=? AND e.provider=? AND e.order_kind=? AND m.account_scope=?`
		args = append(args, choice.title.Key, season, episode, provider, named.Kind, metadataScope(c.metadataSources.Get(provider)))
	}
	rows, err := c.db.QueryContext(ctx, scope+`SELECT member.key FROM scoped_episodes member WHERE member.key IN (`+identity+`) LIMIT 2`, args...)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var key core.RatingKey
	if rows.Next() {
		if err := rows.Scan(&key); err != nil {
			return 0, err
		}
		if rows.Next() {
			return 0, core.ErrNotFound
		}
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if key == 0 {
		return 0, core.ErrNotFound
	}
	return key, nil
}

func (c *Catalog) providerGUIDShow(ctx context.Context, provider core.MetadataSourceID, id string) (core.RatingKey, error) {
	shows, err := c.KeysByProviderID(ctx, string(provider), id, []core.MediaType{core.TypeShow})
	if err != nil {
		return 0, err
	}
	var linked core.RatingKey
	ctx = c.bindOrderAccount(ctx, c.metadataSources.Get(provider))
	if c.checkOrderAccount(ctx, provider) != nil {
		return 0, core.ErrNotFound
	}
	err = c.db.QueryRowContext(ctx, `SELECT key FROM catalog_identity WHERE provider=? AND provider_id=? AND kind=?`, provider, scopedProviderID(ctx, provider, id), core.KindShow).Scan(&linked)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	if linked != 0 && !slices.Contains(shows, linked) {
		shows = append(shows, linked)
	}
	if len(shows) != 1 || c.checkOrderAccount(ctx, provider) != nil {
		return 0, core.ErrNotFound
	}
	return shows[0], nil
}

// ResolveProviderSeason maps a named provider season to selected membership.
func (c *Catalog) ResolveProviderSeason(ctx context.Context, provider core.MetadataSourceID, id string, season int) (core.RatingKey, error) {
	show, err := c.providerGUIDShow(ctx, provider, id)
	if err != nil {
		return 0, err
	}
	named, selected, err := c.seasonMappingLayouts(ctx, show, provider)
	if err != nil {
		return 0, err
	}
	number, ok := mapPublishedSeason(named, selected, season)
	if !ok {
		return 0, core.ErrNotFound
	}
	return selected.Seasons[number], nil
}

func (c *Catalog) seasonMappingLayouts(ctx context.Context, key core.RatingKey, provider core.MetadataSourceID) (EpisodeLayout, EpisodeLayout, error) {
	var named, selected EpisodeLayout
	show, err := c.storedTitle(ctx, key)
	if err != nil {
		return named, selected, err
	}
	order, err := c.effectiveEpisodeOrder(ctx, show)
	if err != nil {
		return named, selected, err
	}
	selected, _, err = c.readEpisodeLayout(ctx, show, order.Order)
	if err != nil {
		return named, selected, err
	}
	requested := core.EpisodeOrder{Source: provider, Kind: core.OrderAired}
	if requested == selected.Order {
		return selected, selected, nil
	}
	named, _, err = c.readEpisodeLayout(ctx, show, requested)
	return named, selected, err
}

// ProviderSeasonNumber translates the selected season identity back to the
// named provider. A changed grouping stays pending unless all members agree.
func (c *Catalog) ProviderSeasonNumber(ctx context.Context, key core.RatingKey, provider core.MetadataSourceID) (int, error) {
	t, err := c.storedTitle(ctx, key)
	if err != nil {
		return 0, err
	}
	named, selected, err := c.seasonMappingLayouts(ctx, t.ShowKey, provider)
	if err != nil {
		return 0, err
	}
	for season, candidate := range selected.Seasons {
		if candidate == key {
			if number, ok := mapPublishedSeason(selected, named, season); ok {
				return number, nil
			}
		}
	}
	return 0, core.ErrNotFound
}

// ProviderEpisodeNumber reads the named provider's membership for a stable
// key, independently of both its packed ancestry and its active numbering.
func (c *Catalog) ProviderEpisodeNumber(ctx context.Context, show, key core.RatingKey, provider core.MetadataSourceID) (core.EpisodeNumber, error) {
	order := core.EpisodeOrder{Source: provider, Kind: core.OrderAired}
	ctx = c.bindOrderAccount(ctx, c.metadataSources.Get(provider))
	if c.checkOrderAccount(ctx, provider) != nil {
		return core.EpisodeNumber{}, core.ErrNotFound
	}
	var number core.EpisodeNumber
	var err error
	if order == tmdbAired && !show.Allocated() {
		err = c.db.QueryRowContext(ctx, `SELECT t.season,t.episode FROM catalog_titles t
 WHERE t.key=? AND t.show_key=? AND t.type='episode' AND `+canonicalEpisode("t")+` AND `+canonicalSeasonMembership("t"), key, show).
			Scan(&number.Season, &number.Episode)
	} else {
		err = c.db.QueryRowContext(ctx, `SELECT e.season,e.episode FROM catalog_order_episodes e JOIN catalog_order_manifest m
 ON m.show_key=e.show_key AND m.provider=e.provider AND m.order_kind=e.order_kind
 WHERE e.show_key=? AND e.provider=? AND e.order_kind=? AND e.episode_key=? AND m.account_scope=?`,
			show, provider, order.Kind, key, orderAccountScope(ctx)).Scan(&number.Season, &number.Episode)
	}
	if errors.Is(err, sql.ErrNoRows) || c.checkOrderAccount(ctx, provider) != nil {
		return core.EpisodeNumber{}, core.ErrNotFound
	}
	return number, err
}

func mapPublishedSeason(from, to EpisodeLayout, season int) (int, bool) {
	key := from.Seasons[season]
	if key == 0 {
		return 0, false
	}
	if from.Order == to.Order && to.Seasons[season] == key {
		return season, true
	}
	if !from.Complete[season] {
		return 0, false
	}
	members := map[core.RatingKey]bool{}
	for _, episode := range from.Episodes {
		if episode.Season == season {
			members[episode.Key] = true
		}
	}
	if len(members) == 0 {
		return 0, false
	}
	target, total := -1, 0
	for _, episode := range to.Episodes {
		if members[episode.Key] {
			if target >= 0 && target != episode.Season {
				return 0, false
			}
			target = episode.Season
			total++
		}
	}
	if target < 0 || !to.Complete[target] || total != len(members) {
		return 0, false
	}
	for _, episode := range to.Episodes {
		if episode.Season == target && !members[episode.Key] {
			return 0, false
		}
	}
	return target, true
}

// BroadcastEpisodes reads the selected order's local schedule within two days
// of the requested episode, covering both neighbouring windows of a dated release.
func (c *Catalog) BroadcastEpisodes(ctx context.Context, req core.SearchRequest) map[string][]core.EpisodeNumber {
	day := req.Released.UTC()
	start := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, time.UTC)
	lo, hi := start.AddDate(0, 0, -2), start.AddDate(0, 0, 3)
	show, err := c.storedTitle(ctx, req.ArrTitleKey)
	if err != nil || req.ArrTitleKey.Kind() != core.KindShow {
		return nil
	}
	effective, err := c.effectiveEpisodeOrder(ctx, show)
	if err != nil {
		return nil
	}
	if !providerLayout(show, effective.Order) {
		dates, err := c.canonicalBroadcastWindow(ctx, show.Key, lo, hi)
		if err != nil {
			return nil
		}
		if len(dates) > 0 {
			return dates
		}
		// Keep the distinction between an empty date window and an absent
		// schedule. Only the latter returns nil and disallows date drift.
	}
	layout, ok, err := c.readEpisodeLayout(ctx, show, effective.Order)
	if err != nil || !ok {
		return nil
	}
	dates := make(map[string][]core.EpisodeNumber)
	for _, ep := range layout.Episodes {
		if ep.AirDate.Before(lo) || !ep.AirDate.Before(hi) {
			continue
		}
		date := ep.AirDate.UTC().Format(time.DateOnly)
		dates[date] = append(dates[date], core.EpisodeNumber{Season: ep.Season, Episode: ep.Episode})
	}
	return dates
}

// canonicalBroadcastWindow reads only the dates and coordinates considered
// by broadcast matching. It avoids computing absolute numbers and reading
// the rest of the show's episode history on the play path.
func (c *Catalog) canonicalBroadcastWindow(ctx context.Context, show core.RatingKey, lo, hi time.Time) (map[string][]core.EpisodeNumber, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT t.season,t.episode,`+episodeAirStampSQL+`
 FROM catalog_titles t`+c.indexedBy("catalog_titles_show")+`
 LEFT JOIN catalog_episode_provider_air p ON p.key=t.key
 LEFT JOIN catalog_episode_release e ON e.key=t.key
 WHERE t.show_key=? AND t.type='episode' AND t.key<5000000000000000
 AND `+episodeAirStampSQL+`>=? AND `+episodeAirStampSQL+`<? ORDER BY t.season,t.episode,t.key`, show, lo.Unix(), hi.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	dates := make(map[string][]core.EpisodeNumber)
	for rows.Next() {
		var number core.EpisodeNumber
		var stamp int64
		if err := rows.Scan(&number.Season, &number.Episode, &stamp); err != nil {
			return nil, err
		}
		if stamp != 0 {
			date := time.Unix(stamp, 0).UTC().Format(time.DateOnly)
			dates[date] = append(dates[date], number)
		}
	}
	return dates, rows.Err()
}
