package catalog

import (
	"cmp"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func searchOrderProjection(order core.SearchPageOrder) (number, title string) {
	number, title = "0.0", "''"
	switch order.Sort {
	case core.SortTitle:
		title = "t.sort_title"
	case core.SortYear, core.SortRating, core.SortPopularity:
		number = sortColumn("t", order.Sort)
	case core.SortDuration:
		number = "CASE WHEN t.runtime_sec>0 THEN t.runtime_sec ELSE 0 END"
	}
	return number, title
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
	case core.SortYear, core.SortRating, core.SortPopularity, core.SortDuration:
		return "CASE WHEN sort_num=0 THEN 1 ELSE 0 END,sort_num" + dir + ",key"
	default:
		return "score DESC,popularity DESC,key"
	}
}

func (r *rootSearchRank) liveSortValues(order core.SearchPageOrder) {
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
