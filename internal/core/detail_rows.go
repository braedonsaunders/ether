package core

import (
	"slices"
	"sort"
)

func IsDetailCollectionRow(id string) bool { return id == "movie.collection" }

func IsTMDBMatchRow(id string) bool {
	switch id {
	case "movie.similar", "tv.similar", "movie.recommendations", "tv.recommendations":
		return true
	}
	return false
}

// SortDetailCollection puts the films of a series in their order: the oldest first.
func SortDetailCollection(items []Title) {
	sort.SliceStable(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if a.Released.Equal(b.Released) {
			return a.Key < b.Key
		}
		return a.Released.Before(b.Released)
	})
}

// DetailCollectionAlone reports whether a film's series row has no film but the
// opened one.
func DetailCollectionAlone(items []Title, current RatingKey) bool {
	return !slices.ContainsFunc(items, func(item Title) bool { return item.Key != current })
}

// LimitDetailCollection keeps the opened film in a count-limited shelf
// while retaining its position relative to the other displayed films.
func LimitDetailCollection(items []Title, current RatingKey, limit int) []Title {
	if limit <= 0 || len(items) <= limit {
		return items
	}
	for _, item := range items[limit:] {
		if item.Key == current {
			out := append([]Title(nil), items[:limit-1]...)
			return append(out, item)
		}
	}
	return items[:limit]
}
