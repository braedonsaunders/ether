package catalog

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	// genreWindowSort is the size up to which a genre's titles are read from
	// the genre's own index and sorted. A walk in the order of the page finds
	// the titles of a larger genre early. It is also how many titles of the
	// genre such a walk asks for, when a viewer may see few of them.
	genreWindowSort = 8192
	genreWindowStep = 512
)

// genreWindowPage reads a BrowseQuery.GenreWindow page. ok is false for a
// query it does not serve. A library with its own list of titles is one: it
// is read from that list, whatever the genre.
func (c *Catalog) genreWindowPage(ctx context.Context, q core.BrowseQuery, cfg config.Catalog, nowTS int64, limit int) (items []core.Title, ok bool, err error) {
	f := q.Filter
	if !q.GenreWindow || !q.NoTotal || !q.Desc || len(q.SecondarySorts) != 0 || q.SortLastViewed || q.Offset > 0 || q.AfterKey != 0 ||
		q.Sort != core.SortPopularity && (q.Sort != core.SortReleased || !f.KnownAddedDate) ||
		f.Type != core.TypeMovie && f.Type != core.TypeShow || (len(f.Genres) == 1) == f.Anime ||
		ownedLibrarySource(f) || hasRestrictedCatalogueSources(f.CatalogueSources) || f.CollectionMembers != 0 || f.IncludeKeys != nil {
		return nil, false, nil
	}
	genre := c.genreIndexFor(f)
	f.Genres, f.Anime = nil, false
	var titles int
	if err := store.ScanRead(ctx, c.sqliteCatalogueReader(ctx), "SELECT COUNT(*) FROM ("+genre.titles()+" LIMIT ?) AS genre_titles",
		append(slices.Clone(genre.args), genreWindowSort+1), &titles); err != nil {
		return nil, false, err
	}
	if titles == 0 {
		return nil, true, nil
	}
	where, args, err := c.browseWhereForCandidates(ctx, f, false, browseMirrored, cfg, nowTS, false, true)
	if err != nil {
		return nil, false, err
	}
	order := "t.popularity"
	if q.Sort == core.SortReleased {
		order = "t.released_ts"
	}
	var page []core.RatingKey
	switch {
	case titles <= genreWindowSort:
		query, bind := genre.sorted(c, order, where, args, limit)
		page, err = c.genreWindowKeys(ctx, query, bind)
	case q.Sort == core.SortReleased:
		page, err = c.genreWindowKeys(ctx, "SELECT t.key FROM catalog_titles t"+c.indexedBy(titleReleasedIndex)+" WHERE "+genre.has("t.key")+
			" AND "+where+" ORDER BY t.released_ts DESC, t.key LIMIT ?", append(append(slices.Clone(genre.args), args...), limit))
	case c.rankReady.Load():
		page, err = c.genreRankKeys(ctx, genre, f.Type, where, args, limit)
	default:
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	items, err = c.titlesInKeyOrder(ctx, page)
	return items, true, err
}

// genreIndex reads one genre, or the anime keyword, for one type of title.
type genreIndex struct {
	from, named string
	args        []any
	first, end  int64
}

func (c *Catalog) genreIndexFor(f core.Filter) genreIndex {
	table, column, index, value := "catalog_keywords", "keyword", "catalog_keywords_console_lower", "anime"
	if !f.Anime {
		table, column, index, value = "catalog_genres", "genre", "catalog_genres_folded_key", strings.ToLower(strings.TrimSpace(f.Genres[0]))
	}
	g := genreIndex{from: table + " g", first: int64(core.MovieKey(0)), end: int64(core.ShowKey(0))}
	g.named, g.args = store.FoldShadowEqSQL(store.DialectOf(c.db), "g."+column, "g."+column+"_fold", value)
	if store.IsASCII(value) {
		g.from += c.indexedBy(index)
	}
	if f.Type == core.TypeShow {
		g.first, g.end = g.end, 2*g.end-g.first
	}
	return g
}

func (g genreIndex) titles() string {
	return fmt.Sprintf("SELECT g.key FROM %s WHERE %s AND g.key>=%d AND g.key<%d", g.from, g.named, g.first, g.end)
}

func (g genreIndex) has(key string) string {
	return "EXISTS (SELECT 1 FROM " + g.from + " WHERE " + g.named + " AND g.key=" + key + " LIMIT 1 OFFSET 0)"
}

// sorted reads every title of the genre by key.
func (g genreIndex) sorted(c *Catalog, order, where string, args []any, limit int) (string, []any) {
	return "SELECT t.key FROM catalog_titles t" + c.ratingKeyPageHint() + " WHERE " + c.keySubqueryCondition("t.key", g.titles()) + " AND " + where +
		" ORDER BY " + order + " DESC, t.key LIMIT ?", append(append(slices.Clone(g.args), args...), limit)
}

// genreRankKeys walks the popularity order for the genre and asks where of
// the titles it meets, a step at a time.
func (c *Catalog) genreRankKeys(ctx context.Context, genre genreIndex, typ core.MediaType, where string, args []any, limit int) ([]core.RatingKey, error) {
	var page []core.RatingKey
	var rank float64
	var last core.RatingKey
	for met := 0; met < genreWindowSort && len(page) < limit; met += genreWindowStep {
		query := "SELECT r.key,CAST(r.rk AS DOUBLE PRECISION) FROM catalog_rank r WHERE r.type=? AND r.browsable=1 AND r.adult=0 AND " + genre.has("r.key")
		bind := append([]any{string(typ)}, genre.args...)
		if last != 0 {
			query += " AND r.rk>=? AND (r.rk>? OR r.key>?)"
			bind = append(bind, rank, rank, int64(last))
		}
		rows, err := store.QueryRead(ctx, c.sqliteCatalogueReader(ctx), query+" ORDER BY r.rk, r.key LIMIT ?", append(bind, genreWindowStep)...)
		if err != nil {
			return nil, err
		}
		var step []core.RatingKey
		for rows.Next() {
			var key int64
			if err := rows.Scan(&key, &rank); err != nil {
				rows.Close()
				return nil, err
			}
			last = core.RatingKey(key)
			step = append(step, last)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
		if len(step) == 0 {
			break
		}
		member, bind := c.keyMembership("t.key", false, step)
		seen, err := c.genreWindowKeys(ctx, "SELECT t.key FROM catalog_titles t"+c.ratingKeyPageHint()+" WHERE "+member+" AND "+where, append(bind, args...))
		if err != nil {
			return nil, err
		}
		shown := make(map[core.RatingKey]bool, len(seen))
		for _, key := range seen {
			shown[key] = true
		}
		for _, key := range step {
			if shown[key] && len(page) < limit {
				page = append(page, key)
			}
		}
		if len(step) < genreWindowStep {
			break
		}
	}
	return page, nil
}

func (c *Catalog) genreWindowKeys(ctx context.Context, query string, args []any) ([]core.RatingKey, error) {
	rows, err := store.QueryRead(ctx, c.sqliteCatalogueReader(ctx), query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []core.RatingKey
	for rows.Next() {
		var key int64
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		keys = append(keys, core.RatingKey(key))
	}
	return keys, rows.Err()
}
