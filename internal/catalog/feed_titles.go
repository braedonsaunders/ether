package catalog

import (
	"cmp"
	"context"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// FeedTitles reads what is stored of the films and shows among keys that a
// feed's row can call them: their names and IDs, whether they are anime, and of
// an anime show its episode order. It takes four queries for each 200 keys and one
// for each such show, asks no metadata provider and leaves out what is for adults.
func (c *Catalog) FeedTitles(ctx context.Context, keys []core.RatingKey) (out []core.Title, err error) {
	out, _, err = c.namedTitles(ctx, keys, false)
	return out, err
}

// AllTitleNames is FeedTitles for a question that no kept title may be left out of: with what is
// for adults, and each title under the key it was asked for, also when it was matched to
// another one since. shown are those whose details nobody has read: they have the names that
// a list or a search showed them with, which are not all. The order of the episodes is not read.
func (c *Catalog) AllTitleNames(ctx context.Context, keys []core.RatingKey) (out, shown []core.Title, err error) {
	now, err := c.ResolveTitleAliases(ctx, keys)
	if err != nil {
		return nil, nil, err
	}
	asked, of := make([]core.RatingKey, 0, len(keys)), map[core.RatingKey][]core.RatingKey{}
	for _, key := range keys {
		to := cmp.Or(now[key], key)
		if of[to] == nil {
			asked = append(asked, to)
		}
		of[to] = append(of[to], key)
	}
	titles, less, err := c.namedTitles(ctx, asked, true)
	if err != nil {
		return nil, nil, err
	}
	for i, t := range slices.Concat(titles, less) {
		keys := of[t.Key]
		delete(of, t.Key)
		for _, key := range keys {
			if t.Key = key; i < len(titles) {
				out = append(out, t)
			} else {
				shown = append(shown, t)
			}
		}
	}
	for to, keys := range of { // without a row
		if t, ok := c.summaryTitle(to); ok {
			for _, key := range keys {
				t.Key = key
				shown = append(shown, t)
			}
		}
	}
	return out, shown, nil
}

func (c *Catalog) namedTitles(ctx context.Context, keys []core.RatingKey, all bool) (out, shown []core.Title, err error) {
	db, visible := store.WorkDB(ctx, c.db), `adult=0 AND `
	if all {
		visible = ``
	}
	for part := range store.Chunks(keys, 200) {
		at, detailed := map[core.RatingKey]*core.Title{}, map[core.RatingKey]bool{}
		where, args := c.keyMembership("key", false, part)
		rows, err := db.QueryContext(ctx, `SELECT key,type,tmdb_id,imdb,tvdb,title,original_title,english_title,year,language,manual_search,detail FROM catalog_titles WHERE `+visible+where, args...)
		if err != nil {
			return nil, nil, err
		}
		for rows.Next() {
			t, detail := &core.Title{}, 0
			if err = rows.Scan(&t.Key, &t.Type, &t.IDs.TMDB, &t.IDs.IMDB, &t.IDs.TVDB, &t.Title, &t.OriginalTitle, &t.EnglishTitle, &t.Year, &t.Language, &t.ManualSearch, &detail); err != nil {
				break
			}
			at[t.Key], detailed[t.Key] = t, detail != 0
		}
		err = cmp.Or(err, rows.Err())
		rows.Close()
		if err != nil {
			return nil, nil, err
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
				return nil, nil, err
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
				return nil, nil, err
			}
		}
		for _, key := range part {
			t := at[key]
			if t == nil {
				continue
			}
			delete(at, key) // once
			if !all && t.Type == core.TypeShow && t.IsAnime() {
				order, err := c.effectiveEpisodeOrder(ctx, t)
				if err != nil {
					return nil, nil, err
				}
				t.EpisodeOrder = order.Order
			}
			if all && !detailed[key] {
				shown = append(shown, *t)
				continue
			}
			out = append(out, *t)
		}
	}
	return out, shown, nil
}
