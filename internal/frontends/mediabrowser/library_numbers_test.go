package mediabrowser

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
)

var numberedLibraries = []string{"Movies", "TV Shows", "Kids", "Anime"}

// slowLibraries is a Jellyfin whose libraries count only when they are let.
type slowLibraries struct {
	inst    *instance
	catalog atomic.Uint64
	rights  atomic.Uint64
	mu      sync.Mutex
	held    chan struct{} // nil lets a count through
	running int
	most    int
	ended   map[string]int // by viewer and library
}

func newSlowLibraries(t *testing.T) *slowLibraries {
	t.Helper()
	s := &slowLibraries{ended: map[string]int{}}
	exp := frontendtest.Experience{
		ViewsFunc: func(context.Context, *frontend.Viewer) ([]frontend.View, error) {
			var views []frontend.View
			for n, name := range numberedLibraries {
				views = append(views, frontend.View{ID: strconv.Itoa(n + 1), LibraryID: frontend.LibraryID(n + 1), Name: name, Type: "movie"})
			}
			return views, nil
		},
		LibraryCountFunc: func(ctx context.Context, viewer *frontend.Viewer, id string) (int, error) {
			s.mu.Lock()
			s.running++
			s.most = max(s.most, s.running)
			held := s.held
			s.mu.Unlock()
			defer func() { s.mu.Lock(); s.running--; s.mu.Unlock() }()
			if held != nil {
				select {
				case <-held:
				case <-ctx.Done():
					return 0, ctx.Err()
				}
			}
			s.mu.Lock()
			s.ended[fmt.Sprint(viewer.ID, "/", id)]++
			s.mu.Unlock()
			n, err := strconv.Atoi(id)
			return n * 10, err
		},
	}
	inst, err := (Jellyfin{MachineID: "test"}).Mount(t.Context(), frontend.Host{Experience: exp,
		Identity: frontendtest.Identity{ResolveFunc: func(_ context.Context, token string) (*frontend.Viewer, error) {
			id, err := strconv.ParseInt(strings.TrimPrefix(token, "viewer-"), 10, 64)
			return &frontend.Viewer{ID: id}, err
		}},
		PageFreshness: func() frontend.PageFreshness {
			return frontend.PageFreshness{Catalog: s.catalog.Load(), AccountAccess: s.rights.Load()}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	s.inst = inst.(*instance)
	t.Cleanup(func() { s.let(); _ = inst.Close(context.Background()) })
	return s
}

func (s *slowLibraries) hold() { s.mu.Lock(); s.held = make(chan struct{}); s.mu.Unlock() }

func (s *slowLibraries) let() {
	s.mu.Lock()
	if s.held != nil {
		close(s.held)
		s.held = nil
	}
	s.mu.Unlock()
}

// finish lets every count end and waits for that.
func (s *slowLibraries) finish() { s.let(); s.inst.flushBackground() }

// check opens the list for a viewer. Its libraries are always the same.
func (s *slowLibraries) check(t *testing.T, what string, viewer int, want ...any) {
	t.Helper()
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/UserViews", nil)
	r.Header.Set("X-Emby-Token", fmt.Sprint("viewer-", viewer))
	s.inst.Handler().ServeHTTP(w, r)
	var body struct{ Items []map[string]any }
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &body) != nil {
		t.Errorf("%s: libraries %d %s", what, w.Code, w.Body)
		return
	}
	var order []string
	var numbers []any
	for _, item := range body.Items {
		order = append(order, item["Name"].(string))
		numbers = append(numbers, item["ChildCount"])
	}
	if !slices.Equal(order, numberedLibraries) || !slices.Equal(numbers, want) {
		t.Errorf("%s: %v with %v, want %v with %v", what, order, numbers, numberedLibraries, want)
	}
}

var (
	allNumbers = []any{10.0, 20.0, 30.0, 40.0}
	noNumbers  = []any{nil, nil, nil, nil}
)

// The list of libraries must open although their numbers take long: on a large
// library that nobody has opened yet, each count can read for many seconds. The
// same libraries come in the same order, without the numbers that aren't there,
// and the next opening has them.
func TestJellyfinLibrariesDoNotWaitForTheirNumbers(t *testing.T) {
	s := newSlowLibraries(t)
	// All counts are held: this returns although not one of them has ended.
	s.hold()
	s.check(t, "while the counts take long", 1, noNumbers...)
	s.check(t, "a second opening meanwhile", 1, noNumbers...)
	bell := frontend.HomeWorkEpoch()
	s.finish()
	if rung := frontend.HomeWorkEpoch() - bell; rung != 1 {
		t.Errorf("unfinished pages were called %d times to be made again, want once for all four", rung)
	}
	if len(s.ended) != 4 {
		t.Errorf("counted %v, want each library", s.ended)
	}
	for id, n := range s.ended {
		if n != 1 {
			t.Errorf("library %s was counted %d times, want once for both openings", id, n)
		}
	}
	s.check(t, "once they are there", 1, allNumbers...)

	// The library has changed. The last numbers stand in until the new ones are there.
	s.catalog.Add(1)
	s.hold()
	s.check(t, "after a change", 1, allNumbers...)
	s.finish()
	s.check(t, "counted again", 1, allNumbers...)

	s.catalog.Add(1)
	clear(s.inst.views.m)
	s.check(t, "fast counts are in the first answer", 1, allNumbers...)
}

// Twenty people who open their app right after a start get their lists, and the counts
// they leave behind don't take the database from the pages they stand back for.
func TestJellyfinLibraryCountsAreFewAtATime(t *testing.T) {
	s := newSlowLibraries(t)
	s.hold()
	var people sync.WaitGroup
	for viewer := 1; viewer <= 20; viewer++ {
		people.Go(func() { s.check(t, "twenty at once", viewer, noNumbers...) })
	}
	people.Wait()
	s.finish()
	if s.most > viewCountPlaces+1 {
		t.Errorf("%d counts at the same time, want %d for people who wait and one behind", s.most, viewCountPlaces)
	}
	for viewer := 1; viewer <= 20; viewer++ {
		s.check(t, "afterwards", viewer, allNumbers...)
	}
	if len(s.ended) != 80 {
		t.Errorf("%d libraries were counted, want 80", len(s.ended))
	}
}

// While titles are written the catalogue changes at every opening. That must not add
// a new count of each library each time.
func TestJellyfinLibraryIsCountedOnceWhileItChanges(t *testing.T) {
	s := newSlowLibraries(t)
	s.hold()
	for range 10 {
		s.catalog.Add(1)
		s.check(t, "during a sync", 1, noNumbers...)
	}
	s.finish()
	for id, n := range s.ended {
		if n != 1 {
			t.Errorf("library %s was counted %d times, want once", id, n)
		}
	}
	s.check(t, "after the sync", 1, allNumbers...)
	if last := s.inst.views.m; len(last) != 4 {
		t.Fatalf("%d numbers are kept, want 4", len(last))
	} else {
		for key, fact := range last {
			if fact.gen.catalog != s.catalog.Load() {
				t.Errorf("library %s keeps the number of change %d, want that of %d", key.view, fact.gen.catalog, s.catalog.Load())
			}
		}
	}
}

// The total of a whole library is its number, once a page can't tell it itself. Any
// filter makes another list of it.
func TestLibraryTotalIsTheNumberOfAWholeLibrary(t *testing.T) {
	s := newSlowLibraries(t)
	viewer := &frontend.Viewer{ID: 1}
	yes := true
	capped := frontend.Page{Items: make([]frontend.Title, 5), Total: 6}
	whole := frontend.ItemQuery{MediaBrowserTypes: true, Recursive: true, Types: []frontend.MediaType{frontend.TypeMovie}, Limit: 5, Sort: frontend.SortTitle, Desc: true}
	with := func(change func(*frontend.ItemQuery)) frontend.ItemQuery { q := whole; change(&q); return q }
	for _, tc := range []struct {
		name string
		view string
		q    frontend.ItemQuery
		page frontend.Page
		want int
	}{
		{"all films", "2", whole, capped, 20},
		{"without a type", "2", with(func(q *frontend.ItemQuery) { q.Types = nil }), capped, 20},
		{"the page knows it", "2", whole, frontend.Page{Items: make([]frontend.Title, 5), Total: 6, TotalExact: true}, 6},
		{"the last page", "2", with(func(q *frontend.ItemQuery) { q.Offset = 10 }), frontend.Page{Items: make([]frontend.Title, 3), Total: 13}, 13},
		{"an empty page behind the end", "2", with(func(q *frontend.ItemQuery) { q.Offset = 10 }), frontend.Page{Total: 10}, 10},
		{"only the number is asked", "2", with(func(q *frontend.ItemQuery) { q.Limit = 0 }), frontend.Page{Total: 6}, 20},
		{"further than the number", "2", with(func(q *frontend.ItemQuery) { q.Offset = 30 }), frontend.Page{Items: make([]frontend.Title, 5), Total: 36}, 36},
		{"series of a film library", "2", with(func(q *frontend.ItemQuery) { q.Types = []frontend.MediaType{frontend.TypeShow} }), capped, 6},
		{"a genre", "2", with(func(q *frontend.ItemQuery) { q.Filter.Genres = []string{"Drama"} }), capped, 6},
		{"a letter", "2", with(func(q *frontend.ItemQuery) { q.Filter.NameStartsWith = "B" }), capped, 6},
		{"unwatched", "2", with(func(q *frontend.ItemQuery) { q.Watched = &yes }), capped, 6},
		{"favorites", "2", with(func(q *frontend.ItemQuery) { q.Favorite = &yes }), capped, 6},
		{"an excluded type", "2", with(func(q *frontend.ItemQuery) { q.ExcludedTypes = []frontend.MediaType{"season"} }), capped, 6},
		{"beside an item", "2", with(func(q *frontend.ItemQuery) { q.AdjacentTo = 7 }), capped, 6},
		{"no such library", "9", whole, capped, 6},
	} {
		if got := s.inst.libraryTotal(t.Context(), viewer, tc.view, tc.q, tc.page); got != tc.want {
			t.Errorf("%s: total %d, want %d", tc.name, got, tc.want)
		}
	}

	// The first page waits for a number that takes longer than a list of libraries does.
	s.catalog.Add(1)
	clear(s.inst.views.m)
	s.hold()
	s.inst.views.listPatience = time.Hour
	time.AfterFunc(2*time.Second, s.let)
	if got := s.inst.libraryTotal(t.Context(), viewer, "2", whole, capped); got != 20 {
		t.Errorf("counted in two seconds: total %d, want 20", got)
	}

	// It doesn't wait for ever, and has what it knows then.
	s.inst.views.listPatience = 10 * time.Millisecond
	s.catalog.Add(1)
	clear(s.inst.views.m)
	s.hold()
	if got := s.inst.libraryTotal(t.Context(), viewer, "2", whole, capped); got != 6 {
		t.Errorf("without a number: total %d, want the page's 6", got)
	}
	s.finish()
	if got := s.inst.libraryTotal(t.Context(), viewer, "2", whole, capped); got != 20 {
		t.Errorf("once it is counted: total %d, want 20", got)
	}

	// The last number stands in after a change of the titles, never after one of the rights.
	// Nobody waits long for a newer one: during a sync it changes at every page.
	s.inst.views.listPatience = time.Hour
	s.catalog.Add(1)
	s.hold()
	if got := s.inst.libraryTotal(t.Context(), viewer, "2", whole, capped); got != 20 {
		t.Errorf("after a title was written: total %d, want the last 20", got)
	}
	s.finish()
	s.inst.views.listPatience = 10 * time.Millisecond
	s.rights.Add(1)
	s.hold()
	if got := s.inst.libraryTotal(t.Context(), viewer, "2", whole, capped); got != 6 {
		t.Errorf("after the viewer's rights changed: total %d, want the page's 6", got)
	}
	s.finish()
}
