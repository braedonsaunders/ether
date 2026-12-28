package catalog

import (
	"context"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/viewerpolicy"
)

// seriesWithEpisodes selects the series that have a stored episode of any kind, and
// maybe some more: those catalog_show_episodes counts (it leaves out episodes without
// a date and adult ones), and the few others. ok is false while an update still builds
// the indexes these are found by.
func (c *Catalog) seriesWithEpisodes() (query string, ok bool) {
	undated, adult := c.indexedBy(titleReleasedIndex), c.indexedBy("catalog_plex_cover_sort_title_asc")
	return "SELECT show_key FROM catalog_show_episodes" +
		" UNION ALL SELECT show_key FROM catalog_titles" + undated + "WHERE type='episode' AND released_ts=0" +
		" UNION ALL SELECT show_key FROM catalog_titles" + adult + "WHERE type='episode' AND adult>0" +
		" UNION ALL SELECT show_key FROM catalog_titles" + adult + "WHERE type='episode' AND adult<0", undated != "" && adult != ""
}

// asksOnlyOf reports whether none of the conditions names a column of alias.
func asksOnlyOf(alias string, conds ...string) bool {
	column := regexp.MustCompile(`\b` + alias + `\.`)
	return !slices.ContainsFunc(conds, column.MatchString)
}

// seasonsBySeries are the rules of storedSeasonRules for a question that reads the
// seasons of the whole library. Asked season by season, each series is asked again for
// each of its seasons, and the episodes of a season are looked for twice, though most
// series have none stored. Here own is about a season alone, and show about its series,
// to be asked once. ok is false for rules that have to be asked season by season.
func (c *Catalog) seasonsBySeries(ctx context.Context, f core.Filter) (rules childRules, ok bool, err error) {
	if f.IncludeKeys != nil || f.SearchVisibility || ownedLibrarySource(f) {
		return childRules{}, false, nil
	}
	mirrored := "series.mirrored" // seasonsFromSeries
	if store.DialectOf(c.db) == store.SQLite {
		series, ok := c.seriesWithEpisodes()
		if !ok {
			return childRules{}, false, nil
		}
		mirrored = "s.show_key IN (" + series + ")"
	}
	if rules, err = c.storedSeasonRules(ctx, f, false); err != nil {
		return childRules{}, false, err
	}
	at := slices.Index(rules.own, rules.listable)
	if at < 0 || !asksOnlyOf("s", rules.show) || !asksOnlyOf("t", rules.own...) {
		return childRules{}, false, nil
	}
	rules.own[at] = "(CASE WHEN " + mirrored + " THEN " + rules.listable + " ELSE " + rules.listableAlone + " END)"
	rules.own = append([]string{"s.key>? AND s.key<?"}, rules.own...)
	rules.ownArgs = append([]any{seasonKeyStart, seasonKeyEnd}, rules.ownArgs...)
	rules.show = forManyTitles(rules.show)
	return rules, true, nil
}

// seasonTotalSQL counts the seasons of storedSeasonRules by series.
func (c *Catalog) seasonTotalSQL(ctx context.Context, f core.Filter) (query string, args []any, ok bool, err error) {
	rules, ok, err := c.seasonsBySeries(ctx, f)
	if err != nil || !ok {
		return "", nil, false, err
	}
	if store.DialectOf(c.db) == store.Postgres {
		return "SELECT COUNT(*) FROM " + seasonsFromSeries(rules.show) + " WHERE " + strings.Join(rules.own, " AND "), slices.Concat(rules.showArgs, rules.ownArgs), true, nil
	}
	query = "WITH seasons AS MATERIALIZED (SELECT s.show_key AS show_key, COUNT(*) AS n FROM catalog_titles s NOT INDEXED WHERE " +
		strings.Join(rules.own, " AND ") + " GROUP BY s.show_key)" +
		" SELECT COALESCE(SUM(seasons.n),0) FROM seasons CROSS JOIN catalog_titles t NOT INDEXED ON t.key=seasons.show_key WHERE " + rules.show
	return query, append(slices.Clone(rules.ownArgs), rules.showArgs...), true, nil
}

// seasonsFromSeries are the seasons s of the series t that show admits. PostgreSQL takes
// this form for a whole library: its planner expects that rules admit next to nothing,
// and then asks a series again for each season. Here each is asked once, also whether it
// has an episode stored, and its seasons are found by its key.
func seasonsFromSeries(show string) string {
	return "(SELECT t.key AS key, EXISTS (SELECT 1 FROM catalog_titles m WHERE m.show_key=t.key AND m.type='episode' LIMIT 1 OFFSET 0) AS mirrored FROM catalog_titles t WHERE " + show + " OFFSET 0) series" +
		" CROSS JOIN LATERAL (SELECT * FROM catalog_titles WHERE show_key=series.key AND show_key<>0 AND type='season' AND adult=0 OFFSET 0) s"
}

// fewChildren is how many seasons or episodes are best found from their series.
const fewChildren = 5000

// foundByWalking reports whether a walk along an index, that asks each season or episode
// for its series, soon gets as far as to position in the total a viewer may see. It passes
// those hidden from them, too: of a large library that is more, the less they may see.
func foundByWalking(position, total int) bool { return position <= total/100 }

// seasonPageBySeries reads a page of the total seasons, in the order given, that a walk
// one by one finds late: far down in the list, or for a viewer who may see few of them,
// whose series are then the place to start.
func (c *Catalog) seasonPageBySeries(ctx context.Context, f core.Filter, order string, offset, limit, total int, few bool) (items []core.Title, ok bool, err error) {
	rules, ok, err := c.seasonsBySeries(ctx, f)
	if err != nil || !ok {
		return nil, false, err
	}
	if store.DialectOf(c.db) == store.Postgres {
		from, args := seasonsFromSeries(rules.show)+" WHERE "+strings.Join(rules.own, " AND "), slices.Concat(rules.showArgs, rules.ownArgs)
		return c.childPageFrom(ctx, "s", from, args, order, offset, limit, total)
	}
	own, series := strings.Join(rules.own, " AND "), "(SELECT t.key FROM catalog_titles t WHERE "+rules.show+")"
	from, args := "catalog_titles s NOT INDEXED WHERE s.show_key IN "+series+" AND "+own, slices.Concat(rules.showArgs, rules.ownArgs)
	if children := c.indexedBy(titleChildrenIndex); few && children != "" {
		from = series + " series CROSS JOIN catalog_titles s" + children + "WHERE s.show_key=series.key AND " + own
	}
	return c.childPageFrom(ctx, "s", from, args, order, offset, limit, total)
}

// lastSeasons reads a page near the end of the total seasons by walking the order's index
// backwards. ok is false without the index.
func (c *Catalog) lastSeasons(ctx context.Context, f core.Filter, index, order string, offset, limit, total int) (items []core.Title, ok bool, err error) {
	hint := " NOT INDEXED "
	if index != "" {
		hint = c.indexedBy(index)
	}
	if hint == "" || store.DialectOf(c.db) == store.Postgres {
		return nil, false, nil
	}
	where, args, err := c.storedSeasonsWhere(ctx, f, true)
	if err != nil {
		return nil, false, err
	}
	return c.childPageFrom(ctx, "s", "catalog_titles s"+hint+"WHERE "+where, args, order, offset, limit, total)
}

// sortsWholeList reports whether the page of q needs all titles sorted: a shuffled list
// is read from a random place on.
func sortsWholeList(q core.BrowseQuery) bool {
	return len(q.SortTerms) != 1 || q.SortTerms[0].Sort != core.SortRandom || q.SortTerms[0].Scope != ""
}

// childPageFrom reads a page of total children: their keys from the relation given, then
// their rows. Nearer to the end it reads from there, and only what the page needs. order
// has plain terms only.
func (c *Catalog) childPageFrom(ctx context.Context, alias, from string, args []any, order string, offset, limit, total int) (items []core.Title, ok bool, err error) {
	read, size, skip := order, limit, offset
	if offset > total/2 && core.ExactListingTotal(ctx) {
		read, size, skip = fromTheEnd(order, offset, limit, total)
	}
	query := "WITH page AS MATERIALIZED (SELECT " + alias + ".key FROM " + from + " ORDER BY " + read + " LIMIT ? OFFSET ?)" +
		" SELECT " + prefixedCols(alias) + " FROM page CROSS JOIN catalog_titles " + alias + " WHERE " + alias + ".key=page.key ORDER BY " + order
	items, err = c.queryPagedTitles(ctx, query, append(slices.Clone(args), size, skip)...)
	return items, true, err
}

// fromTheEnd is the order, size and offset by which a page of total is read from the other
// end. order has plain terms only.
func fromTheEnd(order string, offset, limit, total int) (reversed string, size, skip int) {
	terms := strings.Split(order, ", ")
	for i, term := range terms {
		if ascending, desc := strings.CutSuffix(term, " DESC"); desc {
			terms[i] = ascending + " ASC"
		} else {
			terms[i] = strings.TrimSuffix(term, " ASC") + " DESC"
		}
	}
	size = min(limit, total-offset)
	return strings.Join(terms, ", "), size, total - offset - size
}

// newestSeasonsSQL reads the seasons that where admits by the date they changed, newest
// first and by key within one date. The index has the dates, but backwards the keys, too:
// a page of it alone has to judge and sort all seasons of its last date, and a sync gives
// one date to many. So the date is found on which the page ends, and of the seasons with
// that date only as many are read as the page needs. binds the page's size and offset.
func (c *Catalog) newestSeasonsSQL(where string, whereArgs []any, offset, limit int) (string, []any) {
	from := " FROM catalog_titles s" + c.indexedBy("catalog_titles_season_updated") + "WHERE " + where
	query := "WITH last AS MATERIALIZED (SELECT s.fetched_at AS at" + from + " ORDER BY s.fetched_at DESC LIMIT 1 OFFSET ?)," +
		" page AS MATERIALIZED (SELECT s.key AS key, s.fetched_at AS at" + from + " AND s.fetched_at>COALESCE((SELECT at FROM last),-1)" +
		" UNION ALL SELECT * FROM (SELECT s.key, s.fetched_at" + from + " AND s.fetched_at=(SELECT at FROM last) ORDER BY s.key LIMIT ?)" +
		" ORDER BY 2 DESC,1 LIMIT ? OFFSET ?)" +
		" SELECT " + prefixedCols("s") + " FROM page CROSS JOIN catalog_titles s WHERE s.key=page.key ORDER BY page.at DESC, page.key"
	args := append(slices.Clone(whereArgs), offset+limit-1)
	args = append(args, whereArgs...)
	args = append(append(args, whereArgs...), offset+limit, limit, offset)
	return query, args
}

// keptUnderLabels adds to key, where labels decide about f, the generation of what
// labels are read from: owners change those without a write to the catalogue. epoch is
// 0 where none do. ok is false when a total can't be kept.
func (c *Catalog) keptUnderLabels(ctx context.Context, f core.Filter, key string) (named string, epoch int64, ok bool) {
	if !c.hasLiveCollectionLabels(f) {
		return key, 0, true
	}
	epoch, err := viewerpolicy.Read(ctx, c.metadataReader(ctx))
	if err != nil || epoch <= 0 {
		return key, 0, false
	}
	return key + "|labels:" + strconv.FormatInt(epoch, 10), epoch, true
}

// labelsUnchanged reports whether labels still read as they did under epoch.
func (c *Catalog) labelsUnchanged(ctx context.Context, epoch int64) bool {
	if epoch == 0 {
		return true
	}
	current, err := viewerpolicy.Read(ctx, c.metadataReader(ctx))
	return err == nil && current == epoch
}
