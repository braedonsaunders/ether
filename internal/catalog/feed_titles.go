package catalog

import (
	"cmp"
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// FeedTitles reads what is stored of the films and shows among keys that a
// feed's row can call them: their names and IDs, whether they are anime, and of
// an anime show its episode order. It takes four queries for each 200 keys and one
// for each such show, asks no metadata provider and leaves out what is for adults.
func (c *Catalog) FeedTitles(ctx context.Context, keys []core.RatingKey) (out []core.Title, err error) {
	db := store.WorkDB(ctx, c.db)
	for part := range store.Chunks(keys, 200) {
		at := map[core.RatingKey]*core.Title{}
		where, args := c.keyMembership("key", false, part)
		rows, err := db.QueryContext(ctx, `SELECT key,type,tmdb_id,imdb,tvdb,title,original_title,english_title,year,language FROM catalog_titles WHERE adult=0 AND `+where, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			t := &core.Title{}
			if err = rows.Scan(&t.Key, &t.Type, &t.IDs.TMDB, &t.IDs.IMDB, &t.IDs.TVDB, &t.Title, &t.OriginalTitle, &t.EnglishTitle, &t.Year, &t.Language); err != nil {
				break
			}
			at[t.Key] = t
		}
		err = cmp.Or(err, rows.Err())
		rows.Close()
		if err != nil {
			return nil, err
		}
		for _, fact := range []struct {
			query string
			into  func(*core.Title) *[]string
		}{
			{`SELECT key,title FROM catalog_alt_titles WHERE `, func(t *core.Title) *[]string { return &t.AlternativeTitles }},
			{`SELECT key,genre FROM catalog_genres WHERE `, func(t *core.Title) *[]string { return &t.Genres }},
			{`SELECT key,keyword FROM catalog_keywords WHERE `, func(t *core.Title) *[]string { return &t.Keywords }},
		} {
			rows, err := db.QueryContext(ctx, fact.query+where+` ORDER BY 1,2`, args...)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				var key core.RatingKey
				var value string
				if err = rows.Scan(&key, &value); err != nil {
					break
				}
				if t := at[key]; t != nil {
					list := fact.into(t)
					*list = append(*list, value)
				}
			}
			err = cmp.Or(err, rows.Err())
			rows.Close()
			if err != nil {
				return nil, err
			}
		}
		for _, key := range part {
			t := at[key]
			if t == nil {
				continue
			}
			delete(at, key) // once
			if t.Type == core.TypeShow && t.IsAnime() {
				order, err := c.effectiveEpisodeOrder(ctx, t)
				if err != nil {
					return nil, err
				}
				t.EpisodeOrder = order.Order
			}
			out = append(out, *t)
		}
	}
	return out, nil
}
