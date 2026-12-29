package catalog

import (
	"context"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// An index holds a value ascending and, when that comes last, the titles without one
// behind it. Read backwards it begins with those without. The order "highest first,
// without a value last" is not in it as a whole, and both databases then read and sort
// every title for one page. But each group of titles by itself is in the order of the
// index, one way or the other, and the groups follow each other.

// pageGroup is a condition on the titles of a group and their order.
type pageGroup struct{ where, order string }

// pageOfGroups reads the titles of from that where admits, one group after the other
// until the page is full.
func (c *Catalog) pageOfGroups(ctx context.Context, from, key, where string, args []any, groups []pageGroup, offset, limit int) ([]core.Title, error) {
	keys, err := c.keysOfGroups(ctx, "SELECT "+key+" FROM "+from+" WHERE "+where, args, groups, offset+limit)
	if err != nil || len(keys) <= offset {
		return nil, err
	}
	return c.titlesInKeyOrder(ctx, keys[offset:])
}

func (c *Catalog) keysOfGroups(ctx context.Context, query string, args []any, groups []pageGroup, most int) (keys []core.RatingKey, err error) {
	var db store.Querier = c.sqliteCatalogueReader(ctx)
	// Of films and series PostgreSQL knows how many a genre or a year admits, and sorts
	// those where that is less work. What a series admits it can't tell (beginInIndexOrder).
	if store.DialectOf(c.db) == store.Postgres && !strings.Contains(query, " FROM catalog_titles t") {
		tx, err := c.beginInIndexOrder(ctx)
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		db = tx
	}
	for _, group := range groups {
		rows, err := store.QueryRead(ctx, db, query+" AND "+group.where+" ORDER BY "+group.order+" LIMIT ?", append(slices.Clone(args), most-len(keys))...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var key int64
			if err := rows.Scan(&key); err != nil {
				rows.Close()
				return nil, err
			}
			keys = append(keys, core.RatingKey(key))
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
		if len(keys) == most {
			break
		}
	}
	return keys, nil
}

// manyWithout reports whether q begins with the highest value of a column in which many
// titles have none, which is zero: most seasons have no length and half of the films no
// rating. Of equal ones a page needs those with the lowest keys, and read backwards an
// index gives those last. So the titles without are a group of their own.
func manyWithout(q core.BrowseQuery) bool {
	return q.Desc && len(q.SecondarySorts) == 0 && len(q.SortTerms) == 0 && !q.SortLastViewed &&
		(q.Sort == core.SortYear || q.Sort == core.SortRating || q.Sort == core.SortDuration)
}

// wholeType reports whether f admits most titles of its type, but for a viewer's own
// limits. A genre or a year has an index of its own, which can be the shorter way.
func wholeType(f core.Filter) bool {
	return walkableFilter(f) && len(f.Genres) == 0 && len(f.Years) == 0 && f.YearFrom == 0 && f.YearTo == 0
}

// readsEveryTitle reports whether a total of f has to look at every title of a type: f
// asks each what it is, and nothing in f finds its few titles by an index of its own.
func readsEveryTitle(f core.Filter) bool {
	if f.Type != core.TypeMovie && f.Type != core.TypeShow || f.IncludeKeys != nil || hasRestrictedCatalogueSources(f.CatalogueSources) {
		return false
	}
	f.CatalogueSources, f.ManualLibraryID, f.KnownAddedDate = nil, 0, false
	f.StepAsideProtocol, f.StepAsideRevision, f.StepAsideSessionKeys = "", 0, nil
	if f.Group != nil && unwatchedOnly(*f.Group) {
		f.Group = nil
	}
	return wholeType(f) && len(f.IncludeCollectionNames) == 0 && len(f.ReleasedFilters) == 0 && f.MinRating == 0 && f.MinRuntime == 0 && f.MaxRuntime == 0 &&
		f.FirstCharacter == "" && f.NameStartsWith == "" && f.NameStartsWithOrGreater == "" && f.NameLessThan == ""
}

// countIndexHint names the index for a total of f on SQLite. For one that reads every
// title it is the one in the order of the titles' own rows, which a viewer's limits read.
// SQLite may choose one in another order: then each row is a read of its own, 45 s for a
// library of 1.3 million on a slow disk, against 7.
func (c *Catalog) countIndexHint(f core.Filter, where string) string {
	if hint := c.browseIndexHint(f); hint != "" {
		return hint
	}
	if !readsEveryTitle(f) || !strings.Contains(where, "t.browsable=1") || !strings.Contains(where, "t.adult=0") {
		return ""
	}
	return c.indexedBy(keysetIndex)
}

// highestFirst are the groups of manyWithout.
func highestFirst(column, key string) []pageGroup {
	return []pageGroup{
		{column + ">0", column + " DESC, " + key},
		{column + "=0", key},
		{column + "<0", column + " DESC, " + key},
	}
}

// belowValue are the ranges behind the titles that have value in column, highest first,
// each a condition with that value where it asks for one.
func belowValue(q core.BrowseQuery, column string, value any) []seekRange {
	below := seekRange{pred: " AND " + column + "<?", args: []any{value}}
	switch v := value.(type) {
	case int64:
		if v <= 0 {
			return []seekRange{below}
		}
	case float64:
		if v <= 0 {
			return []seekRange{below}
		}
	default:
		return []seekRange{below}
	}
	if !manyWithout(q) {
		return []seekRange{below}
	}
	below.pred += " AND " + column + ">0"
	return []seekRange{below, {pred: " AND " + column + "=0"}, {pred: " AND " + column + "<0"}}
}

// readsInOrder reports whether index, or the one that took its place, is there to read
// groups from. While an upgrade builds it each group would read every title.
func (c *Catalog) readsInOrder(index string) bool {
	return store.DialectOf(c.db) == store.Postgres || c.indexedBy(index) != ""
}

// valueIs is a condition on whether expression, the first column of an index, is true.
func (c *Catalog) valueIs(expression string, is bool) string {
	switch {
	case store.DialectOf(c.db) == store.SQLite && is:
		return "(" + expression + ")=1"
	case store.DialectOf(c.db) == store.SQLite:
		return "(" + expression + ")=0"
	case is:
		return "(" + expression + ") IS TRUE"
	}
	return "(" + expression + ") IS FALSE"
}
