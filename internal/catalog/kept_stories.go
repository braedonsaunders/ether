package catalog

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// StoredStories reads the stored episodes among keys with their providers'
// ids and their show, numbered in the order the show is shown in. It asks no
// provider, and any other key is left out.
func (c *Catalog) StoredStories(ctx context.Context, keys []core.RatingKey) ([]core.Title, error) {
	var out []core.Title
	for part := range store.Chunks(keys, 200) {
		where, args := c.keyMembership("key", false, part)
		rows, err := c.db.QueryContext(ctx, `SELECT key,type,show_key,tmdb_id,tvdb,imdb,season,episode FROM catalog_titles WHERE type='episode' AND `+where, args...)
		if err != nil {
			return nil, err
		}
		batch := make([]core.Title, 0, len(part))
		for rows.Next() {
			var t core.Title
			if err := rows.Scan(&t.Key, &t.Type, &t.ShowKey, &t.IDs.TMDB, &t.IDs.TVDB, &t.IDs.IMDB, &t.Season, &t.Episode); err != nil {
				rows.Close()
				return nil, err
			}
			batch = append(batch, t)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
		if err := c.ProjectEpisodeTitles(ctx, batch); err != nil {
			return nil, err
		}
		out = append(out, batch...)
	}
	return out, nil
}

// StoredLayout is CachedEpisodeLayout with, for each season, whether at least
// as many of its episodes are stored as its provider says it has. keyed says
// that the season in an episode's key is its season.
func (c *Catalog) StoredLayout(ctx context.Context, show core.RatingKey) (l EpisodeLayout, whole map[int]bool, keyed bool, err error) {
	l, _, err = c.CachedEpisodeLayout(ctx, show)
	if err != nil {
		return l, nil, false, err
	}
	counts := map[int]int{}
	rows, err := c.db.QueryContext(ctx, `SELECT season,child_count FROM catalog_titles`+c.indexedBy("catalog_titles_show_seasons")+` WHERE show_key=? AND type='season' AND key<5000000000000000`, show)
	if err != nil {
		return l, nil, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var season, count int
		if err := rows.Scan(&season, &count); err != nil {
			return l, nil, false, err
		}
		counts[season] = count
	}
	if err := rows.Err(); err != nil {
		return l, nil, false, err
	}
	rows.Close()
	if keyed = l.Order == tmdbAired && !show.Allocated(); !keyed {
		seasons, _, err := c.orderManifest(ctx, show, l.Order)
		if err != nil {
			return l, nil, false, err
		}
		specials := counts[0] // the catalogue's own, unless the order has some
		counts = map[int]int{0: specials}
		for _, s := range seasons {
			if counts[s.Season] = s.EpisodeCount; s.fetched <= 0 {
				counts[s.Season] = 0
			}
		}
	}
	stored := map[int]int{}
	for _, e := range l.Episodes {
		stored[e.Season]++
	}
	whole = make(map[int]bool, len(counts))
	for season := range l.Seasons {
		whole[season] = counts[season] > 0 && stored[season] >= counts[season]
	}
	return l, whole, keyed, nil
}
