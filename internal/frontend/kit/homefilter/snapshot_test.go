package homefilter

import (
	"context"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestAllowedMemoizesWithinSnapshot(t *testing.T) {
	calls := 0
	filter := func(_ context.Context, titles []core.Title) []core.Title {
		calls++
		var out []core.Title
		for _, ti := range titles {
			if ti.Key == 10 {
				out = append(out, ti)
			}
		}
		return out
	}
	ctx := With(context.Background(), &Snapshot{})
	items := []core.Title{{Key: 10}, {Key: 20}, {Key: 10}}
	got := Allowed(ctx, items, filter)
	if !got[10] || got[20] || calls != 1 {
		t.Fatalf("first Allowed = %v, calls = %d", got, calls)
	}
	got2 := Allowed(ctx, items, filter)
	if !got2[10] || got2[20] || calls != 1 {
		t.Fatalf("second Allowed = %v, calls = %d", got2, calls)
	}
}

func TestEachFolderDecidesForItself(t *testing.T) {
	holds := func(ctx context.Context, titles []core.Title) (out []core.Title) {
		scope, scoped := core.LibraryVisibilityScope(ctx)
		for _, title := range titles {
			if !scoped || slices.Equal(scope.CatalogueSources, title.Genres) {
				out = append(out, title)
			}
		}
		return out
	}
	page := With(t.Context(), &Snapshot{})
	film := []core.Title{{Key: 10, Genres: []string{"local:2"}}}
	for _, library := range []struct {
		source string
		has    bool
	}{{"local:1", false}, {"local:2", true}, {"", true}, {"local:1", false}} {
		ctx := page
		if library.source != "" {
			ctx = core.WithLibraryVisibilityScope(page, core.Filter{CatalogueSources: []string{library.source}})
		}
		if got := Allowed(ctx, film, holds)[10]; got != library.has {
			t.Errorf("in %q: %t, want %t", library.source, got, library.has)
		}
	}
}
