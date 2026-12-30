package catalog

import (
	"context"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// episodesBySeries are the rules of storedEpisodeRules as a condition about an episode
// alone, for a question that reads the episodes of the whole library. Asked episode by
// episode, a series is asked again for each of its episodes, and the keywords of an
// episode without a rating are looked for word by word. Most episodes have nothing of
// their own but what catalog_show_episode_ratings groups them by, so each such group is
// asked once, and the few others as before. ok is false for other questions.
func (c *Catalog) episodesBySeries(ctx context.Context, f core.Filter) (rules childRules, ok bool, err error) {
	if f.EpisodeShowKey != 0 || f.IncludeKeys != nil || f.SearchVisibility || ownedLibrarySource(f) ||
		f.Group != nil && !unwatchedOnly(*f.Group) {
		return childRules{}, false, nil
	}
	if rules, err = c.storedEpisodeRules(ctx, f); err != nil {
		return childRules{}, false, err
	}
	if !asksOnlyOf("e", rules.series) || !asksOnlyOf("t", rules.own...) {
		return childRules{}, false, nil
	}
	rules.series = forManyTitles(rules.series)
	rules.own = append([]string{"e.key>? AND e.key<?"}, rules.own...)
	rules.ownArgs = append([]any{episodeKeyStart, c.storedEpisodeKeyEnd()}, rules.ownArgs...)
	if rules.seen == "" {
		rules.show, rules.showArgs = "e.show_key IN (SELECT t.key FROM catalog_titles t WHERE "+rules.series+")", rules.seriesArgs
		return rules, true, nil
	}
	group, groupArgs := c.childVisibilityCondsOn(f.ChildVisibility, childCols{rating: "h.content_rating", rank: "h.rating_rank", collection: "h.collection_name"})
	grouped := "(e.show_key,e.content_rating,e.content_rating_rank,e.collection_name) IN (SELECT h.show_key,h.content_rating,h.rating_rank,h.collection_name FROM catalog_show_episode_ratings h" +
		c.episodeCountShowJoin("h") + " WHERE " + forManyTitles(allOf(group)) + " AND " + rules.series + ")"
	// The groups leave out episodes without a date; a playback can hold one of those.
	single, singleArgs := "(e.released_ts=0)", []any(nil)
	if own, args := c.episodesWithOwnFacts(f.ChildVisibility); own != "" {
		single, singleArgs = "(e.released_ts=0 OR e.key IN ("+own+"))", args
	}
	// Not a CASE: as a value, a list of several columns that lacks an episode is read to
	// its end for each such episode, in search of a NULL.
	rules.show = "(" + single + " AND " + c.storedEpisodeShowProbe(rules.series+" AND "+forManyTitles(rules.seen)) + " OR NOT " + single + " AND " + grouped + ")"
	rules.showArgs = slices.Concat(singleArgs, rules.seriesArgs, rules.seenArgs, singleArgs, groupArgs, rules.seriesArgs)
	return rules, true, nil
}

// episodesFromSeries are the episodes e of rules (episodesBySeries) for PostgreSQL, found
// from their series, or where a viewer's rules read more than a series, from the groups
// of its episodes. Each is asked once. The episodes with facts of their own, which no
// group tells, are asked themselves.
func (c *Catalog) episodesFromSeries(f core.Filter, rules childRules) (from string, args []any) {
	const stored = "SELECT * FROM catalog_titles WHERE type='episode' AND adult=0 AND "
	own := " WHERE " + strings.Join(rules.own, " AND ")
	if rules.seen == "" {
		return "(SELECT t.key AS key FROM catalog_titles t WHERE " + rules.series + " OFFSET 0) series CROSS JOIN LATERAL (" + stored + "show_key=series.key OFFSET 0) e" + own,
			slices.Concat(rules.seriesArgs, rules.ownArgs)
	}
	group, groupArgs := c.childVisibilityCondsOn(f.ChildVisibility, childCols{rating: "h.content_rating", rank: "h.rating_rank", collection: "h.collection_name"})
	facts, factArgs := c.episodesWithOwnFacts(f.ChildVisibility)
	from = "(SELECT h.show_key,h.content_rating,h.rating_rank,h.collection_name FROM catalog_show_episode_ratings h" + c.episodeCountShowJoin("h") +
		" WHERE " + forManyTitles(allOf(group)) + " AND " + rules.series + " OFFSET 0) g CROSS JOIN LATERAL (" + stored +
		"show_key=g.show_key AND content_rating=g.content_rating AND content_rating_rank=g.rating_rank AND collection_name=g.collection_name AND released_ts<>0 OFFSET 0) e" + own
	args = slices.Concat(groupArgs, rules.seriesArgs, rules.ownArgs)
	single := "SELECT key FROM catalog_titles WHERE type='episode' AND released_ts=0"
	if facts != "" {
		from += " AND NOT EXISTS (SELECT 1 FROM (" + facts + ") fact WHERE fact.key=e.key)"
		args = append(args, factArgs...)
		single += " UNION ALL " + facts
	}
	from = "(SELECT e.* FROM " + from + " UNION ALL SELECT e.* FROM (SELECT DISTINCT key FROM (" + single + ") singles OFFSET 0) single CROSS JOIN LATERAL (" +
		stored + "key=single.key OFFSET 0) e" + own + " AND " + c.storedEpisodeShowProbe(rules.series+" AND "+forManyTitles(rules.seen)) + ") e"
	return from, slices.Concat(args, factArgs, rules.ownArgs, rules.seriesArgs, rules.seenArgs)
}

// A library's default order keeps each show's episodes together. Find
// the shows intersecting [offset, offset+limit) from the same counts as
// the total. Only their episodes need to be read and ordered. A cursor
// already names the next position, so only a cold jump comes here.
func (c *Catalog) episodePageByShowCount(ctx context.Context, f core.Filter, rules childRules, offset, limit int) ([]core.Title, bool, error) {
	counts, args, ok, err := c.storedEpisodeCountSQL(ctx, f, true)
	if !ok || err != nil {
		return nil, false, err
	}
	query := `WITH positions AS (
		SELECT show_key, SUM(n) AS size, SUM(SUM(n)) OVER (ORDER BY show_key) AS stop
		FROM (` + counts + `) counts GROUP BY show_key HAVING SUM(n)>0
	), selected AS MATERIALIZED (
		SELECT show_key, stop-size AS start_at FROM positions WHERE stop>? AND stop-size<?
	), page AS MATERIALIZED (
		SELECT e.key FROM selected`
	args = append(args, offset, offset+limit)
	if store.DialectOf(c.db) == store.Postgres {
		query += ` CROSS JOIN LATERAL (SELECT * FROM catalog_titles WHERE show_key=selected.show_key AND type='episode' AND adult=0 OFFSET 0) e WHERE `
	} else {
		query += ` CROSS JOIN catalog_titles e` + c.indexedBy(titleChildrenIndex) + ` WHERE e.show_key=selected.show_key AND `
	}
	query += strings.Join(rules.own, " AND ")
	args = append(args, rules.ownArgs...)
	if rules.seen != "" {
		query += " AND " + c.storedEpisodeShowProbe(rules.seen)
		args = append(args, rules.seenArgs...)
	}
	query += ` ORDER BY ` + episodeSeriesOrder + ` LIMIT ? OFFSET (SELECT CAST(? - COALESCE(MIN(start_at),0) AS BIGINT) FROM selected))
		SELECT ` + prefixedCols("e") + ` FROM page CROSS JOIN catalog_titles e WHERE e.key=page.key ORDER BY ` + episodeSeriesOrder
	items, err := c.queryPagedTitles(ctx, query, append(args, limit, offset)...)
	return items, true, err
}

const episodeSeriesOrder = "e.show_key ASC, e.key ASC"

// episodePageBySeries reads a page of the total episodes, in the order given, that a walk
// one by one finds late: far down in the list, or for a viewer who may see few of them.
// It starts from the library's series at every size. A walk reads every stored episode of
// every library, which on a busy disk took longer than a page may (#2170). ok is false for
// other questions.
func (c *Catalog) episodePageBySeries(ctx context.Context, f core.Filter, order string, offset, limit, total int) (items []core.Title, ok bool, err error) {
	rules, ok, err := c.episodesBySeries(ctx, f)
	if err != nil || !ok {
		return nil, false, err
	}
	// A packed episode key starts with the show ID. Allocated keys
	// need not, so keep explicit key order separate on those catalogues.
	if offset > 0 && (order == episodeSeriesOrder || order == "e.key ASC" && !c.canProjectAlternateOrders()) {
		if items, ok, err := c.episodePageByShowCount(ctx, f, rules, offset, limit); ok || err != nil {
			return items, ok, err
		}
	}
	if store.DialectOf(c.db) == store.Postgres {
		from, args := c.episodesFromSeries(f, rules)
		return c.childPageFrom(ctx, "e", from, args, order, offset, limit, total)
	}
	own := strings.Join(rules.own, " AND ")
	from, args := "catalog_titles e NOT INDEXED WHERE "+own+" AND "+rules.show, slices.Concat(rules.ownArgs, rules.showArgs)
	if children := c.indexedBy(titleChildrenIndex); children != "" {
		from = "(SELECT t.key FROM catalog_titles t WHERE " + rules.series + ") series CROSS JOIN catalog_titles e" + children + "WHERE e.show_key=series.key AND " + own
		args = slices.Concat(rules.seriesArgs, rules.ownArgs)
		// A viewer's rules are asked once for each group of a series' episodes, not
		// episode by episode.
		if rules.seen != "" {
			from, args = from+" AND "+rules.show, append(args, rules.showArgs...)
		}
	}
	return c.childPageFrom(ctx, "e", from, args, order, offset, limit, total)
}

// episodeOrder is how BrowseStoredEpisodes orders q, and the index a page near an end is
// walked in: front from the start, back from the end. "" stands for the order of the
// keys. Backwards an order is walked only when that doesn't sort many equal values.
func (c *Catalog) episodeOrder(ctx context.Context, q core.BrowseQuery) (order, index string, front, back bool) {
	scoped := storedShowScoped(q.Filter)
	switch {
	case len(q.SortTerms) != 0:
		sort := c.indexedBrowseSort(ctx, q, "e")
		return sort.order, sort.index, sort.index != "", sort.index != "" && !q.SortTerms[0].Desc
	case len(q.SecondarySorts) != 0:
	case q.Sort == core.SortKey || q.Sort == core.SortIndex:
		if q.Desc {
			return "e.key DESC", "", true, true
		}
		return "e.key ASC", "", true, true
	case q.Sort == "" || q.Sort == core.SortPopularity && !q.Desc:
		if scoped {
			return episodeSeriesOrder, "", true, false
		}
		return "e.key ASC", "", true, true
	case q.Sort == core.SortReleased:
		index = "catalog_episode_release_asc"
		order = "(e.released_ts=0) ASC, e.released_ts ASC, e.key DESC"
		if q.Desc {
			order = "(e.released_ts=0) ASC, e.released_ts DESC, e.key ASC"
		}
		return order, index, true, false
	}
	order = storedChildOrder("e", q) + browseKeyOrder("e", q)
	if len(q.SecondarySorts) == 0 {
		index = c.episodeOrderIndexName(q)
	}
	front = index != "" && (c.indexedBy(index) != "" || store.DialectOf(c.db) == store.Postgres)
	return order, index, front, front && (q.Sort == core.SortTitle && !q.Desc || q.Sort == core.SortAdded)
}

// lastEpisodes reads a page near the end of the total episodes by walking the order's
// index backwards. ok is false without the index.
func (c *Catalog) lastEpisodes(ctx context.Context, f core.Filter, index, order string, offset, limit, total int) (items []core.Title, ok bool, err error) {
	hint := " NOT INDEXED "
	if index != "" {
		hint = c.indexedBy(index)
	}
	if hint == "" || store.DialectOf(c.db) == store.Postgres {
		return nil, false, nil
	}
	where, args, err := c.storedEpisodesProbeWhere(ctx, f)
	if err != nil {
		return nil, false, err
	}
	args = append([]any{episodeKeyStart, c.storedEpisodeKeyEnd()}, args...)
	return c.childPageFrom(ctx, "e", "catalog_titles e"+hint+"WHERE e.key>? AND e.key<? AND "+where, args, order, offset, limit, total)
}
