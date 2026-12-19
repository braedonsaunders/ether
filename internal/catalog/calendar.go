package catalog

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// ScheduleEntry is one dated title in the owner's release calendar, read
// from the local mirror only. Playable reports whether the catalogue would
// offer it right now (released, not adult, past the home-release gate).
type ScheduleEntry struct {
	Title core.Title
	// SeasonEpisodes is the highest mirrored episode number of an
	// episode's season (TMDB lists a season's future episodes too), so
	// callers can mark a season finale.
	SeasonEpisodes int
	// PreciseAirTime distinguishes an instant from a floating calendar day.
	PreciseAirTime bool
	// ShowPoster is an episode's or season's series poster path.
	ShowPoster  string
	Playable    bool
	ReleaseKind string
}

// ScheduledShows returns the dated episodes of shows released in
// [from, until), including future ones, and each episode's season size.
// Episodes inherit their show's content rating so callers can apply viewer
// policy. It never contacts TMDB: only mirrored seasons are listed (see
// RefreshSchedule).
func (c *Catalog) ScheduledShows(ctx context.Context, shows []core.RatingKey, from, until time.Time, limit int) ([]ScheduleEntry, error) {
	if len(shows) == 0 || !until.After(from) {
		return nil, nil
	}
	if limit <= 0 {
		limit = 5000
	}
	scope, args, err := c.calendarEpisodeScope(ctx, uniqueRatingKeys(shows))
	if err != nil {
		return nil, err
	}
	items, err := c.effectiveScheduleRows(ctx, scope+scheduledEpisodesSQL+
		` AND e.air_ts>=? AND e.air_ts<? ORDER BY e.air_ts,e.key LIMIT ?`,
		append(args, from.Unix(), until.Unix(), limit)...)
	if err != nil {
		return nil, err
	}
	entries, err := c.scheduleEffectiveEntries(ctx, items)
	if err != nil {
		return nil, err
	}
	sizes, err := c.seasonSizes(ctx, entries)
	if err != nil {
		return nil, err
	}
	for i := range entries {
		entries[i].SeasonEpisodes = sizes[entries[i].Title.ParentKey]
	}
	return entries, nil
}

// seasonSizes seeks the last mirrored episode of the seasons represented in
// the calendar. The finale badge needs the full season's highest episode
// number, including undated and future episodes outside the requested window.
func (c *Catalog) seasonSizes(ctx context.Context, entries []ScheduleEntry) (map[core.RatingKey]int, error) {
	var episodes []core.Title
	var shows []core.RatingKey
	seen := map[core.RatingKey]bool{}
	for _, entry := range entries {
		t := entry.Title
		if t.Type == core.TypeEpisode && t.ShowKey != 0 && t.ParentKey.Kind() == core.KindSeason && !seen[t.ParentKey] {
			seen[t.ParentKey] = true
			episodes = append(episodes, t)
			shows = append(shows, t.ShowKey)
		}
	}
	chosen, err := c.readShowOrders(ctx, shows)
	if err != nil {
		return nil, err
	}
	out := make(map[core.RatingKey]int, len(episodes))
	if len(episodes) == 0 {
		return out, nil
	}
	seasons := make([][6]any, 0, len(episodes))
	for _, t := range episodes {
		choice := chosen[t.ShowKey]
		seasons = append(seasons, [6]any{t.ShowKey, t.ParentKey, t.ParentKey.Season(), choice.order.Source, choice.order.Kind, store.BoolInt(usesEpisodeLayout(choice))})
	}
	raw, err := json.Marshal(seasons)
	if err != nil {
		return nil, err
	}
	source := `SELECT json_extract(value,'$[0]'),json_extract(value,'$[1]'),json_extract(value,'$[2]'),
		json_extract(value,'$[3]'),json_extract(value,'$[4]'),json_extract(value,'$[5]') FROM json_each(?)`
	if store.DialectOf(c.db) == store.Postgres {
		source = `SELECT CAST(value->>0 AS BIGINT),CAST(value->>1 AS BIGINT),CAST(value->>2 AS BIGINT),
			value->>3,value->>4,CAST(value->>5 AS BIGINT) FROM json_array_elements(CAST(? AS JSON))`
	}
	ctx = c.bindOrderAccount(ctx, c.metadataSources.Get(core.MetadataPlex))
	rows, err := c.db.QueryContext(ctx, c.seasonSizesQuery(source, true), string(raw), orderAccountScope(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		var size int
		if err := rows.Scan(&key, &size); err != nil {
			return nil, err
		}
		out[key] = size
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if c.checkOrderAccount(ctx, core.MetadataPlex) != nil {
		for _, t := range episodes {
			if chosen[t.ShowKey].order.Source == core.MetadataPlex {
				delete(out, t.ParentKey)
			}
		}
	}
	return out, nil
}

func (c *Catalog) seasonSizesQuery(source string, withClaim ...bool) string {
	claim := `m.account_scope='' AND s.provider<>'plex'`
	if len(withClaim) != 0 && withClaim[0] {
		claim = `(m.account_scope='' AND s.provider<>'plex' OR m.account_scope=? AND m.account_scope<>'' AND s.provider='plex')`
	}
	return `WITH target_seasons(show_key,season_key,season,provider,order_kind,uses_layout) AS (` + source + `)
	SELECT x.season_key, COALESCE(CASE WHEN x.uses_layout=0 THEN (
		SELECT e.episode FROM catalog_titles e` + c.indexedBy("catalog_titles_show") + `
		WHERE e.show_key=x.show_key AND e.season=x.season AND e.season>0
		  AND e.type='episode' AND ` + canonicalEpisode("e") + ` AND ` + canonicalSeasonMembership("e") + `
		  AND 3000000000000000+e.show_tmdb*10000+e.season=x.season_key
		ORDER BY e.episode DESC LIMIT 1
	) ELSE (
		SELECT MAX((
			SELECT e.episode FROM catalog_order_episodes e
			WHERE e.show_key=s.show_key AND e.provider=s.provider AND e.order_kind=s.order_kind AND e.season=s.season
			  AND EXISTS (SELECT 1 FROM catalog_titles t WHERE t.key=e.episode_key LIMIT 1 OFFSET 0)
			ORDER BY e.episode DESC LIMIT 1
		))
		FROM catalog_order_seasons s JOIN catalog_order_manifest m USING(show_key,provider,order_kind)
		WHERE s.season_key=x.season_key AND s.show_key=x.show_key
		  AND s.provider=x.provider AND s.order_kind=x.order_kind AND s.season>0 AND ` + claim + `
	) END, 0) FROM target_seasons x`
}

// ScheduledPremieres returns announced seasons whose effective first
// episode has no known air date.
func (c *Catalog) ScheduledPremieres(ctx context.Context, shows []core.RatingKey, from, until time.Time) ([]ScheduleEntry, error) {
	if len(shows) == 0 || !until.After(from) {
		return nil, nil
	}
	scope, args, err := c.calendarEpisodeScope(ctx, uniqueRatingKeys(shows))
	if err != nil {
		return nil, err
	}
	items, err := c.effectiveScheduleRows(ctx, scope+c.scheduledPremieresSQL("")+
		` AND air.air_ts>=? AND air.air_ts<?`, append(args, from.Unix(), until.Unix())...)
	if err != nil {
		return nil, err
	}
	return c.scheduleEffectiveEntries(ctx, items)
}

// ScheduledMovies returns the given movies released in [from, until).
func (c *Catalog) ScheduledMovies(ctx context.Context, keys []core.RatingKey, from, until time.Time) ([]ScheduleEntry, error) {
	if len(keys) == 0 || !until.After(from) {
		return nil, nil
	}
	member, args := c.keyMembership("key", false, keys)
	items, err := c.scheduleRows(ctx, `SELECT `+titleCols+` FROM catalog_titles
		WHERE type='movie' AND adult=0 AND `+member+` AND released_ts>=? AND released_ts<?`,
		append(args, from.Unix(), until.Unix())...)
	if err != nil {
		return nil, err
	}
	return c.scheduleEntries(ctx, items)
}

// PopularScheduledMovies returns the most popular mirrored movies released
// in [from, until), most popular first.
func (c *Catalog) PopularScheduledMovies(ctx context.Context, from, until time.Time, limit int) ([]ScheduleEntry, error) {
	if until.Unix() <= from.Unix() || limit <= 0 {
		return nil, nil
	}
	// Seek the top movies from each UTC bucket in the requested window. A
	// movie below the limit in its own bucket cannot enter the overall top.
	const secondsPerDay = 86400
	first, last := from.Unix()/secondsPerDay, (until.Unix()-1)/secondsPerDay
	buckets := make([]int64, 0, last-first+1)
	for day := first; day <= last; day++ {
		buckets = append(buckets, day)
	}
	encoded, err := json.Marshal(buckets)
	if err != nil {
		return nil, err
	}
	window := func(bucket string) string {
		return ` WHERE type='movie' AND adult=0 AND release_known=1 AND popularity>0
			AND released_ts/86400=` + bucket + ` AND released_ts>=? AND released_ts<?
			ORDER BY popularity DESC,key LIMIT ?`
	}
	var candidates string
	if store.DialectOf(c.db) == store.Postgres {
		candidates = `SELECT p.key,p.popularity FROM json_array_elements_text(CAST(? AS JSON)) d
			CROSS JOIN LATERAL (SELECT key,popularity FROM catalog_titles` +
			window("CAST(d.value AS BIGINT)") + `) p`
	} else {
		candidates = `SELECT json_extract(p.value,'$[0]'),json_extract(p.value,'$[1]')
			FROM json_each(?) d CROSS JOIN json_each((
				SELECT json_group_array(json_array(key,popularity)) FROM (
					SELECT key,popularity FROM catalog_titles` + c.indexedBy("catalog_calendar_movie_popularity") +
			window("d.value") + `))) p`
	}
	items, err := c.scheduleRows(ctx, `WITH candidates(key,popularity) AS (`+candidates+`),
		page AS MATERIALIZED (SELECT key FROM candidates ORDER BY popularity DESC,key LIMIT ?)
		SELECT `+prefixedCols("t")+` FROM page`+c.calendarTitleJoin("page.key"),
		string(encoded), from.Unix(), until.Unix(), limit, limit)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(items, func(a, b core.Title) int {
		return cmp.Or(cmp.Compare(b.Popularity, a.Popularity), cmp.Compare(a.Key, b.Key))
	})
	return c.scheduleEntries(ctx, items)
}

func (c *Catalog) scheduleRows(ctx context.Context, q string, args ...any) ([]core.Title, error) {
	rows, err := c.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Title
	for rows.Next() {
		st, err := scanTitle(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, st.t)
	}
	return out, rows.Err()
}

type scheduleShowMeta struct {
	title, contentRating, enforcementRating string
	certifications                          map[string]string
	adult                                   bool
	poster, backdrop                        string
}

func (c *Catalog) scheduleShowParents(ctx context.Context, items []core.Title) (map[core.RatingKey]*scheduleShowMeta, error) {
	seen := map[core.RatingKey]bool{}
	var keys []core.RatingKey
	for i := range items {
		if k := items[i].ShowKey; k != 0 && !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return nil, nil
	}
	shows := make(map[core.RatingKey]*scheduleShowMeta, len(keys))
	member, args := c.keyMembership("key", false, keys)
	rows, err := c.db.QueryContext(ctx, `SELECT key,title,content_rating,enforcement_rating,certifications,adult,poster,backdrop
		FROM catalog_titles WHERE `+member, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		var adult int
		var certsRaw string
		var meta scheduleShowMeta
		if err := rows.Scan(&key, &meta.title, &meta.contentRating, &meta.enforcementRating, &certsRaw, &adult, &meta.poster, &meta.backdrop); err != nil {
			return nil, err
		}
		meta.adult = adult != 0
		meta.certifications = decodeCertifications(certsRaw)
		shows[key] = &meta
	}
	return shows, rows.Err()
}

// GenresOf reads only the stored genre tags of non-adult mirrored titles.
// Calendar taste scoring uses it to avoid full title hydration (credits,
// trailers, aired counts) for hundreds of followed shows and movies.
func (c *Catalog) GenresOf(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey][]string, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	out := make(map[core.RatingKey][]string, len(keys))
	member, args := c.keyMembership("g.key", false, keys)
	rows, err := c.db.QueryContext(ctx, `SELECT g.key,g.genre FROM catalog_genres g
		JOIN catalog_titles t ON t.key=g.key WHERE t.adult=0 AND `+member, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		var genre string
		if err := rows.Scan(&key, &genre); err != nil {
			return nil, err
		}
		out[key] = append(out[key], genre)
	}
	return out, rows.Err()
}

func (c *Catalog) scheduleEntries(ctx context.Context, items []core.Title) ([]ScheduleEntry, error) {
	return c.hydrateScheduleEntries(ctx, items, nil)
}

func (c *Catalog) hydrateScheduleEntries(ctx context.Context, items []core.Title, schedule []scheduledTitle) ([]ScheduleEntry, error) {
	if len(items) == 0 {
		return nil, nil
	}
	if err := c.hydrateVisibilityFacts(ctx, items); err != nil {
		return nil, err
	}
	if err := c.ProjectEpisodeTitles(ctx, items); err != nil {
		return nil, err
	}

	visibility, err := c.unscopedListReleaseFacts(ctx, items)
	if err != nil {
		return nil, err
	}
	shows, err := c.scheduleShowParents(ctx, items)
	if err != nil {
		return nil, err
	}
	out := make([]ScheduleEntry, 0, len(items))
	for i := range items {
		t := items[i]
		if schedule != nil && t.Type != core.TypeMovie {
			applyScheduleCoordinate(&t, schedule[i])
		}
		if show := shows[t.ShowKey]; show != nil {
			if t.ContentRating == "" {
				t.ContentRating = show.contentRating
			}
			if t.EnforcementRating == "" {
				t.EnforcementRating = show.enforcementRating
			}
			if len(t.ContentRatings) == 0 && len(show.certifications) > 0 {
				t.ContentRatings = show.certifications
			}
			if show.adult {
				t.Adult = true
			}
			if t.ShowTitle == "" {
				t.ShowTitle = show.title
			}
			if t.BackdropPath == "" {
				t.BackdropPath = show.backdrop
			}
		}
		if t.Adult {
			continue
		}
		e := ScheduleEntry{Title: t, Playable: c.visibleTitleAt(visibility, &t)}
		if schedule != nil {
			e.PreciseAirTime = schedule[i].precise != 0
		}
		if t.Type == core.TypeEpisode && !t.EpisodeAirDate.IsZero() {
			e.Title.Released = t.EpisodeAirDate
		}

		if show := shows[t.ShowKey]; show != nil {
			e.ShowPoster = show.poster
		}
		out = append(out, e)
	}
	return out, nil
}

// scheduleQuietAfter is how long after its last episode an ended or
// cancelled show stops being refreshed for the calendar.
const scheduleQuietAfter = 60 * 24 * time.Hour

type scheduleRefreshKey struct{}

func scheduleRefresh(ctx context.Context) bool {
	strict, _ := ctx.Value(scheduleRefreshKey{}).(bool)
	return strict
}

// RefreshSchedule mirrors a followed show's current and announced seasons,
// so the calendar can list their episodes without contacting TMDB on its
// request path. Fresh shows and seasons cost no request (Get's TTLs apply:
// an hour for a returning series' newest season); a settled show is left
// alone.
func (c *Catalog) RefreshSchedule(ctx context.Context, show core.RatingKey) error {
	if show.Kind() != core.KindShow {
		return nil
	}
	ctx = context.WithValue(ctx, scheduleRefreshKey{}, true)
	parent, err := c.storedTitle(ctx, show)
	if err == nil {
		effective, err := c.effectiveEpisodeOrder(ctx, parent)
		if err != nil {
			return err
		}
		if !parent.Adult && providerLayout(parent, effective.Order) {
			if effective.Order.Source == core.MetadataPlex {
				// The calendar consumes committed Plex rows. Following a
				// show doesn't prefetch its Plex order in the background.
				return nil
			}
			return c.refreshProviderSchedule(ctx, parent, effective.Order)
		}
	}
	if !c.MetadataSources().Get(core.MetadataTMDB).Configured() {
		return nil
	}

	t, err := c.getShow(ctx, show.TMDB())
	if err != nil {
		return err
	}
	if t.Adult {
		return nil
	}
	ended := strings.EqualFold(t.Status, "Ended") || strings.EqualFold(t.Status, "Canceled")
	if ended && !t.LastAirDate.IsZero() && c.now().Sub(t.LastAirDate) > scheduleQuietAfter {
		return nil
	}
	rows, err := c.db.QueryContext(ctx, `SELECT season, released_ts FROM catalog_titles s WHERE type='season' AND show_key=? AND season>0 AND `+canonicalSeason("s")+` ORDER BY season DESC LIMIT 2`, int64(show))
	if err != nil {
		return err
	}
	type season struct {
		n        int
		released int64
	}
	var seasons []season
	for rows.Next() {
		var s season
		if err := rows.Scan(&s.n, &s.released); err != nil {
			rows.Close()
			return err
		}
		seasons = append(seasons, s)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(seasons) == 0 {
		return nil
	}
	// The newest season always; the one before it too while the newest has
	// not premiered, because that is the season still airing.
	want := []int{seasons[0].n}
	if len(seasons) > 1 && (seasons[0].released == 0 || seasons[0].released > c.now().Unix()) {
		want = append(want, seasons[1].n)
	}
	var refreshErr error
	for _, n := range want {
		if !episodeKeyFits(n, 0) {
			continue
		}
		if _, err := c.fetchSeason(ctx, show.TMDB(), n); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			refreshErr = errors.Join(refreshErr, err)
		}
	}
	return refreshErr
}
