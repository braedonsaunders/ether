package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type titleUnionPlan struct {
	sources                []titleUnionSource
	nativeRanks            []titleUnionSource
	nativeCounts           []titleUnionCountScope
	moviePopularityWhere   string
	boundedNativeCountSQL  string
	boundedNativeCountArgs []any
	hasPlugins             bool
	collections            []int64
	clock                  titleUnionClock
	scopes                 titleUnionScopes
	totalKey, totalState   string // see itemtotal.Kept
	now                    int64
}

type titleUnionCountScope struct {
	filter core.Filter
	where  string
	args   []any
}

type titleUnionSource struct {
	core.TitleBrowseRank
	partsOnly bool
	order     string
	typ       core.MediaType // set when it holds the catalogue's titles of one type
	reversed  bool           // its index gives equal values in descending key order
	seek      string         // the column to read on by in its index, "" for one that can't
}

// walksIndexes reports parts that name the columns of their index in their own
// order. A condition on the part's result can't be laid over that: such a list
// reads on by its offset, but for the parts that take the condition in (seek).
func (p titleUnionPlan) walksIndexes() bool {
	return slices.ContainsFunc(p.nativeRanks, func(rank titleUnionSource) bool { return rank.order != "" && rank.seek == "" })
}

// onlyType is the type of all titles of the list, or empty when it can hold both.
func (p titleUnionPlan) onlyType() core.MediaType {
	var only core.MediaType
	for i, scope := range p.scopes.scopes {
		if typ := scope.filter.Type; typ == "" || i > 0 && typ != only {
			return ""
		} else {
			only = typ
		}
	}
	return only
}

func newTitleUnionPlan(catalogue core.TitleBrowseRank, plugins []core.TitleBrowseRank) titleUnionPlan {
	p := titleUnionPlan{sources: make([]titleUnionSource, 0, len(plugins)+1), hasPlugins: len(plugins) > 0}
	if catalogue.SQL != "" {
		p.sources = append(p.sources, titleUnionSource{TitleBrowseRank: catalogue})
	}
	plugins = append([]core.TitleBrowseRank(nil), plugins...)
	sort.SliceStable(plugins, func(i, j int) bool {
		return plugins[i].CollectionID == 0 && plugins[j].CollectionID != 0
	})
	whole := make(map[core.LibraryID]map[string]bool)
	collections := make(map[int64]bool)
	for _, rank := range plugins {
		source := titleUnionSource{TitleBrowseRank: rank}
		if rank.CollectionID == 0 && rank.WholeItemScope != "" {
			if whole[rank.PluginLibrary] == nil {
				whole[rank.PluginLibrary] = make(map[string]bool)
			}
			whole[rank.PluginLibrary][rank.WholeItemScope] = true
		} else if rank.PartsSQL != "" && whole[rank.PluginLibrary][rank.WholeItemScope] {
			source.partsOnly = true
		}
		p.sources = append(p.sources, source)
		if rank.CollectionID != 0 && !collections[rank.CollectionID] {
			collections[rank.CollectionID] = true
			p.collections = append(p.collections, rank.CollectionID)
		}
	}
	return p
}

// overlapExclusions assigns each admitted key to one source. Every probe
// uses the source's sequence or collection key index. Picked parts can
// have different display names in different collections. Keep the smallest
// sort value, as in the previous grouped union, with source order as a tie.
func (p titleUnionPlan) overlapExclusions(index int, q *core.BrowseQuery) (string, []any) {
	source := p.sources[index]
	var exclusions []string
	var args []any
	for i, other := range p.sources {
		if i == index || source.PluginLibrary == 0 || source.PluginLibrary != other.PluginLibrary ||
			(source.partsOnly && other.CollectionID == 0) || (other.partsOnly && source.CollectionID == 0) {
			continue
		}
		if q != nil && (q.Sort == core.SortTitle || q.Sort == core.SortIndex || q.SortLastViewed) &&
			source.CollectionID > 0 && other.CollectionID > 0 && other.LookupRankSQL != "" {
			column := "sort_value"
			if q.SortLastViewed {
				column = "sort_title"
			}
			left, right := "other."+column, "candidate."+column
			better := left + "<" + right + " OR (" + right + " IS NULL AND " + left + " IS NOT NULL)"
			if i < index {
				better += " OR " + left + " IS NOT DISTINCT FROM " + right
			}
			exclusions = append(exclusions, "NOT EXISTS (SELECT 1 FROM ("+other.LookupRankSQL+") other WHERE "+better+" LIMIT 1 OFFSET 0)")
			args = append(args, other.Args...)
		} else if i < index {
			lookup := other.LookupSQL
			if lookup == "" {
				lookup = "SELECT 1 FROM (" + other.MembershipSQL + ") other WHERE other.rating_key=candidate.rating_key"
			}
			exclusions = append(exclusions, "NOT EXISTS ("+lookup+")")
			args = append(args, other.MembershipArgs...)
		}
	}
	return strings.Join(exclusions, " AND "), args
}

func (c *Catalog) countTitleUnion(ctx context.Context, plan titleUnionPlan) (int, error) {
	total, _, err := c.titleUnionTotal(ctx, plan, false)
	return total, err
}

func (c *Catalog) titleUnionTotal(ctx context.Context, plan titleUnionPlan, bounded bool) (int, bool, error) {
	plan, err := c.labelledTitleUnion(ctx, plan, nil)
	if err != nil {
		return 0, false, err
	}
	parts := make([]string, 0, len(plan.sources))
	var args []any
	useNativeTallies := len(plan.nativeCounts) > 0
	var nativeTotal int
	for _, scope := range plan.nativeCounts {
		n, ok, err := c.tallyTotal(ctx, scope.filter, scope.where, scope.args)
		if err != nil {
			return 0, false, err
		}
		if !ok {
			useNativeTallies = false
			break
		}
		nativeTotal += n
	}
	if !useNativeTallies {
		nativeTotal = 0
	}
	for i, rank := range plan.sources {
		if i == 0 && useNativeTallies {
			continue
		}
		if i == 0 && bounded && plan.boundedNativeCountSQL != "" {
			parts = append(parts, "("+plan.boundedNativeCountSQL+")")
			args = append(args, plan.boundedNativeCountArgs...)
			continue
		}
		exclude, binds := plan.overlapExclusions(i, nil)
		if !bounded && !rank.partsOnly && exclude == "" && rank.CountSQL != "" {
			parts = append(parts, "("+rank.CountSQL+")")
			values := rank.CountArgs
			if values == nil {
				values = rank.MembershipArgs
			}
			args = append(args, values...)
			continue
		}
		sql, values := rank.MembershipSQL, rank.MembershipArgs
		if rank.partsOnly {
			sql = rank.PartsCountSQL
		} else if sql == "" {
			sql, values = rank.SQL, rank.Args
		}
		from := " FROM (" + sql + ") candidate"
		if exclude != "" {
			from += " WHERE " + exclude
		}
		count := "SELECT COUNT(*)" + from
		args = append(args, values...)
		args = append(args, binds...)
		if bounded {
			count = "SELECT COUNT(*) FROM (SELECT 1" + from + " LIMIT ?) matches"
			args = append(args, itemTotalCap+1)
		}
		parts = append(parts, "("+count+")")
	}
	if len(parts) == 0 {
		return nativeTotal, true, nil
	}
	total, err := readSQLiteMovieLabels("SELECT "+strings.Join(parts, " + ")+" AS title_union_total", func(query string) (int, error) {
		var total int
		err := c.db.QueryRowContext(ctx, query, args...).Scan(&total)
		return total, err
	})
	return nativeTotal + total, !bounded || total <= itemTotalCap, err
}

type titleUnionRow struct {
	key    core.RatingKey
	viewed int64
	value  any
	title  string
}

func (c *Catalog) rankTitleUnion(ctx context.Context, plan titleUnionPlan, q core.BrowseQuery, total int, after *titleUnionRow) ([]titleUnionRow, error) {
	plan, err := c.labelledTitleUnion(ctx, plan, &q)
	if err != nil {
		return nil, err
	}
	direction, ties := " ASC", ", rating_key ASC"
	if q.Desc && q.Sort != core.SortEpisodeSequence {
		direction = " DESC"
	}
	if q.Sort == core.SortReleased && !q.Desc {
		ties = ", rating_key DESC"
	}
	viewed := "0"
	if q.SortLastViewed {
		viewed = "sort_value"
		ties = ", sort_title ASC" + ties
	}
	order := " ORDER BY sort_value" + direction + " NULLS LAST" + ties
	prefix := q.Offset + min(q.Limit, total-q.Offset)
	offset := q.Offset
	var seeks []titleUnionSeek
	if after != nil {
		prefix, offset = q.Limit, 0
		seeks = titleUnionAfter(q, *after)
	} else {
		seeks = []titleUnionSeek{{}}
	}
	if len(plan.nativeRanks) > 0 && (after == nil || q.Sort != core.SortRating) {
		plan.sources = append(append([]titleUnionSource(nil), plan.nativeRanks...), plan.sources[1:]...)
	}
	// SQLite keeps one index per sort of a whole plugin library, in ascending
	// order. See tiedRankPage.
	reversed := q.Desc && (q.Sort == core.SortAdded || q.Sort == core.SortPopularity) && !q.SortLastViewed &&
		store.DialectOf(c.db) == store.SQLite
	parts := make([]string, 0, len(plan.sources))
	var args []any
	for i, rank := range plan.sources {
		if i == 0 && plan.moviePopularityWhere != "" && after == nil &&
			prefix <= core.ItemTotalMatchLimit {
			candidate, values := c.moviePopularityRankPage(plan.moviePopularityWhere, rank.Args, prefix)
			parts = append(parts, "SELECT * FROM ("+candidate+order+" LIMIT ?) source_page")
			args = append(args, values...)
			args = append(args, prefix)
			continue
		}
		candidate := rank.SQL
		if rank.partsOnly {
			candidate = rank.PartsSQL
		}
		exclude, binds := plan.overlapExclusions(i, &q)
		if exclude != "" {
			candidate = "SELECT * FROM (" + candidate + ") candidate WHERE " + exclude
		}
		for _, seek := range seeks {
			source := candidate
			values := append(slices.Clone(rank.Args), binds...)
			if seek.where != "" && rank.seek != "" && exclude == "" {
				source += " AND " + strings.NewReplacer("sort_value", rank.seek, "rating_key", "t.key").Replace(seek.where)
				values = append(values, seek.args...)
			} else if seek.where != "" {
				source = "SELECT * FROM (" + source + ") seek_source WHERE " + seek.where
				values = append(values, seek.args...)
			}
			if (rank.reversed || reversed && rank.PluginLibrary != 0 && rank.CollectionID == 0) && prefix > 0 {
				source, values = tiedRankPage(source, q.Desc, values, prefix)
				parts, args = append(parts, source), append(args, values...)
				continue
			}
			args = append(args, values...)
			if len(plan.sources) > 1 || len(seeks) > 1 || rank.order != "" {
				// The per-source indexes bound the inputs to the final merge.
				sourceOrder := order
				if rank.order != "" {
					sourceOrder = rank.order
				}
				source = "SELECT * FROM (" + source + sourceOrder + " LIMIT ?) source_page"
				args = append(args, prefix)
			}
			parts = append(parts, source)
		}
	}
	ranks := strings.Join(parts, " UNION ALL ")
	from := " FROM (" + ranks + ") ranked"
	args = append(args, q.Limit, offset)
	rows, err := readSQLiteMovieLabels("SELECT rating_key, "+viewed+", sort_value, sort_title"+from+order+" LIMIT ? OFFSET ?", func(query string) (*sql.Rows, error) {
		return c.db.QueryContext(ctx, query, args...)
	})
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]titleUnionRow, 0, min(q.Limit, total-q.Offset))
	for rows.Next() {
		var row titleUnionRow
		var lastViewed sql.NullInt64
		if err := rows.Scan(&row.key, &lastViewed, &row.value, &row.title); err != nil {
			return nil, err
		}
		row.viewed = lastViewed.Int64
		if value, ok := row.value.([]byte); ok {
			row.value = string(value)
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// tiedRankPage reads the first titles of a source from an index that runs the
// other way. Read backwards it gives equal values in descending key order, so one
// LIMIT in key order sorts every title that shares the last value of the page: the
// whole library when one import gave all its items the same date, or when no item
// has a value.
//
// Walk the index once and keep what it gives. All titles before the last value are
// among them; those that share it are read again in key order. The source stands in
// the statement twice and no oftener: a library's rule can cost more than the read.
func tiedRankPage(source string, desc bool, args []any, limit int) (string, []any) {
	direction, before, none := " DESC", ">", "-9e999"
	if !desc {
		direction, before, none = " ASC", "<", "9e999"
	}
	const last = "(SELECT value FROM last_value)"
	// A page that ends among titles without a value, or is not full, has no
	// last value: everything with a value lies before it. SQLite sorts numbers
	// between the infinities, text above both, and NULL never compares.
	query := "SELECT * FROM (WITH walked AS MATERIALIZED (SELECT * FROM (" + source + ") walked_source ORDER BY sort_value" + direction + " NULLS LAST LIMIT ?)," +
		" last_value(value) AS MATERIALIZED (SELECT sort_value FROM walked ORDER BY sort_value" + direction + " NULLS LAST LIMIT 1 OFFSET ?)" +
		" SELECT * FROM walked WHERE sort_value" + before + "COALESCE(" + last + "," + none + ")" +
		" UNION ALL SELECT * FROM (SELECT * FROM (" + source + ") tied_source WHERE sort_value IS " + last + " ORDER BY rating_key ASC LIMIT ?) tied) source_page"
	return query, slices.Concat(args, []any{limit, limit - 1}, args, []any{limit})
}

type titleUnionSeek struct {
	where string
	args  []any
}

func titleUnionCanSeek(sort core.SortOrder) bool {
	switch sort {
	case core.SortTitle, core.SortAdded, core.SortKey, core.SortIndex, core.SortLastViewed, core.SortPlayed:
		return true
	}
	return false
}

func titleUnionAfter(q core.BrowseQuery, after titleUnionRow) []titleUnionSeek {
	tie := "rating_key>?"
	if q.Sort == core.SortReleased && !q.Desc {
		tie = "rating_key<?"
	}
	args := []any{after.key}
	if q.SortLastViewed {
		tie = "(sort_title>? OR (sort_title=? AND " + tie + "))"
		args = append([]any{after.title, after.title}, args...)
	}
	if after.value == nil {
		return []titleUnionSeek{{"sort_value IS NULL AND " + tie, args}}
	}
	direction := ">"
	if q.Desc && q.Sort != core.SortEpisodeSequence {
		direction = "<"
	}
	seek := []titleUnionSeek{{
		"sort_value" + direction + "=? AND (sort_value<>? OR " + tie + ")",
		append([]any{after.value, after.value}, args...),
	}}
	// Nulls sort last in both directions. Read them as their own index
	// range so the preceding non-null cursor can seek directly.
	if q.Sort != core.SortTitle && q.Sort != core.SortKey && q.Sort != core.SortIndex {
		seek = append(seek, titleUnionSeek{where: "sort_value IS NULL"})
	}
	return seek
}

func (c *Catalog) readTitleUnionPage(ctx context.Context, q core.BrowseQuery, plan titleUnionPlan) (core.Page, error) {
	if q.NoTotal || core.BoundedItemTotals(ctx) {
		total, known, exact := 0, false, false
		if !q.NoTotal {
			var err error
			total, err = cappedCount(ctx, func(ctx context.Context) (n int, err error) {
				n, exact, err = c.titleUnionTotal(ctx, plan, true)
				exact = exact && err == nil
				return n, err
			})
			if err != nil {
				return core.Page{}, err
			}
			if !exact {
				all, current, ok := c.itemTotals.Exact(ctx, plan.totalKey, plan.totalState, q.Offset == 0, func(ctx context.Context) (int, error) {
					return c.countTitleUnion(core.WithoutBoundedItemTotals(ctx), plan)
				})
				if ok {
					total, known, exact = all, true, current
				}
			}
		}
		if q.Limit <= 0 || exact && q.Offset >= total {
			return core.Page{Items: []core.Title{}, Total: total, TotalExact: exact}, nil
		}
		read := q
		rankTotal := total
		if !exact {
			rankTotal = math.MaxInt
			if !q.NoTotal && q.Offset < math.MaxInt-q.Limit {
				read.Limit++
			}
		}
		rows, err := c.rankTitleUnion(ctx, plan, read, rankTotal, nil)
		if err != nil {
			return core.Page{}, err
		}
		if !exact {
			total = c.itemPageTotal(ctx, plan.onlyType(), total, known, q.Offset, q.Limit, len(rows))
			exact = !q.NoTotal && len(rows) > 0 && len(rows) <= q.Limit
			rows = rows[:min(q.Limit, len(rows))]
		}
		page, err := c.hydrateTitleUnionPage(ctx, q, total, rows)
		page.TotalExact = exact
		return page, err
	}
	for range 2 {
		total := math.MaxInt
		if !q.NoTotal {
			var err error
			total, err = c.countTitleUnion(ctx, plan)
			if err != nil {
				return core.Page{}, err
			}
		}
		if q.Limit <= 0 || q.Offset >= total || len(plan.sources) == 0 {
			if q.NoTotal {
				total = 0
			}
			return core.Page{Items: []core.Title{}, Total: total, TotalExact: !q.NoTotal}, nil
		}
		rows, err := c.rankTitleUnion(ctx, plan, q, total, nil)
		if err != nil {
			return core.Page{}, err
		}
		expected := min(q.Limit, total-q.Offset)
		if q.NoTotal {
			total = q.Offset + len(rows)
			expected = len(rows)
		}
		page, err := c.hydrateTitleUnionPage(ctx, q, total, rows)
		page.TotalExact = !q.NoTotal
		if err != nil || len(page.Items) == expected {
			return page, err
		}
		// A concurrent change or an incomplete source prefix can invalidate
		// the earlier count. Recount and rank the requested offset directly.
		q.DirectTitleUnion = true
	}
	return core.Page{}, fmt.Errorf("catalog: incomplete title union page at offset %d", q.Offset)
}

func (c *Catalog) hydrateTitleUnionPage(ctx context.Context, q core.BrowseQuery, total int, rows []titleUnionRow) (core.Page, error) {
	var nativeKeys []core.RatingKey
	for _, row := range rows {
		if !row.key.IsPluginKey() && !row.key.IsLocalPersonalKey() {
			nativeKeys = append(nativeKeys, row.key)
		}
	}
	titles, err := c.titlesInKeyOrder(ctx, nativeKeys)
	if err != nil {
		return core.Page{}, err
	}
	if q.Sort == core.SortAdded {
		if err := c.applyAirAddedTimes(ctx, titles, c.now()); err != nil {
			return core.Page{}, err
		}
	}

	native := make(map[core.RatingKey]core.Title, len(titles))
	for _, title := range titles {
		native[title.Key] = title
	}
	page := core.Page{Items: make([]core.Title, 0, len(rows)), Total: total, TotalExact: true}
	for _, row := range rows {
		title, ok := native[row.key]
		if !ok {
			if !row.key.IsPluginKey() && !row.key.IsLocalPersonalKey() {
				// A catalogue write can remove a ranked key before hydration.
				page.Total--
				continue
			}
			title = core.Title{Key: row.key}
		}
		title.LastViewedSortAt = row.viewed
		page.Items = append(page.Items, title)
	}
	return page, nil
}
