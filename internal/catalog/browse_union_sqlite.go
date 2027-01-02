package catalog

import (
	"cmp"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// walkable reports whether every library's rules are questions to one title.
// A filter that finds its few titles through an index of its own (a genre, a
// person, a list) is better started there.
func (u titleUnionScopes) walkable() bool {
	if u.person != 0 {
		return false
	}
	for _, typ := range []core.MediaType{core.TypeMovie, core.TypeShow} {
		var asked, broad bool
		for _, scope := range u.scopes {
			f := scope.filter
			if f.Type != "" && f.Type != typ {
				continue
			}
			asked, broad = true, broad || !hasRestrictedCatalogueSources(f.CatalogueSources)
			if f.IncludeKeys != nil || len(f.Genres) > 0 {
				return false
			}
			f.ManualLibraryID = 0
			f.StepAsideProtocol, f.StepAsideRevision, f.StepAsideSessionKeys = "", 0, nil
			f.CatalogueSources, f.KnownAddedDate = nil, false
			if f.Group != nil && unwatchedOnly(*f.Group) {
				f.Group = nil // Most titles are unwatched. The watched few have an index of their own.
			}
			if !walkableFilter(f) {
				return false
			}
		}
		if asked && !broad {
			return false
		}
	}
	return true
}

// planTitleUnionTypes reads films and series apart on SQLite, each with the rules
// of their own libraries as one closed question to a title, in the order of an
// index, so the read ends with the page. In one question for both types and
// without an index the long rules of a share were put to every title there is:
// 4 to 12 s for a page of films and series with 1.28 million titles.
func (c *Catalog) planTitleUnionTypes(q core.BrowseQuery, plan *titleUnionPlan) {
	if store.DialectOf(c.db) != store.SQLite || len(plan.scopes.scopes) == 0 || len(plan.nativeRanks) > 0 || plan.moviePopularityWhere != "" || !plan.scopes.walkable() ||
		len(q.SecondarySorts) != 0 || len(q.SortTerms) != 0 {
		return
	}
	var ranks []titleUnionSource
	for _, typ := range []core.MediaType{core.TypeMovie, core.TypeShow} {
		where, args := plan.scopes.closedTypeScope(typ)
		if where == "" {
			continue
		}
		walks := c.titleUnionWalks(q, typ)
		if len(walks) == 0 {
			return
		}
		for _, walk := range walks {
			ranks = append(ranks, titleUnionSource{
				TitleBrowseRank: core.TitleBrowseRank{
					SQL:  "SELECT t.key AS rating_key, " + walk.value + " AS sort_value, t.sort_title FROM " + walk.from + " WHERE " + walk.where + " AND " + where,
					Args: append(slices.Clone(walk.args), args...),
				},
				order: " ORDER BY " + walk.order, typ: typ, reversed: walk.reversed, seek: walk.seek,
			})
		}
	}
	plan.nativeRanks = ranks
}

// planTitleUnionCounts counts films and series apart on SQLite, like the page. A
// total goes through every title, or, for a viewer who may see next to nothing,
// the capped one does: each is asked the rules of its own type once.
func (c *Catalog) planTitleUnionCounts(plan *titleUnionPlan) {
	if store.DialectOf(c.db) != store.SQLite || len(plan.scopes.scopes) == 0 || !plan.scopes.walkable() {
		return
	}
	var all, capped []string
	var allArgs, cappedArgs []any
	index := c.indexedBy(keysetIndex)
	for _, scope := range plan.scopes.scopes {
		f := scope.filter
		f.Type = cmp.Or(f.Type, core.TypeMovie) // One without a type is for both.
		if hasRestrictedCatalogueSources(f.CatalogueSources) {
			f.CatalogueSources = nil // Beside it stands a library of all titles (walkable).
		}
		if !readsEveryTitle(f) {
			index = ""
		}
	}
	for _, typ := range []core.MediaType{core.TypeMovie, core.TypeShow} {
		where, args := plan.scopes.closedTypeScope(typ)
		if where == "" {
			continue
		}
		matches := "SELECT 1 FROM catalog_titles t WHERE " + where
		all, allArgs = append(all, "SELECT 1 FROM catalog_titles t"+index+" WHERE "+forManyTitles(where)), append(allArgs, args...)
		capped = append(capped, "SELECT 1 FROM ("+matches+" LIMIT ?) type_matches")
		cappedArgs = append(append(cappedArgs, args...), itemTotalCap+1)
	}
	if len(all) == 0 {
		return
	}
	if plan.boundedNativeCountSQL == "" {
		plan.boundedNativeCountSQL = "SELECT COUNT(*) FROM (" + strings.Join(capped, " UNION ALL ") + " LIMIT ?) matches"
		plan.boundedNativeCountArgs = append(cappedArgs, itemTotalCap+1)
	}
	if plan.sources[0].CountSQL == "" {
		plan.sources[0].CountSQL = "SELECT COUNT(*) FROM (" + strings.Join(all, " UNION ALL ") + ") matches"
		plan.sources[0].CountArgs = allArgs
	}
}

// titleUnionWalk is one range of an index that holds titles of one type in the
// order of a list.
type titleUnionWalk struct {
	from, where, value, order string
	args                      []any
	reversed                  bool   // equal values come in descending key order
	seek                      string // titleUnionSource.seek
}

// titleUnionWalks splits a list where its order leaves the index: titles without
// the value come last in either direction. nil when no index has the order.
func (c *Catalog) titleUnionWalks(q core.BrowseQuery, typ core.MediaType) []titleUnionWalk {
	titles := func(index string) string { return "catalog_titles t" + c.indexedBy(index) }
	direction := " ASC"
	if q.Desc {
		direction = " DESC"
	}
	typed := core.BrowseQuery{Sort: q.Sort, Desc: q.Desc, Filter: core.Filter{Type: typ}}
	if q.SortLastViewed {
		const watched = "w.user_id=? AND w.last_viewed_at>0"
		viewer := []any{q.SortViewerID}
		typed.Sort, typed.Desc = core.SortTitle, false
		return []titleUnionWalk{
			{from: "state_watch w CROSS JOIN catalog_titles t ON t.key=w.rating_key", where: watched, value: "w.last_viewed_at",
				order: "w.last_viewed_at" + direction + ", t.sort_title ASC, t.key ASC", args: viewer},
			{from: titles(plexClientCoverIndex(typed)), where: "NOT EXISTS (SELECT 1 FROM state_watch w WHERE w.rating_key=t.key AND " + watched + " LIMIT 1 OFFSET 0)",
				value: "CAST(NULL AS BIGINT)", order: "t.sort_title ASC, t.key ASC", args: viewer},
		}
	}
	column := browseSortColumn("t", typ, q.Sort)
	switch q.Sort {
	case core.SortReleased:
		// Its keys run against the dates, as the order of this list does.
		index, _ := plexReleasePageOrder(typed)
		key := " DESC"
		if q.Desc {
			key = " ASC"
		}
		return []titleUnionWalk{
			{from: titles(index), where: "(t.released_ts=0)=0", value: column, order: column + direction + ", t.key" + key},
			{from: titles(index), where: "(t.released_ts=0)=1", value: "CAST(NULL AS BIGINT)", order: "t.key" + key},
		}
	case core.SortContentRating:
		from := titles(ratingOrderIndex("catalog_titles_rating_order", q.Desc))
		return []titleUnionWalk{
			{from: from, where: "(t.content_rating_rank = 0)=0", value: column, order: column + direction + ", t.key ASC", reversed: q.Desc},
			{from: from, where: "(t.content_rating_rank = 0)=1 AND t.content_rating_rank=0", value: "0", order: "t.key ASC"},
		}
	case core.SortTitle:
		// Every title has a name, so the list has one part, and goes on behind any title.
		return []titleUnionWalk{{from: titles(plexClientCoverIndex(typed)), where: "TRUE", value: column, order: column + direction + ", t.key ASC", reversed: q.Desc, seek: column}}
	case core.SortUpdated:
		return []titleUnionWalk{{from: titles(plexClientCoverIndex(typed)), where: "TRUE", value: column, order: column + direction + ", t.key ASC", reversed: q.Desc}}
	case core.SortYear, core.SortDuration, core.SortPopularity:
		index, extra, reversed := plexClientCoverIndex(typed), "", q.Desc
		if q.Sort == core.SortPopularity {
			// A partial index in descending order, and named as SQLite wants it.
			index, extra, reversed = "catalog_titles_popular", " AND t.type IN ('movie','show')", !q.Desc
		}
		return []titleUnionWalk{
			{from: titles(index), where: column + ">0" + extra, value: column, order: column + direction + ", t.key ASC", reversed: reversed},
			{from: titles(index), where: column + "<0" + extra, value: column, order: column + direction + ", t.key ASC", reversed: reversed},
			{from: titles(index), where: column + "=0" + extra, value: "NULLIF(" + column + ",0)", order: "t.key ASC"},
		}
	}
	return nil
}
