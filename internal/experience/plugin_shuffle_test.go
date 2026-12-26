package experience

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func TestPluginShuffleKeepsItsOrderAcrossPages(t *testing.T) {
	s := &Service{pluginShuffles: &pluginShuffleSeeds{}}
	lib := core.Library{ID: 3, Source: core.LibraryPlugin}
	ctx := core.WithBrowseScope(t.Context(), "app")
	sort := func(lib core.Library, viewer int64, offset int) core.SortOrder {
		return s.shuffledPluginQuery(ctx, &core.User{ID: viewer}, lib, frontend.ItemQuery{Sort: core.SortRandom, Offset: offset}).Sort
	}
	first := sort(lib, 1, 0)
	if _, ok := core.ShuffleSortSeed(string(first)); !ok {
		t.Fatalf("sort %q is not a shuffle", first)
	}
	sort(lib, 2, 0)
	if next := sort(lib, 1, 100); next != first {
		t.Fatalf("the next page changed the order: %q, then %q", first, next)
	}
	if again := sort(lib, 1, 0); again == first {
		t.Fatalf("a new listing repeated %q", first)
	}
	if got := sort(core.Library{ID: 4, Source: core.LibraryCollection}, 1, 0); got != "" {
		t.Fatalf("a collection was shuffled: %q", got)
	}
	if got := s.shuffledPluginQuery(t.Context(), nil, lib, frontend.ItemQuery{Sort: core.SortRandom}).Sort; got != "" {
		t.Fatalf("a listing without a scope was shuffled: %q", got)
	}
}
