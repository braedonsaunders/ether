package catalog

import (
	"cmp"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func (c *Catalog) searchOrderProjection(order core.SearchPageOrder, now time.Time) (number, title string, args []any) {
	number, title = "0.0", "''"
	switch order.Sort {
	case core.SortTitle:
		title = "t.sort_title"
	case core.SortYear, core.SortRating, core.SortPopularity, core.SortReleased:
		number = sortColumn("t", order.Sort)
	case core.SortAdded:
		number = "COALESCE(" + c.airAddedProjection() + ",0)"
		args = airAddedArgs(now)
	case core.SortDuration:
		number = "CASE WHEN t.runtime_sec>0 THEN t.runtime_sec ELSE 0 END"
	}
	return number, title, args
}

func searchPageOrderSQL(order core.SearchPageOrder, dialect store.Dialect) string {
	dir := " ASC"
	if order.Desc {
		dir = " DESC"
	}
	switch order.Sort {
	case core.SortKey:
		return "key" + dir
	case core.SortTitle:
		collation := " COLLATE BINARY"
		if dialect == store.Postgres {
			collation = ` COLLATE "C"`
		}
		return "sort_title" + collation + dir + ",key"
	case core.SortYear, core.SortRating, core.SortPopularity, core.SortDuration, core.SortAdded:
		return "CASE WHEN sort_num=0 THEN 1 ELSE 0 END,sort_num" + dir + ",key"
	case core.SortReleased:
		keys := "key DESC"
		if order.Desc {
			keys = "key ASC"
		}
		return core.ReleaseDateOrderSQL("sort_num", order.Desc) + "," + keys
	default:
		return "score DESC,popularity DESC,key"
	}
}

func (r *rootSearchRank) liveSortValues(order core.SearchPageOrder, now time.Time) {
	t := r.live
	switch order.Sort {
	case core.SortTitle:
		r.sortTitle = core.EffectiveSortTitle(t.Title, t.SortTitle)
	case core.SortYear:
		r.sortNumber = float64(t.Year)
	case core.SortRating:
		r.sortNumber = t.Rating
	case core.SortPopularity:
		r.sortNumber = t.Popularity
	case core.SortDuration:
		r.sortNumber = max(0, t.Runtime.Seconds())
	case core.SortAdded:
		date := t.DateAdded(now)
		if !date.IsZero() {
			r.sortNumber = float64(date.Unix())
		}
	case core.SortReleased:
		r.sortNumber = float64(t.StoredReleaseTimestamp)
		if !t.Released.IsZero() {
			r.sortNumber = float64(t.Released.Unix())
		}
	}
}

func compareSearchOrder(order core.SearchPageOrder, a, b rootSearchRank) int {
	if order.Sort == "" {
		return compareRootSearchRank(a, b)
	}
	if tier := cmp.Compare(b.nameRank, a.nameRank); tier != 0 {
		return tier
	}
	var value int
	switch order.Sort {
	case core.SortKey:
		value = cmp.Compare(a.key, b.key)
	case core.SortTitle:
		value = strings.Compare(a.sortTitle, b.sortTitle)
	case core.SortReleased:
		if value := core.CompareReleaseDates(int64(a.sortNumber), int64(b.sortNumber), order.Desc); value != 0 {
			return value
		}
		return core.CompareReleaseKeys(a.key, b.key, order.Desc)
	default:
		if (a.sortNumber == 0) != (b.sortNumber == 0) {
			if a.sortNumber == 0 {
				return 1
			}
			return -1
		}
		value = cmp.Compare(a.sortNumber, b.sortNumber)
	}
	if value == 0 {
		return cmp.Compare(a.key, b.key)
	}
	if order.Desc {
		return -value
	}
	return value
}
