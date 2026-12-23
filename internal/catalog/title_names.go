package catalog

import (
	"cmp"
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// TitleNames reads the stored names of titles by key: one query per 200
// keys, with no visibility or release-window filter, so a title is named
// whether or not it is released. Only key, type, title, year, show title,
// season, episode and release date are set.
func (c *Catalog) TitleNames(ctx context.Context, keys []core.RatingKey) ([]core.Title, error) {
	var out []core.Title
	for part := range store.Chunks(keys, 200) {
		where, args := c.keyMembership("key", false, part)
		rows, err := c.db.QueryContext(ctx, `SELECT key,type,title,year,show_title,season,episode,released_ts FROM catalog_titles WHERE `+where, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var t core.Title
			var released int64
			if err = rows.Scan(&t.Key, &t.Type, &t.Title, &t.Year, &t.ShowTitle, &t.Season, &t.Episode, &released); err != nil {
				break
			}
			if released != 0 {
				t.Released = time.Unix(released, 0).UTC()
			}
			out = append(out, t)
		}
		err = cmp.Or(err, rows.Err())
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}
