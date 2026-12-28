package pluginitems

import (
	"context"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	shuffleOrderIndex     = "plugin_items_shuffle_order"
	shuffleOrderComponent = "plugin_library_shuffle"
)

// A migration that only creates a plain index is built after the server
// listens, on both databases (internal/store/online_upgrade.go).
func init() {
	store.RegisterAfter(shuffleOrderComponent, "pluginitems")
	store.Register(shuffleOrderComponent, 1, "CREATE INDEX IF NOT EXISTS "+shuffleOrderIndex+
		" ON plugin_items (library_id,("+core.ShuffleRankSQL("seq")+"),seq);")
}

// ShuffleReady reports whether the shuffled order has its index. Without it
// every page would sort the whole library.
func (s *Service) ShuffleReady(ctx context.Context) bool {
	ready, err := store.Applied(ctx, s.db, shuffleOrderComponent, 1)
	return err == nil && ready
}

// browseShuffle is one seeded order of a library: up or down from pivot, then
// round from the other end back to it.
type browseShuffle struct {
	pivot int64
	desc  bool
}

// parseShuffleSort reads a shuffled sort. A picked collection keeps its rows
// in another table, without this order.
func parseShuffleSort(q BrowseQuery) (browseShuffle, bool) {
	seed, ok := core.ShuffleSortSeed(strings.TrimSpace(q.Sort))
	if !ok || q.CollectionID > 0 {
		return browseShuffle{}, false
	}
	pivot, desc := core.ShuffleStart(seed, false)
	return browseShuffle{pivot, desc}, true
}

func (b browseShuffle) cursorSort() string {
	return "shuffle:" + strconv.FormatInt(b.pivot, 10)
}

type shuffleRange struct {
	where string
	args  []any
}

// ranges are the index ranges left after the title a cursor names, in order.
func (b browseShuffle) ranges(plan browseQueryPlan, after browseCursor) []shuffleRange {
	rank := "(" + core.ShuffleRankSQL("i.seq") + ")"
	first, second, beyond := ">=", "<", ">"
	if b.desc {
		first, second, beyond = "<=", ">", "<"
	}
	span := func(cond string, args ...any) shuffleRange {
		return shuffleRange{plan.baseWhere + cond, append(append([]any(nil), plan.baseArgs...), args...)}
	}
	wrapped := span(" AND "+rank+second+"?", b.pivot)
	if after.ItemRef == "" {
		return []shuffleRange{span(" AND "+rank+first+"?", b.pivot), wrapped}
	}
	at := core.ShuffleRank(after.IntVal)
	seek := " AND " + rank + first + "? AND (" + rank + beyond + "? OR i.seq" + beyond + "?)"
	if at != b.pivot && (at < b.pivot) != b.desc {
		return []shuffleRange{span(seek+" AND "+rank+second+"?", at, at, after.IntVal, b.pivot)}
	}
	return []shuffleRange{span(seek, at, at, after.IntVal), wrapped}
}

// browseShuffled reads limit items of the order after a cursor and offset
// more. passed is how many of the order the offset stepped over: all that
// were left when it is less than offset.
func (s *Service) browseShuffled(ctx context.Context, plan browseQueryPlan, b browseShuffle, after browseCursor, offset, limit int) (items []core.KindItem, passed int, err error) {
	dir := " ASC"
	if b.desc {
		dir = " DESC"
	}
	order := core.ShuffleRankSQL("i.seq") + dir + ", i.seq" + dir
	isPG := store.DialectOf(s.db) == store.Postgres
	for _, span := range b.ranges(plan, after) {
		var skip []int
		if offset > passed {
			skip = []int{offset - passed}
		}
		query, args := plan.pageSQLAndArgs(isPG, prefixedItemCols("i."), span.where, span.args, order, limit-len(items), skip...)
		page, err := s.queryItems(ctx, query, args, false)
		if err != nil {
			return nil, 0, err
		}
		items = append(items, page...)
		if len(items) == limit {
			return items, offset, nil
		}
		if len(page) > 0 {
			passed = offset
		} else if offset > passed {
			var n int
			if err := s.catalogueReader(ctx).QueryRowContext(ctx, "SELECT COUNT(*) FROM plugin_items i WHERE "+span.where, span.args...).Scan(&n); err != nil {
				return nil, 0, err
			}
			passed = min(passed+n, offset)
		}
	}
	return items, passed, nil
}

// skipShuffled is SkipBrowse for a shuffled order.
func (s *Service) skipShuffled(ctx context.Context, plan browseQueryPlan, b browseShuffle, after browseCursor, n int) (next string, skipped int, ok bool, err error) {
	items, passed, err := s.browseShuffled(ctx, plan, b, after, n-1, 2)
	if err != nil {
		return "", 0, false, err
	}
	switch len(items) {
	case 0:
		return "", passed, true, nil
	case 1:
		return "", n, true, nil
	}
	return encodeBrowseCursor(b.cursor(items[0])), n, true, nil
}

func (b browseShuffle) cursor(last core.KindItem) browseCursor {
	return browseCursor{Sort: b.cursorSort(), Desc: b.desc, ItemRef: memberCursorRef(last), IntVal: last.Key.PluginSeq()}
}

// shufflePlan walks the shuffled order where a key-ordered plan would walk
// the keys.
func shufflePlan(plan browseQueryPlan) browseQueryPlan {
	if plan.keyIndex != "" {
		plan.keyIndex = shuffleOrderIndex
	}
	return plan
}
