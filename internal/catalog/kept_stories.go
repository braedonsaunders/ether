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

// StoredLayout is CachedEpisodeLayout with, for each season, whether it is
// known to be all there (seasonCount.whole). keyed says that the season in an
// episode's key is its season.
func (c *Catalog) StoredLayout(ctx context.Context, show core.RatingKey) (l EpisodeLayout, whole map[int]bool, keyed bool, err error) {
	l, _, err = c.CachedEpisodeLayout(ctx, show)
	if err != nil {
		return l, nil, false, err
	}
	t, err := c.bareStoredTitle(ctx, show)
	if err != nil {
		return l, nil, false, err
	}
	counts, _, err := c.seasonCounts(ctx, c.metadataReader(ctx), t, l.Order)
	if err != nil {
		return l, nil, false, err
	}
	stored := map[int]int{}
	for _, e := range l.Episodes {
		stored[e.Season]++
	}
	whole = make(map[int]bool, len(l.Seasons))
	for season := range l.Seasons {
		whole[season] = counts[season].whole(stored[season])
	}
	return l, whole, !providerLayout(t, l.Order), nil
}
