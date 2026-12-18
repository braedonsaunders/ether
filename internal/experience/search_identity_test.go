package experience

import (
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestCanonicalSearchKeepsDistinctTMDBMatches(t *testing.T) {
	first := core.Title{Key: core.MovieKey(1), IDs: core.IDs{TMDB: 1, IMDB: "tt101"}, SearchScore: 1}
	duplicate := core.Title{Key: core.PluginKey(1), IDs: core.IDs{TMDB: 1, IMDB: "tt102"}, SearchScore: 0.9}
	other := core.Title{Key: core.MovieKey(2), IDs: core.IDs{TMDB: 2, IMDB: "tt102"}, SearchScore: 0.8}
	keys := map[core.RatingKey]core.RatingKey{duplicate.Key: first.Key}

	got, prefix := mergeCanonicalSearchTitles(nil, []core.Title{first, duplicate, other}, keys)
	if prefix != 0 || !slices.Equal(searchResultKeys(got), []core.RatingKey{first.Key, other.Key}) {
		t.Fatalf("keys = %v, leading count = %d", searchResultKeys(got), prefix)
	}
}
