package catalog

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
	"github.com/braedonsaunders/ether/internal/store"
)

// BrowseTitleUnion pages movie and series rows that match any of the library
// filters. Each filter carries its own source, rules and viewer policy. Using
// those as predicates on catalog_titles (key is its primary key) means both
// COUNT and LIMIT see each title exactly once, even when libraries overlap.
func (c *Catalog) BrowseTitleUnion(ctx context.Context, q core.BrowseQuery, filters []core.Filter, pluginRanks ...core.TitleBrowseRank) (core.Page, error) {
	return c.browseTitleUnion(ctx, q, filters, pluginRanks, false)
}

// BrowseCachedTitleUnion caches bounded-total pages and shares compact rank
// windows and counts for exact-total requests over the same admitted titles.
func (c *Catalog) BrowseCachedTitleUnion(ctx context.Context, q core.BrowseQuery, filters []core.Filter, pluginRanks ...core.TitleBrowseRank) (core.Page, error) {
	return c.browseTitleUnion(ctx, q, filters, pluginRanks, !q.DirectTitleUnion)
}

func (c *Catalog) browseTitleUnion(ctx context.Context, q core.BrowseQuery, filters []core.Filter, pluginRanks []core.TitleBrowseRank, cache bool) (core.Page, error) {
	page := core.Page{Items: []core.Title{}, TotalExact: true}
	if len(filters) > 0 {
		c.ensureBrowseCredits(ctx, filters[0]) // Credits are common to every library filter.
	} else if len(pluginRanks) == 0 {
		responseexpiry.ReportScope(ctx)
		return page, nil
	}
	cfg, now := c.config(), c.now()
	predicates := make([]string, 0, len(filters))
	var args []any
	var countScopes []titleUnionCountScope
	types := make(map[core.MediaType]bool)
	filterKeys := make([]string, 0, len(filters))
	// rankWalk: every library reads only browsable, non-adult movies and
	// series, so a popularity page can walk the rank's index (see
	// cataloguePopularityRanks).
	rankWalk := len(filters) > 0
	for _, f := range filters {
		if err := c.ensureCatalogueSources(ctx, f); err != nil {
			return core.Page{}, err
		}
		f = c.viewerPaging(ctx, f)
		c.trackBrowseGate(ctx, f, now.Unix())
		evidence, err := c.browseEvidenceRevision(ctx, f, now.Unix())
		if err != nil {
			return core.Page{}, err
		}
		if cache {
			key := c.titleUnionFilterKey(f, now.Unix()) + evidence
			if !ownedLibrarySource(f) && f.GatePolicy != "" && (f.MovieGateCutoff != 0 || f.ShowGateCutoff != 0) {
				key += "|admissions:" + strconv.FormatUint(c.consoleGateGen.Load(), 10)
			}
			filterKeys = append(filterKeys, key)
		}
		where, values, err := c.browseWhereTier(f, false, browseAllTiers, cfg, now.Unix())
		if err != nil {
			return core.Page{}, err
		}
		if n := len(f.Genres); n > 0 {
			where = strings.Replace(where, genreExistsSQL(n), "t.key IN (SELECT g.key FROM catalog_genres g WHERE g.genre IN ("+placeholders(n)+"))", 1)
		}
		if f.Type != "" && f.Type != core.TypeMovie && f.Type != core.TypeShow ||
			!strings.HasPrefix(where, rankWalkPrefix+" AND ") && where != rankWalkPrefix {
			rankWalk = false
		}
		predicates = append(predicates, "("+where+")")
		args = append(args, values...)
		if f.Type != "" && !types[f.Type] {
			countScopes = append(countScopes, titleUnionCountScope{f, where, values})
			types[f.Type] = true
		}
	}

	const from = " FROM catalog_titles t"
	where := " WHERE (" + strings.Join(predicates, " OR ") + ")"
	var countIndex string
	if len(filters) > 0 {
		where, args, countIndex = sharedTitleUnionBounds(where, args, filters)
	}
	boundedTotals := core.BoundedItemTotals(ctx) || q.NoTotal
	if boundedTotals || cache || q.DirectTitleUnion || len(pluginRanks) > 0 || q.Sort == core.SortAdded {
		var catalogueRank core.TitleBrowseRank
		if len(predicates) > 0 {
			catalogueRank = c.catalogueTitleRank(q, from+where, args)
			if countIndex != "" && boundedTotals {
				catalogueRank.MembershipSQL = "SELECT t.key AS rating_key" + from + c.indexedBy(countIndex) + where
			} else if countIndex != "" {
				catalogueRank.CountSQL = "SELECT COUNT(*)" + from + c.indexedBy(countIndex) + where
			}
		}
		plan := newTitleUnionPlan(catalogueRank, pluginRanks)
		if len(countScopes) == len(filters) {
			plan.nativeCounts = countScopes
		}
		if q.Sort == core.SortAdded && catalogueRank.SQL != "" {
			plan.nativeRanks = c.catalogueAddedRanks(q, where, args, filters, now)
		}
		if q.Sort == core.SortPopularity && catalogueRank.SQL != "" && rankWalk && c.rankReady.Load() && !q.SortLastViewed && len(q.SecondarySorts) == 0 {
			plan.nativeRanks = c.cataloguePopularityRanks(q, where, args, filters)
		}
		if q.NoTotal {
			// These pages carry no exact total. Keep them out of the shared
			// exact-count windows and do not cache a boundary we did not read.
			responseexpiry.RequireFallback(ctx)
			responseexpiry.ReportScope(ctx)
			return c.readTitleUnionPage(ctx, q, plan)
		}
		if cache {
			plan.clock = c.titleUnionClock(ctx, filters, cfg, now, q.Sort, catalogueRank)
			if stamp, ok := c.titleUnionRevision(ctx, plan); ok {
				return c.cachedTitleUnionPage(ctx, q, plan, filterKeys, pluginRanks, stamp)
			}
		}
		if boundedTotals || q.DirectTitleUnion || len(pluginRanks) > 0 || q.Sort == core.SortAdded {
			return c.readTitleUnionPage(ctx, q, plan)
		}
	}
	if err := c.db.QueryRowContext(ctx, "SELECT COUNT(*)"+from+where, args...).Scan(&page.Total); err != nil {
		return core.Page{}, err
	}
	if q.Limit <= 0 || q.Offset >= page.Total {
		return page, nil
	}

	var items []core.Title
	var err error
	switch {
	case q.SortLastViewed:
		// The watch row is unique per viewer and key, so this join preserves
		// the same cardinality as the count above.
		dir := " ASC"
		if q.Desc {
			dir = " DESC"
		}
		join := " LEFT JOIN state_watch w ON w.rating_key=t.key AND w.user_id=? AND w.last_viewed_at>0"
		ties := ", t.sort_title ASC, t.key ASC"
		values := append([]any{q.SortViewerID}, args...)
		keys := "SELECT t.key AS page_key, w.last_viewed_at AS viewed_at" + from + join + where +
			" ORDER BY w.last_viewed_at" + dir + " NULLS LAST" + ties + " LIMIT ? OFFSET ?"
		items, err = c.queryHistoryTitles(ctx, true, "SELECT "+prefixedCols("t")+", COALESCE(p.viewed_at,0)"+from+
			" JOIN ("+keys+") p ON t.key=p.page_key ORDER BY p.viewed_at"+dir+" NULLS LAST"+ties, append(values, q.Limit, q.Offset)...)
	default:
		switch q.Sort {
		case core.SortIndex:
			// Root catalogue titles have no parent or item index.
			q.Sort = core.SortTitle
		case core.SortEpisodeSequence:
			q.Sort, q.Desc = core.SortKey, false
		}
		order := browseOrder(q) + browseKeyOrder("t", q)
		switch q.Sort {
		case core.SortYear, core.SortRating, core.SortPopularity, core.SortDuration:
			col := browseSortColumn("t", q.Filter.Type, q.Sort)
			order = "CASE WHEN " + col + "=0 THEN 1 ELSE 0 END, " + order
		}
		keys := "SELECT t.key AS page_key" + from + where + " ORDER BY " + order + " LIMIT ? OFFSET ?"
		items, err = c.queryPagedTitles(ctx, "SELECT "+prefixedCols("t")+from+" JOIN ("+keys+
			") p ON t.key=p.page_key ORDER BY "+order, append(args, q.Limit, q.Offset)...)
	}
	if err != nil {
		return core.Page{}, err
	}
	if items != nil {
		page.Items = items
	}

	return page, nil
}

// Putting a request-wide restriction outside the library OR lets the
// engine walk the eligible rating or year range even with several sources.
func sharedTitleUnionBounds(where string, args []any, filters []core.Filter) (string, []any, string) {
	first := filters[0]
	var countIndex string
	add := func(clause string) {
		where += " AND t.type IN ('movie','show') AND t.adult=0 AND " + clause
	}
	// A root filmography carries the same person filter in each library.
	// Put it outside the OR too, so the credit index can drive title lookups
	// even when the sources have distinct visibility and availability rules.
	if first.Person > 0 && len(first.Credits) == 0 && !slices.ContainsFunc(filters, func(f core.Filter) bool {
		return f.Person != first.Person || len(f.Credits) != 0
	}) {
		where += " AND t.key IN (SELECT key FROM catalog_credits WHERE person_tmdb=?)"
		args = append(args, first.Person)
	}
	if len(first.Years) > 0 && !slices.ContainsFunc(filters, func(f core.Filter) bool {
		return !slices.Equal(first.Years, f.Years)
	}) {
		add("t.year IN (" + placeholders(len(first.Years)) + ")")
		for _, year := range first.Years {
			args = append(args, year)
		}
		countIndex = "catalog_titles_union_year"
	}
	cap := contentrating.EnforceLevelOf(first.MaxContentRating)
	if cap != contentrating.Unrated && !slices.ContainsFunc(filters, func(f core.Filter) bool {
		return f.MaxContentRating != first.MaxContentRating
	}) {
		add("t.content_rating_rank>0 AND t.content_rating_rank<=?")
		args = append(args, int(cap))
		if countIndex == "" {
			countIndex = "catalog_titles_union_rating"
		}
	}
	return where, args, countIndex
}

// catalogueTitleRank projects the same sort values as the standalone page.
// Only the selected keys are hydrated after the combined OFFSET/LIMIT.
func (c *Catalog) catalogueTitleRank(q core.BrowseQuery, scope string, args []any) core.TitleBrowseRank {
	value := browseSortColumn("t", "", q.Sort)
	membershipArgs := args
	switch q.Sort {
	case core.SortAdded:
		value = "NULLIF(" + value + ",0)"
	case core.SortPlayed, core.SortLastViewed:
		value = "(SELECT w.last_viewed_at FROM state_watch w WHERE w.user_id=? AND w.rating_key=t.key AND w.last_viewed_at>0)"
		args = append([]any{q.SortViewerID}, args...)
	case core.SortReleased, core.SortYear, core.SortRating, core.SortPopularity, core.SortDuration:
		value = "NULLIF(" + value + ",0)"
	case core.SortIndex:
		value = core.TitleIndexOrderSQL(store.DialectOf(c.db) == store.Postgres, "''", "0", "1", "0", "t.sort_title")
	case core.SortEpisodeSequence:
		value = "t.key"
	}
	return core.TitleBrowseRank{
		SQL:            "SELECT t.key AS rating_key, " + value + " AS sort_value, t.sort_title" + scope,
		Args:           args,
		MembershipSQL:  "SELECT t.key AS rating_key" + scope,
		MembershipArgs: membershipArgs,
	}
}

// rankWalkPrefix opens a library predicate that admits only browsable,
// non-adult titles: its first two conjuncts.
const rankWalkPrefix = "t.browsable=1 AND t.adult=0"

// cataloguePopularityRanks reads a popularity page from the rank, Ether's
// popularity order (rank.go), as the single-library browse does. Popularity
// left catalog_titles' indexes, so ordering the titles by
// NULLIF(popularity,0) sorted every admitted title before LIMIT (about a
// second for the first Emby movie page of a large library). Each type is
// read as three index ranges of catalog_rank's (type, browsable, adult,
// rk, key) index: rk<0, rk>0 and rk=0. Their sort values are
// NULLIF(-rk,0), so the union's merge orders them exactly as it orders
// NULLIF(popularity,0) (positive, negative, then unknown by key), and each
// range stops after the page's prefix. Every library predicate still
// applies to each row; counts keep using the catalogue source.
func (c *Catalog) cataloguePopularityRanks(q core.BrowseQuery, where string, args []any, filters []core.Filter) []titleUnionSource {
	walk, value := "r.rk ASC", "r.rk DESC" // rk is the negated popularity
	if !q.Desc {
		walk = value
	}
	var ranks []titleUnionSource
	for _, typ := range []core.MediaType{core.TypeMovie, core.TypeShow} {
		if !slices.ContainsFunc(filters, func(f core.Filter) bool { return f.Type == "" || f.Type == typ }) {
			continue
		}
		scope := "SELECT r.key AS rating_key, NULLIF(-r.rk,0) AS sort_value, t.sort_title FROM catalog_rank r" + c.orderedJoin() +
			"catalog_titles t ON t.key=r.key" + where + " AND t.type='" + string(typ) + "' AND r.type='" + string(typ) + "' AND r.browsable=1 AND r.adult=0 AND "
		for _, part := range []struct{ cond, order string }{
			{"r.rk<0", walk + ", r.key ASC"},
			{"r.rk>0", walk + ", r.key ASC"},
			{"r.rk=0", "r.key ASC"},
		} {
			ranks = append(ranks, titleUnionSource{TitleBrowseRank: core.TitleBrowseRank{SQL: scope + part.cond, Args: slices.Clone(args)}, order: part.order})
		}
	}
	return ranks
}

func (c *Catalog) catalogueAddedRanks(q core.BrowseQuery, where string, args []any, filters []core.Filter, now time.Time) []titleUnionSource {
	// Repair the rank of episodes that aired after the projection cursor,
	// without recomputing the latest episode for every show in the listing.
	pending := "SELECT DISTINCT e.show_key FROM catalog_show_added_cursor a CROSS JOIN catalog_titles e" +
		c.indexedBy("catalog_titles_episode_recent") +
		" WHERE a.id=1 AND e.type='episode' AND e.release_known=1 AND e.show_key<>0 AND e.released_ts>=a.ts AND e.released_ts<=?"
	var ranks []titleUnionSource
	for _, typ := range []core.MediaType{core.TypeMovie, core.TypeShow} {
		if !slices.ContainsFunc(filters, func(f core.Filter) bool { return f.Type == "" || f.Type == typ }) {
			continue
		}
		col, known, index := "t.released_ts", "t.release_known=1", "catalog_titles_union_movie_added"
		if typ == core.TypeShow {
			col, known, index = "t.show_added_ts", "t.show_added_ts<>0", "catalog_titles_union_show_added"
		}
		if !q.Desc {
			index += "_asc"
		}
		typeWhere := where + " AND t.type='" + string(typ) + "'"
		prefix := "SELECT t.key AS rating_key, "
		projection := " AS sort_value, t.sort_title FROM catalog_titles t"
		plain := prefix + col + projection + c.indexedBy(index) + typeWhere + " AND " + known + " AND " + col + "<=?"
		plainArgs := append(slices.Clone(args), now.Unix())
		exceptionValue := "CAST(NULL AS BIGINT)"
		var exceptionArgs []any
		extra := " AND t.key IN (SELECT x.key FROM catalog_titles x WHERE x.type='movie' AND x.release_known=0" +
			" UNION ALL SELECT x.key FROM catalog_titles x WHERE x.type='movie' AND x.released_ts>?)"
		if typ == core.TypeShow {
			plain += " AND t.key NOT IN (" + pending + ")"
			plainArgs = append(plainArgs, now.Unix())
			exceptionValue = c.airAddedProjection()
			exceptionArgs = airAddedArgs(now)
			extra = " AND t.key IN (SELECT x.key FROM catalog_titles x WHERE x.type='show' AND x.show_added_ts=0" +
				" UNION ALL SELECT x.key FROM catalog_titles x WHERE x.type='show' AND x.show_added_ts>?" +
				" UNION ALL " + pending + ")"
		}
		exceptionArgs = append(append(exceptionArgs, args...), now.Unix())
		if typ == core.TypeShow {
			exceptionArgs = append(exceptionArgs, now.Unix())
		}
		ranks = append(ranks,
			titleUnionSource{TitleBrowseRank: core.TitleBrowseRank{SQL: plain, Args: plainArgs}},
			titleUnionSource{TitleBrowseRank: core.TitleBrowseRank{SQL: prefix + exceptionValue + projection + typeWhere + extra, Args: exceptionArgs}},
		)
	}
	return ranks
}
