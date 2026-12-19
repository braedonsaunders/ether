package catalog

import (
	"context"
	"fmt"
	"math/rand/v2"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// useIndexedSort lowers terms only when the existing path can honor each
// term, including its treatment of undated items and its tie order.
func useIndexedSort(q core.BrowseQuery) core.BrowseQuery {
	if len(q.SortTerms) != 1 {
		return q
	}
	first := q.SortTerms[0]
	if first.Scope != "" || first.Sort == core.SortRandom || first.Sort == core.SortIndex ||
		(q.Filter.Type == core.TypeSeason && (first.Sort == core.SortAdded || first.Sort == core.SortReleased)) {
		return q
	}
	if first.Sort.IsLastViewed() {
		q.SortLastViewed, q.Desc = true, first.Desc
		if q.SortViewerID == 0 {
			q.SortViewerID = q.Filter.CatalogViewerID
		}
		if q.Filter.Type == core.TypeEpisode || q.Filter.Type == core.TypeSeason {
			q.Sort = ""
		} else {
			q.Sort = core.SortTitle
		}
	} else {
		q.Sort, q.Desc = first.Sort, first.Desc
		q.SortLastViewed = false
	}
	q.SecondarySorts = nil
	q.SortTerms = nil
	return q
}

type browseShuffle struct {
	seed int64
	at   time.Time
}

// A client which pages the same unseeded request keeps its first page's
// seed. The table is bounded and keyed by viewer, device and query.
func (c *Catalog) browseShuffleSeed(ctx context.Context, q core.BrowseQuery) int64 {
	seed := rand.Int64()
	scope := core.BrowseScope(ctx)
	if scope == "" {
		return seed
	}
	key := fmt.Sprintf("%d:%s", q.Filter.CatalogViewerID, scope)
	now := time.Now()
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	if previous, ok := c.browseShuffles[key]; ok && q.Offset > 0 && now.Sub(previous.at) < 30*time.Minute {
		seed = previous.seed
	}
	if len(c.browseShuffles) >= 1024 {
		var oldestKey string
		oldest := now
		for k, state := range c.browseShuffles {
			if !state.at.After(oldest) {
				oldestKey, oldest = k, state.at
			}
		}
		delete(c.browseShuffles, oldestKey)
	}
	if c.browseShuffles == nil {
		c.browseShuffles = make(map[string]browseShuffle)
	}
	c.browseShuffles[key] = browseShuffle{seed: seed, at: now}
	return seed
}

type browseSortSQL struct {
	from        string
	values      []string
	order       []string
	expressions []string
	history     string
}

func (c *Catalog) compileBrowseSort(ctx context.Context, q core.BrowseQuery, alias, from string) browseSortSQL {
	result := browseSortSQL{from: from}
	viewer := q.SortViewerID
	if viewer == 0 {
		viewer = q.Filter.CatalogViewerID
	}
	var seed int64
	var seeded, hasSeason bool
	now := c.now().Unix()
	for i, term := range q.SortTerms {
		target := alias
		typ := q.Filter.Type
		if alias == "e" {
			typ = core.TypeEpisode
		} else if alias == "s" {
			typ = core.TypeSeason
		}
		switch {
		case term.Scope == core.TypeShow && alias != "t":
			target, typ = "t", core.TypeShow
		case term.Scope == core.TypeSeason && alias == "e":
			target, typ = "sn", core.TypeSeason
			if !hasSeason {
				parent := "sn.show_key=e.show_key AND sn.season=e.season AND sn.type='season'"
				if c.canProjectAlternateOrders() {
					parent = "sn.key=" + c.selectedChildFieldSQL("e", true, "parent", "(3000000000000000+e.show_tmdb*10000+e.season)")
				}
				result.from += " LEFT JOIN catalog_titles sn ON " + parent
				hasSeason = true
			}
		}
		value := sortColumn(target, term.Sort)
		desc := term.Desc
		switch term.Sort {
		case core.SortPlaylistMediaCount:
			value = target + ".leaf_count"
		case core.SortPlaylistViewCount, core.SortPlayCount:
			value = fmt.Sprintf("COALESCE((SELECT w.view_count FROM state_watch w WHERE w.user_id=%d AND w.rating_key=%s.key), 0)", viewer, target)
		case core.SortLastViewed, core.SortPlayed:
			value = fmt.Sprintf("(SELECT w.last_viewed_at FROM state_watch w WHERE w.user_id=%d AND w.rating_key=%s.key AND w.last_viewed_at>0)", viewer, target)
		case core.SortIndex:
			if typ == core.TypeSeason {
				value = target + ".season"
				if c.canProjectAlternateOrders() {
					value = c.selectedChildFieldSQL(target, false, "season", value)
				}
			} else if typ == core.TypeEpisode {
				value = target + ".episode"
				if c.canProjectAlternateOrders() {
					value = c.selectedChildFieldSQL(target, true, "episode", value)
				}
			} else {
				value = target + ".key"
			}
		case core.SortRandom:
			randomSeed := term.Seed
			if !term.Seeded {
				if !seeded {
					seed, seeded = c.browseShuffleSeed(ctx, q), true
				}
				randomSeed = seed
			}
			rank := shuffleRank(target)
			pivot, reverse := shuffleStart(randomSeed, term.Desc)
			desc = reverse
			if desc {
				value = fmt.Sprintf("((%s)-%d+%d)%%%d", rank, pivot+1, shuffleRange, shuffleRange)
			} else {
				value = fmt.Sprintf("((%s)-%d+%d)%%%d", rank, pivot, shuffleRange, shuffleRange)
			}
		case core.SortReleased:
			if typ == core.TypeSeason {
				value = "COALESCE(" + c.seasonDates(target, now).premiere + ",0)"
			}
			if c.canProjectAlternateOrders() {
				if typ == core.TypeSeason {
					value = c.selectedChildFieldSQL(target, false, "date", value)
				} else if typ == core.TypeEpisode {
					value = "COALESCE(" + c.selectedEpisodeAirSQL(target) + ",0)"
				}
			}
		case core.SortAdded:
			if libID, ok := parseLocalLibrarySource(localLibrarySource(q.Filter)); ok && q.Filter.LocalFileAdded && alias == "t" {
				value = localRootAddedSQL(target, libID)
				break
			}
			switch typ {
			case core.TypeSeason:
				value = "COALESCE(" + c.seasonDates(target, now).added + ",0)"
			case core.TypeShow:
				value = target + ".show_added_ts"
			case "":
				if alias == "t" && q.Filter.CollectionMembers != 0 {
					value = "CASE WHEN " + target + ".type='show' THEN " + target + ".show_added_ts ELSE " + target + ".released_ts END"
					break
				}
				fallthrough
			default:
				value = fmt.Sprintf("CASE WHEN %[1]s.release_known=1 AND %[1]s.released_ts<=%[2]d THEN %[1]s.released_ts ELSE 0 END", target, now)
			}
			if c.canProjectAlternateOrders() && (typ == core.TypeEpisode || typ == core.TypeSeason) {
				stamp := c.selectedEpisodeAirSQL(target)
				if typ == core.TypeSeason {
					stamp = c.selectedChildFieldSQL(target, false, "date", value)
				}
				value = fmt.Sprintf("CASE WHEN %[1]s<=%[2]d THEN %[1]s ELSE 0 END", stamp, now)
			}
		}
		if term.MissingLast && term.Sort != core.SortLastViewed {
			value = core.ReleaseDateSQL(value)
		}
		name := fmt.Sprintf("sort_%d", i)
		result.values = append(result.values, value+" AS "+name)
		if term.Sort.IsLastViewed() && result.history == "" {
			result.history = name
		}
		direction := " ASC NULLS LAST"
		if desc {
			direction = " DESC NULLS LAST"
		}
		// Both engines must agree about missing parents and dates.
		result.order = append(result.order, name+direction)
		result.expressions = append(result.expressions, value+direction)
	}
	tie := " ASC"
	first := q.SortTerms[0]
	if first.Sort == core.SortReleased && !first.Desc {
		tie = " DESC"
	}
	if len(q.SortTerms) == 1 {
		switch first.Sort {
		case core.SortRandom:
			if strings.Contains(result.order[0], " DESC ") {
				tie = " DESC"
			}
		case core.SortLastViewed:
			if alias == "t" {
				result.values = append(result.values, "t.sort_title AS history_title")
				result.order = append(result.order, "history_title ASC")
				result.expressions = append(result.expressions, "t.sort_title ASC")
			}
		}
	}
	result.order = append(result.order, "page_key"+tie)
	result.expressions = append(result.expressions, alias+".key"+tie)
	return result
}

// orderedJoin keeps the driver as SQLite's outer loop. PostgreSQL requires
// INNER JOIN for a join with an ON clause.
func (c *Catalog) orderedJoin() string {
	if store.DialectOf(c.db) == store.Postgres {
		return " INNER JOIN "
	}
	return " CROSS JOIN "
}

// sortPageFrom lets SQLite drive from the sorted child and look up its
// parent by key. Source and visibility predicates still apply to each row.
func (c *Catalog) sortPageFrom(alias, index string) string {
	from := "catalog_titles " + alias + c.indexedBy(index)
	if alias != "t" {
		from += c.orderedJoin() + "catalog_titles t ON t.key=" + alias + ".show_key"
	}
	return from
}

type indexedSortPage struct {
	index string
	order string
}

func indexedBrowseSort(q core.BrowseQuery, alias string) indexedSortPage {
	first := q.SortTerms[0]
	dir, suffix := " ASC", "_asc"
	if first.Desc {
		dir, suffix = " DESC", "_desc"
	}
	if alias == "e" && first.Scope == core.TypeShow && first.Sort == core.SortTitle {
		order := "e.episode_show_sort_title" + dir
		if len(q.SortTerms) == 1 {
			return indexedSortPage{"catalog_episode_show_title" + suffix, order + ", e.key ASC"}
		}
		if len(q.SortTerms) == 2 {
			second := q.SortTerms[1]
			if second.Scope == "" && second.Sort == core.SortTitle && second.Desc == first.Desc {
				return indexedSortPage{"catalog_episode_show_title_tie" + suffix, order + ", e.sort_title" + dir + ", e.key ASC"}
			}
		}
	}
	if first.Scope != "" {
		return indexedSortPage{}
	}
	childNumber := "episode"
	if alias == "s" {
		childNumber = "season"
	}
	if len(q.SortTerms) == 1 {
		switch {
		case alias != "t" && first.Sort == core.SortIndex:
			return indexedSortPage{"catalog_" + childNumber + "_number" + suffix, alias + "." + childNumber + dir + ", " + alias + ".key"}
		case alias == "s" && first.Sort == core.SortAdded:
			return indexedSortPage{"catalog_season_added" + suffix, "s.season_added_ts" + dir + ", s.key ASC"}
		case alias == "s" && first.Sort == core.SortReleased && first.MissingLast:
			keyDir := " DESC"
			if first.Desc {
				keyDir = " ASC"
			}
			return indexedSortPage{"catalog_season_premiere" + suffix, "(s.season_premiere_ts=0), s.season_premiere_ts" + dir + ", s.key" + keyDir}
		}
	}
	if len(q.SortTerms) == 2 && alias != "t" && first.Sort == core.SortTitle && !first.Desc {
		second := q.SortTerms[1]
		if second.Sort == core.SortIndex && second.Scope == "" && !second.Desc {
			return indexedSortPage{"catalog_" + childNumber + "_title_index", alias + ".sort_title, " + alias + "." + childNumber + ", " + alias + ".key"}
		}
	}
	return indexedSortPage{}
}

func (c *Catalog) readIndexedSortPage(ctx context.Context, alias, where string, args []any, sort indexedSortPage, offset, limit int) ([]core.Title, error) {
	query := "SELECT " + prefixedCols(alias) + " FROM " + c.sortPageFrom(alias, sort.index) +
		" WHERE " + where + " ORDER BY " + sort.order + " LIMIT ? OFFSET ?"
	return c.queryPagedTitles(ctx, query, append(append([]any{}, args...), limit, offset)...)
}

func (c *Catalog) browseSortTermPage(ctx context.Context, q core.BrowseQuery, alias, from, where string, args []any, offset, limit int) ([]core.Title, error) {
	first := q.SortTerms[0]
	if len(q.SortTerms) == 1 && first.Sort == core.SortRandom && first.Scope == "" {
		return c.browseShufflePage(ctx, q, alias, c.sortPageFrom(alias, shuffleIndex), where, args, offset, limit)
	}
	if sort := indexedBrowseSort(q, alias); sort.index != "" && !c.effectiveChildSort(q, alias) {
		return c.readIndexedSortPage(ctx, alias, where, args, sort, offset, limit)
	}
	if alias == "t" && yearHistoryOrder(q) {
		return c.browseYearHistoryPage(ctx, q, where, args, offset, limit)
	}
	// Arbitrary combinations (including terms from different parent rows or
	// viewer state) have no common index and a tie group may span the whole
	// library. Keep the requested order even when it requires a full sort.
	return c.readBrowseSortTerms(ctx, q, alias, from, where, args, offset, limit)
}

func (c *Catalog) effectiveChildSort(q core.BrowseQuery, alias string) bool {
	if alias == "t" || !c.canProjectAlternateOrders() {
		return false
	}
	for _, term := range q.SortTerms {
		if term.Scope == core.TypeShow {
			continue
		}
		switch term.Sort {
		case core.SortIndex, core.SortEpisodeSequence, core.SortAdded, core.SortReleased:
			return true
		}
		if term.Scope == core.TypeSeason {
			return true
		}
	}
	return false
}

func (c *Catalog) effectiveChildBrowseQuery(q core.BrowseQuery, alias string) core.BrowseQuery {
	if !c.canProjectAlternateOrders() {
		return q
	}
	terms := q.SortTerms
	if len(terms) == 0 {
		if q.SortLastViewed {
			terms = []core.BrowseSortTerm{{Sort: core.SortLastViewed, Desc: q.Desc}}
		} else if q.Sort != "" {
			terms = []core.BrowseSortTerm{{Sort: q.Sort, Desc: q.Desc, MissingLast: q.Sort == core.SortReleased}}
		}
		for _, t := range q.SecondarySorts {
			terms = append(terms, core.BrowseSortTerm{Sort: t.Sort, Desc: t.Desc})
		}
	}
	check := q
	check.SortTerms = terms
	if !c.effectiveChildSort(check, alias) {
		return q
	}
	q.SortTerms = nil
	for _, term := range terms {
		if term.Sort == core.SortEpisodeSequence {
			term.Sort = core.SortIndex
			if alias == "e" {
				season := term
				season.Scope = core.TypeSeason
				q.SortTerms = append(q.SortTerms, season)
			}
		}
		q.SortTerms = append(q.SortTerms, term)
	}
	return q
}

func (c *Catalog) selectedChildFieldSQL(alias string, episode bool, field, fallback string) string {
	selected := c.alternateOrderSQL(alias + ".show_key")
	match := "n.season_key"
	// Each joined table states its own condition. SQLite has no form that
	// takes two tables before the first ON.
	const onChosen = " ON n.show_key=chosen.show_key AND n.provider=chosen.provider AND n.order_kind=chosen.order_kind"
	from := "catalog_order_seasons n" + onChosen
	value := "n.season"
	if episode {
		match = "n.episode_key"
		from = `catalog_order_episodes n` + onChosen + `
 JOIN catalog_order_seasons os ON os.show_key=n.show_key AND os.provider=n.provider AND os.order_kind=n.order_kind AND os.season=n.season`
		value = "n.episode"
	}
	if episode && field == "season" {
		value = "n.season"
	} else if episode && field == "seasonTitle" {
		value = "os.title"
	} else if field == "parent" {
		value = "os.season_key"
	} else if field == "date" {
		value = "COALESCE(" + c.scheduleDateSQL("n.air_date") + ",0)"
	}
	return "COALESCE((SELECT " + value + " FROM (" + selected + ") chosen JOIN " + from + " WHERE " +
		match + "=" + alias + ".key LIMIT 1)," + fallback + ")"
}

func (c *Catalog) readBrowseSortTerms(ctx context.Context, q core.BrowseQuery, alias, from, where string, args []any, offset, limit int) ([]core.Title, error) {
	sort := c.compileBrowseSort(ctx, q, alias, from)
	order := strings.Join(sort.order, ", ")
	page := "SELECT " + alias + ".key AS page_key, " + strings.Join(sort.values, ", ") + " FROM " + sort.from +
		" WHERE " + where + " ORDER BY " + order + " LIMIT ? OFFSET ?"
	cols := prefixedCols("result")
	if sort.history != "" {
		cols += ", COALESCE(p." + sort.history + ",0)"
	}
	query := "SELECT " + cols + " FROM (" + page + ") p JOIN catalog_titles result ON result.key=p.page_key ORDER BY " + order
	args = append(append([]any{}, args...), limit, offset)
	if sort.history != "" {
		return c.queryHistoryTitles(ctx, true, query, args...)
	}
	return c.queryPagedTitles(ctx, query, args...)
}
