package catalog

import (
	"context"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The first cold movie jump with measured excess work starts at 6,000.
// Keep the shallow query plans, including the existing sequential seek.
const postgresDeepMovieOffset = 6000

func (c *Catalog) postgresDeepMoviePage(ctx context.Context, q core.BrowseQuery, offset int) bool {
	f := q.Filter
	if offset < postgresDeepMovieOffset || !core.ExactListingTotal(ctx) || store.DialectOf(c.db) != store.Postgres ||
		q.NoTotal || q.AfterKey != 0 || q.CursorPage || len(q.SecondarySorts) != 0 ||
		f.Type != core.TypeMovie || f.LocalOnly || f.IncludeKeys != nil || len(f.CatalogueSources) != 0 {
		return false
	}
	if !(q.Sort == core.SortTitle && !q.Desc || q.Sort == core.SortAdded && q.Desc) {
		return false
	}
	// These checks only choose a query shape. Every original predicate
	// still applies before the offset, including manual library admission.
	f.ManualLibraryID, f.KnownAddedDate = 0, false
	f.StepAsideProtocol, f.StepAsideRevision, f.StepAsideSessionKeys = "", 0, nil
	return walkableFilter(f)
}

func postgresDeepMoviePageSQL(q core.BrowseQuery, where string) string {
	if q.Filter.ManualLibraryID != 0 {
		// Keep the manual columns out of the ordered candidate read. The
		// correlated lookup can use the existing partial manual-title index.
		where = strings.Replace(where, manualLibraryPredicate,
			`NOT EXISTS (SELECT 1 FROM catalog_titles mt WHERE mt.key=t.key AND mt.manual_type<>'' AND mt.manual_library<>? LIMIT 1 OFFSET 0)`, 1)
	}
	column := browseSortColumn("t", q.Filter.Type, q.Sort)
	dir := " ASC"
	if q.Desc {
		dir = " DESC"
	}
	// Carry the sort value through the limited page. The correlated LIMIT
	// keeps the full title lookup parameterized by each selected page key.
	// Both reads share one SQL snapshot.
	return `SELECT ` + prefixedCols("t") + ` FROM (SELECT t.key AS page_key, ` + column + ` AS page_sort
		FROM catalog_titles t WHERE ` + where + ` ORDER BY ` + browseOrder(q) + browseKeyOrder("t", q) + ` LIMIT ? OFFSET ?) p
		CROSS JOIN LATERAL (SELECT ` + prefixedCols("hit") + ` FROM catalog_titles hit WHERE hit.key=p.page_key LIMIT 1) t
		ORDER BY p.page_sort` + dir + `, p.page_key ASC`
}
