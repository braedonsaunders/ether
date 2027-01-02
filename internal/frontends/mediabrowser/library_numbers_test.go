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

// The numbers read a lot from a slow disk, and the rows of Home are what the list can't go
// out without. So the rows are read first, and the numbers have the time that is left.
func TestTheRowsOfTheListAreReadBeforeTheNumbers(t *testing.T) {
	var mu sync.Mutex
	var read []string
	note := func(what string) { mu.Lock(); read = append(read, what); mu.Unlock() }
	film := frontend.Title{Key: 1, Type: "movie", Title: "Film"}
	inst, err := (Jellyfin{MachineID: "test"}).Mount(t.Context(), frontend.Host{Experience: frontendtest.Experience{
		ViewsFunc: func(context.Context, *frontend.Viewer) ([]frontend.View, error) {
			return []frontend.View{{ID: "1", LibraryID: 1, Name: "Movies", Type: "movie"}}, nil
		},
		LibraryCountFunc: func(context.Context, *frontend.Viewer, string) (int, error) {
			note("numbers")
			return 10, nil
		},
		RowsFunc: func(context.Context, frontend.RowRequest) ([]frontend.Row, error) {
			note("rows")
			return []frontend.Row{{ID: "home.trending", Title: "Trending Now", Kind: "trending", Purpose: frontend.RowRecommendation, Entries: []frontend.RowEntry{{Kind: frontend.RowEntryTitle, Title: &film}}}}, nil
		},
	}, Sessions: frontendtest.Sessions{}, Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) {
		return &frontend.Viewer{ID: 1}, nil
	}}})
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close(context.Background())
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/UserViews", nil)
	r.Header.Set("X-Emby-Token", "grant")
	r.Header.Set("X-Emby-Device-Id", "living-room")
	inst.Handler().ServeHTTP(w, r)
	inst.(*instance).flushBackground()
	var body struct{ Items []struct{ Name string } }
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Items) != 2 || body.Items[0].Name != "Trending Now" || body.Items[1].Name != "Movies" {
		t.Errorf("the list: %+v", body.Items)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(read, []string{"rows", "numbers"}) {
		t.Errorf("read %q", read)
	}

	now := time.Now()
	for spent, left := range map[time.Duration]time.Duration{0: viewCountPatience, 300 * time.Millisecond: 200 * time.Millisecond, time.Minute: viewCountPatienceLeast} {
		if got := countsUntil(withCountsSince(t.Context(), now.Add(-spent)), now, viewCountPatience).Sub(now); got != left {
			t.Errorf("after %s the numbers have %s, want %s", spent, got, left)
		}
	}
}
