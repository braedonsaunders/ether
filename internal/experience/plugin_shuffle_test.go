package experience

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

type shuffleLibraries struct {
	PluginLibraries
	ready bool
}

func (l *shuffleLibraries) ShuffleReady(context.Context) bool { return l.ready }

func (l *shuffleLibraries) Library(_ context.Context, id core.LibraryID) (core.Library, error) {
	return core.Library{ID: id, Source: core.LibraryPlugin}, nil
}

// While an update still builds the index, Random keeps the window of titles
// it had before.
func TestPluginShuffleWaitsForItsIndex(t *testing.T) {
	libs := &shuffleLibraries{}
	s := &Service{pluginShuffles: &pluginShuffleSeeds{}, d: ServiceDeps{PluginLibraries: libs}}
	ctx := core.WithBrowseScope(t.Context(), "app")
	q := frontend.ItemQuery{Sort: core.SortRandom}
	lib := core.Library{ID: 3, Source: core.LibraryPlugin}
	if s.ShufflesLibrary(ctx, "3") {
		t.Fatal("the library is shuffled whole without its index")
	}
	if got := s.shuffledPluginQuery(ctx, nil, lib, q).Sort; got != "" {
		t.Fatalf("sorted by %q without the index", got)
	}
	libs.ready = true
	if !s.ShufflesLibrary(ctx, "3") {
		t.Fatal("the library is not shuffled whole with its index")
	}
	if got := s.shuffledPluginQuery(ctx, nil, lib, q).Sort; got == "" {
		t.Fatal("not shuffled with the index")
	}
}

func TestPluginShuffleKeepsItsOrderAcrossPages(t *testing.T) {
	s := &Service{pluginShuffles: &pluginShuffleSeeds{}, d: ServiceDeps{PluginLibraries: &shuffleLibraries{ready: true}}}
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
