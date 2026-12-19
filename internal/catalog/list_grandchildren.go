package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

// StoredGrandchildren returns, for each of shows it can answer from the
// mirror, exactly what Grandchildren would: the episodes of the show's
// listable seasons, in season and episode order. It answers a show only when
// Grandchildren would not wait on TMDB: the show has its details and every
// listable season is detailed with episodes stored. A stale season that
// Grandchildren would refresh behind the read is refreshed behind this read
// too. Shows it omits must go through Grandchildren. A list page counting
// many shows' episodes reads them in a few batched statements instead of a
// dozen per show.
func (c *Catalog) StoredGrandchildren(ctx context.Context, shows []core.RatingKey) (map[core.RatingKey][]core.Title, error) {
	return c.storedGrandchildrenBatch(ctx, shows, true)
}

// StoredEpisodeCandidates has the same episode membership and order as
// StoredGrandchildren, but reads only keys, season names, numbering, release dates and adult flags.
// It supports next-episode selection and counts for viewers with no title
// restrictions. Callers must load a chosen title fully before availability
// filters, restricted-viewer policies or rendering it.
func (c *Catalog) StoredEpisodeCandidates(ctx context.Context, shows []core.RatingKey) (map[core.RatingKey][]core.Title, error) {
	return c.storedGrandchildrenBatch(ctx, shows, false)
}

func (c *Catalog) storedGrandchildrenBatch(ctx context.Context, shows []core.RatingKey, full bool) (map[core.RatingKey][]core.Title, error) {
	out := map[core.RatingKey][]core.Title{}
	shows = uniqueRatingKeys(shows)
	if len(shows) == 0 {
		return out, nil
	}
	for _, id := range shows {
		out[id] = []core.Title{}
	}
	scope, args, err := c.currentEpisodeScope(ctx, shows)
	if err != nil {
		return nil, err
	}
	now := c.now()
	args = append(args, now.Unix(), now.UTC().Format(time.DateOnly))
	from := scopedEpisodeTitles + ` LEFT JOIN catalog_titles s ON s.key=e.season_key
 WHERE t.key=e.key AND t.adult=0 AND ` + c.orPlaybackPin("t", scopedAired) + `
 ORDER BY e.show_key,e.season,e.episode,e.key`
	var items []core.Title
	if full {
		items, err = c.queryPagedTitles(ctx, scope+`SELECT `+prefixedCols("t")+from, args...)
	} else {
		items, err = c.queryEpisodeCandidates(ctx, scope+`SELECT t.key,e.show_key,e.season,e.episode,
 CASE WHEN e.uses_layout=1 THEN COALESCE(`+c.scheduleDateSQL("e.air_date")+`,0) ELSE e.air_ts END,
 t.adult,COALESCE(s.title,t.season_title)`+from, args...)
	}
	if err != nil {
		return nil, err
	}
	for _, title := range items {
		out[title.ShowKey] = append(out[title.ShowKey], title)
	}
	return out, nil
}

// queryEpisodeCandidates deliberately does not populate the full-title cache.
// Episode release/adult guards match queryTitles; episodes have no home-release
// date or hydrated season counts to resolve.
func (c *Catalog) queryEpisodeCandidates(ctx context.Context, query string, args ...any) ([]core.Title, error) {
	rows, err := c.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Title
	now := c.now()
	for rows.Next() {
		t := core.Title{Type: core.TypeEpisode, EpisodeOrder: tmdbAired}
		var released int64
		if err := rows.Scan(&t.Key, &t.ShowKey, &t.Season, &t.Episode, &released, &t.Adult, &t.SeasonTitle); err != nil {
			return nil, err
		}
		if released != 0 {
			t.Released = time.Unix(released, 0).UTC()
		}
		t.ParentKey, t.EpisodeAirDate = t.Key.Parent(), t.Released
		if !t.Adult && (t.IsReleased(now) || c.HasPlaybackPin(t.Key)) {
			out = append(out, t)
		}
	}
	return out, rows.Err()
}

// HomeGroupEpisodes reads the committed canonical tree for shows that support
// viewer episode groups. Home can use a partial mirror without fetching seasons.
func (c *Catalog) HomeGroupEpisodes(ctx context.Context, shows []core.RatingKey) (map[core.RatingKey][]core.Title, error) {
	out := make(map[core.RatingKey][]core.Title, len(shows))
	memoKey := func(show core.RatingKey) string {
		return fmt.Sprintf("catalog:home-group-episodes:%p:%d", c, show)
	}
	var missing []core.RatingKey
	for _, show := range uniqueRatingKeys(shows) {
		if episodes, ok := reqmemo.Lookup[[]core.Title](ctx, memoKey(show)); ok {
			out[show] = episodes
		} else {
			missing = append(missing, show)
		}
	}
	if len(missing) > 0 {
		episodes, err := c.readHomeGroupEpisodes(ctx, missing)
		if err != nil {
			return nil, err
		}
		for _, show := range missing {
			out[show], _ = reqmemo.Do(ctx, memoKey(show), func() ([]core.Title, error) { return episodes[show], nil })
		}
	}
	return out, nil
}

func (c *Catalog) readHomeGroupEpisodes(ctx context.Context, shows []core.RatingKey) (map[core.RatingKey][]core.Title, error) {
	out := make(map[core.RatingKey][]core.Title, len(shows))
	now := c.now()
	scope, args := c.keyMembership("t.show_key", false, shows)
	dates := c.seasonDates("t", now.Unix())
	query := `SELECT ` + prefixedCols("t") + `,
 CASE WHEN t.type='season' THEN ` + dates.premiere + ` END,
 CASE WHEN t.type='season' THEN ` + dates.eligible + ` END
 FROM catalog_titles t WHERE ` + scope + ` AND
 ((t.type='season' AND ` + canonicalSeason("t") + `) OR (t.type='episode' AND ` + canonicalEpisode("t") + ` AND ` + canonicalSeasonMembership("t") + ` AND t.adult=0))
 ORDER BY t.show_key, t.season, t.episode, t.key`
	type seasonKey struct {
		show   core.RatingKey
		number int
	}
	pinned := make(map[seasonKey]bool)
	if c.playbackPins.Load() != nil {
		for _, pair := range c.pinSnapshot().seasons {
			pinned[seasonKey{core.RatingKey(pair[0]), int(pair[1])}] = true
		}
	}
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	listable := make(map[seasonKey]bool)
	hasSeasons := make(map[core.RatingKey]bool)
	var episodes []core.Title
	for rows.Next() {
		var premiere, count sql.NullInt64
		record, err := scanTitle(rows, &premiere, &count)
		if err != nil {
			return nil, err
		}
		row := record.t
		if row.Type == core.TypeSeason {
			hasSeasons[row.ShowKey] = true
			key := seasonKey{row.ShowKey, row.Season}
			row.ChildCount = int(count.Int64)
			if premiere.Valid {
				row.Released = time.Unix(premiere.Int64, 0).UTC()
			}
			listable[key] = !row.Adult && (listableSeason(&row, now) || pinned[key])
		} else if row.IsReleased(now) || c.HasPlaybackPin(row.Key) {
			episodes = append(episodes, row)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	kept := episodes[:0]
	for _, row := range episodes {
		if listable[seasonKey{row.ShowKey, row.Season}] || !hasSeasons[row.ShowKey] && !c.TMDBConfigured() {
			kept = append(kept, row)
		}
	}
	if err := c.hydrateTitleFacts(ctx, kept, factsFull); err != nil {
		return nil, err
	}
	for _, row := range kept {
		out[row.ShowKey] = append(out[row.ShowKey], row)
	}
	return out, nil
}
