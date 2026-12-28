package personalize

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type versionedLibraryTestCatalog struct {
	*fakeCatalog
	revision atomic.Uint64
}

func (c *versionedLibraryTestCatalog) WriteGeneration() uint64 { return c.revision.Load() }

func TestLibraryCandidatePoolSharedAndRevisionBound(t *testing.T) {
	const id = 10
	var cat *versionedLibraryTestCatalog
	var libraryRevision atomic.Int64
	var pages atomic.Int64
	h := newHarness(t, func(o *Options) {
		cat = &versionedLibraryTestCatalog{fakeCatalog: o.Catalog.(*fakeCatalog)}
		o.Catalog = cat
		o.LibraryMembers = func(context.Context, core.LibraryID, []core.RatingKey) (map[core.RatingKey]bool, int64, bool, error) {
			return nil, libraryRevision.Load(), true, nil
		}
		o.BrowsePageLibrary = func(ctx context.Context, got core.LibraryID, q core.BrowseQuery) (core.Page, error) {
			pages.Add(1)
			if got != id || q.Filter.Type != core.TypeMovie || q.Limit != libraryPoolPageSize || !q.NoTotal ||
				core.CatalogViewerID(ctx) != 0 || q.Filter.MaxContentRating != "" {
				t.Errorf("non-neutral or unbounded browse: library=%d viewer=%d query=%+v", got, core.CatalogViewerID(ctx), q)
			}
			return core.Page{Items: []core.Title{{Key: core.MovieKey(42), Type: core.TypeMovie}}}, nil
		}
	})
	read := func(viewer int64, wantPages int64) *libraryPool {
		t.Helper()
		ctx := core.WithCatalogViewer(t.Context(), &core.User{ID: viewer, MaxContentRating: "PG"})
		_, _ = h.e.scopedLibraryPool(ctx, id, core.TypeMovie, false)
		if ready := h.e.BackgroundIdle(); ready != nil {
			select {
			case <-ready:
			case <-time.After(5 * time.Second):
				t.Fatal("library pool did not publish")
			}
		}
		pool, scoped := h.e.scopedLibraryPool(ctx, id, core.TypeMovie, false)
		if !scoped || pool == nil || len(pool.recent) != 1 || pages.Load() != wantPages {
			t.Fatalf("viewer %d: scoped=%v pages=%d, want %d", viewer, scoped, pages.Load(), wantPages)
		}
		return pool
	}
	cold := read(1, 4)
	if warm := read(2, 4); warm != cold {
		t.Fatal("viewer obtained a separate pool")
	}
	cat.revision.Add(1)
	catalogueChanged := read(2, 8)
	libraryRevision.Add(1)
	libraryChanged := read(1, 12)
	old := h.e
	old.Close()
	var err error
	h.e, err = New(old.opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.e.Close)
	if restarted := read(2, 12); restarted.version != libraryChanged.version {
		t.Fatalf("restarted node loaded pool version %d, want %d", restarted.version, libraryChanged.version)
	}
	if !(cold.version < catalogueChanged.version && catalogueChanged.version < libraryChanged.version) {
		t.Fatal("rebuilding either revision must invalidate the assembled rows")
	}
}

// A library page waits a moment for the library's first window, all of them together, and
// not at all for one that could not be built or that nobody builds. It goes out with the
// rest then, says that something is missing, and has the window once it is there.
func TestLibraryPageWaitsAMomentForItsWindow(t *testing.T) {
	const id = 10
	var broken, unknown atomic.Bool
	var builds atomic.Int64
	proceed := make(chan struct{})
	h := newHarness(t, func(o *Options) {
		o.LibraryMembers = func(context.Context, core.LibraryID, []core.RatingKey) (map[core.RatingKey]bool, int64, bool, error) {
			if unknown.Load() {
				return nil, 0, true, errors.New("the disk is gone")
			}
			return nil, 0, true, nil
		}
		o.BrowsePageLibrary = func(ctx context.Context, _ core.LibraryID, q core.BrowseQuery) (core.Page, error) {
			if q.Sort == core.SortReleased {
				builds.Add(1)
			}
			select {
			case <-proceed: // a slow one, or one that never ends
			case <-ctx.Done():
				return core.Page{}, ctx.Err()
			}
			if broken.Load() {
				return core.Page{}, errors.New("the disk is gone")
			}
			return core.Page{Items: []core.Title{{Key: core.MovieKey(42), Type: core.TypeMovie}}}, nil
		}
	})
	ask := func(viewer int64, media core.MediaType) *libraryPool {
		t.Helper()
		pending, later := 0, 0
		ctx := core.WithCatalogViewer(t.Context(), &core.User{ID: viewer})
		ctx = core.WithHomeWorkLater(core.WithHomePageWorkPending(ctx, func() { pending++ }), func() { later++ })
		pool, _ := h.e.scopedLibraryPool(ctx, id, media, false)
		if pending > later || (pool == nil) != (later > 0) {
			t.Errorf("window %t, reported %d times as missing, %d of them for later", pool != nil, pending, later)
		}
		return pool
	}
	key := libraryPoolKey{id: id, media: core.TypeMovie}
	state := func() *libraryPoolBuild {
		h.e.libraryPools.mu.Lock()
		defer h.e.libraryPools.mu.Unlock()
		return h.e.libraryPools.building[key]
	}
	unknown.Store(true)
	if ask(1, core.TypeMovie) != nil || state() != nil {
		t.Error("a window that nobody can build")
	}
	unknown.Store(false)
	if ask(1, core.TypeMovie) != nil {
		t.Error("a window that isn't there")
	}
	first := state()
	if first == nil || time.Now().Before(first.by) {
		t.Fatal("the first page did not wait for the window")
	}
	// Whoever comes next finds the wait over, and begins no second build.
	if ask(2, core.TypeMovie) != nil || state() != first || builds.Load() != 1 {
		t.Errorf("the second viewer: %d builds", builds.Load())
	}
	close(proceed)
	<-first.done
	if pool := ask(2, core.TypeMovie); pool == nil || len(pool.recent) != 1 {
		t.Error("the next page does not have the window")
	}
	// Those who wait get a quick one at once, without another build of the page.
	h.e.libraryPools.mu.Lock()
	quick := &libraryPoolBuild{by: time.Now().Add(time.Hour), done: make(chan struct{})}
	h.e.libraryPools.building[libraryPoolKey{id: id, media: core.TypeShow}] = quick
	h.e.libraryPools.mu.Unlock()
	got := make(chan *libraryPool)
	go func() { got <- ask(1, core.TypeShow) }()
	h.e.libraryPools.mu.Lock()
	h.e.libraryPools.cache.Add(libraryPoolKey{id: id, media: core.TypeShow}, &libraryPool{version: 7})
	delete(h.e.libraryPools.building, libraryPoolKey{id: id, media: core.TypeShow})
	close(quick.done)
	h.e.libraryPools.mu.Unlock()
	if pool := <-got; pool == nil {
		t.Error("a page that waited does not have the window")
	}
}

// One that failed is not waited for: the next attempt is a minute off.
func TestLibraryPageDoesNotWaitForAWindowThatFailed(t *testing.T) {
	h := newHarness(t, func(o *Options) {
		o.LibraryMembers = func(context.Context, core.LibraryID, []core.RatingKey) (map[core.RatingKey]bool, int64, bool, error) {
			return nil, 0, true, nil
		}
		o.BrowsePageLibrary = func(context.Context, core.LibraryID, core.BrowseQuery) (core.Page, error) {
			return core.Page{}, errors.New("the disk is gone")
		}
	})
	build := func() *libraryPoolBuild {
		_, build, _, _ := h.e.readLibraryPool(t.Context(), 10, core.TypeMovie, false)
		return build
	}
	<-build().done
	if next := build(); next == nil || next.by.After(time.Now()) {
		t.Errorf("a page waits for the next attempt: %+v", next)
	}
}
