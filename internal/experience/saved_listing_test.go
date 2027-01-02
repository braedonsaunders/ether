package experience

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

type listingStore struct {
	mu   sync.Mutex
	docs map[string][]byte
}

func (s *listingStore) LoadPersonalHome(_ context.Context, app string, viewer int64, config string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.docs[fmt.Sprint(app, viewer, config)], nil
}

func (s *listingStore) SavePersonalHome(_ context.Context, app string, viewer int64, config string, body []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.docs[fmt.Sprint(app, viewer, config)] = body
	return nil
}

func (s *listingStore) PersonalHomeViewers(context.Context) ([]core.User, error) { return nil, nil }

// age makes everything saved older.
func (s *listingStore) age(t *testing.T, by time.Duration) {
	t.Helper()
	for key, body := range s.docs {
		doc, err := store.UnpackJSONText(string(body), 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		var saved savedListing
		if err := json.Unmarshal(doc, &saved); err != nil {
			t.Fatal(err)
		}
		saved.BuiltAt = saved.BuiltAt.Add(-by)
		doc, _ = json.Marshal(saved)
		s.docs[key] = []byte(store.PackJSONText(doc, 1<<20, 1<<20))
	}
}

type listingCollections struct {
	core.Collections
	members map[core.RatingKey]bool
	hidden  bool
}

func (c *listingCollections) CheckMembers(ctx context.Context, u *core.User, key core.RatingKey, want []core.RatingKey, limit int) (*core.Collection, bool, error) {
	cols, matched, err := c.CheckMembersBatch(ctx, u, []core.RatingKey{key}, map[core.RatingKey][]core.RatingKey{key: want}, limit)
	return cols[key], matched[key], err
}

func (c *listingCollections) CheckMembersBatch(ctx context.Context, _ *core.User, keys []core.RatingKey, want map[core.RatingKey][]core.RatingKey, _ int) (map[core.RatingKey]*core.Collection, map[core.RatingKey]bool, error) {
	cols, matched := map[core.RatingKey]*core.Collection{}, map[core.RatingKey]bool{}
	for _, key := range keys {
		if c.hidden {
			continue
		}
		cols[key], matched[key] = &core.Collection{Key: key, Title: "Collection", Type: core.TypeMovie}, true
		left := 0
		for _, title := range want[key] {
			if c.members[title] {
				left++
			} else if missing := core.MissingMembers(ctx); missing != nil {
				missing(key, title)
			} else {
				matched[key] = false
			}
		}
		matched[key] = matched[key] && left > 0
	}
	return cols, matched, nil
}

// libraryRule is a library's own rule: it holds titles back from those who see that library.
type libraryRule struct{ held map[core.RatingKey]bool }

func (libraryRule) Allowed(*core.User, *core.Title) bool { return true }

func (r libraryRule) DiscoveryAllowedInLibraryContext(_ context.Context, _ core.Filter, _ *core.User, title *core.Title) bool {
	return !r.held[title.Key]
}

// The rows that Vela showed last are shown again after a start, and a quarter of an hour
// later. Whatever has changed since is left out of them, one by one, and what says which rows
// there are makes new ones at once.
func TestSavedRowsOfVelasHome(t *testing.T) {
	type world struct {
		titles      map[core.RatingKey]core.Title
		unavailable map[core.RatingKey]bool
		held        map[core.RatingKey]bool // by the rule of their library
		collections *listingCollections
		viewer      core.User
		rights      string
		saved       *listingStore
		layout      func()
		written     func()
	}
	collection := core.SmartKey(5)
	names := func(from, to int) (out []string) {
		for i := from; i <= to; i++ {
			out = append(out, fmt.Sprint("Film ", i))
		}
		return out
	}
	without := func(all []string, gone string) []string {
		return slices.DeleteFunc(slices.Clone(all), func(name string) bool { return name == gone })
	}
	for _, tc := range []struct {
		name       string
		change     func(*testing.T, *world)
		mixed, col []string // what the rows show
		other      []string // and another row of the same collection
		made       int      // rows are made for this opening
		later      int      // and behind it
		libraries  []core.LibraryID
	}{
		{name: "nothing", mixed: names(1, 10), col: names(11, 20)},
		{name: "a title was deleted", change: func(_ *testing.T, w *world) { delete(w.titles, core.MovieKey(3)) }, mixed: without(names(1, 10), "Film 3"), col: names(11, 20)},
		{name: "a title got a higher rating", change: func(_ *testing.T, w *world) {
			title := w.titles[core.MovieKey(3)]
			title.ContentRating = "R"
			w.titles[title.Key] = title
		}, mixed: without(names(1, 10), "Film 3"), col: names(11, 20)},
		{name: "a title can't be played now", change: func(_ *testing.T, w *world) { w.unavailable[core.MovieKey(12)] = true }, mixed: names(1, 10), col: without(names(11, 20), "Film 12")},
		{name: "the library's own rule holds a title back", libraries: []core.LibraryID{core.LibraryMovies}, change: func(_ *testing.T, w *world) { w.held[core.MovieKey(3)] = true }, mixed: without(names(1, 10), "Film 3"), col: names(11, 20)},
		{name: "a title has left the collection", change: func(_ *testing.T, w *world) { delete(w.collections.members, core.MovieKey(12)) }, mixed: names(1, 10), col: without(names(11, 20), "Film 12")},
		{name: "a title of the second row has left the collection", change: func(_ *testing.T, w *world) { delete(w.collections.members, core.MovieKey(23)) }, mixed: names(1, 10), col: names(11, 20),
			other: []string{"Film 25", "Film 24", "Film 22", "Film 21", "Film 20", "Film 19", "Film 18", "Film 17", "Film 16"}},
		{name: "all titles have left the collection", change: func(_ *testing.T, w *world) { clear(w.collections.members) }, mixed: names(1, 10)},
		{name: "the collection is not theirs any more", change: func(_ *testing.T, w *world) { w.collections.hidden = true }, mixed: names(1, 10)},
		{name: "a lower limit", change: func(_ *testing.T, w *world) { w.viewer.MaxContentRating = "G" }, made: 1},
		{name: "fewer libraries", change: func(_ *testing.T, w *world) { w.viewer.AllowedLibraries = []core.LibraryID{core.LibraryShows} }, made: 1},
		{name: "settings or blocked words", change: func(_ *testing.T, w *world) { w.rights = "other" }, mixed: names(1, 10), col: names(11, 20), later: 1},
		{name: "another layout", change: func(_ *testing.T, w *world) { w.layout() }, mixed: names(1, 10), col: names(11, 20), made: 1},
		{name: "half an hour later", change: func(t *testing.T, w *world) { w.saved.age(t, 30*time.Minute) }, mixed: names(1, 10), col: names(11, 20), later: 1},
		{name: "a new title", change: func(t *testing.T, w *world) { w.written() }, mixed: names(1, 10), col: names(11, 20), later: 1},
		{name: "weeks later", change: func(t *testing.T, w *world) { w.saved.age(t, 20*24*time.Hour) }, mixed: names(1, 10), col: names(11, 20), made: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := rowViewTables(t)
			w := &world{titles: map[core.RatingKey]core.Title{}, unavailable: map[core.RatingKey]bool{}, held: map[core.RatingKey]bool{}, collections: &listingCollections{members: map[core.RatingKey]bool{}},
				viewer: core.User{ID: 7, MaxContentRating: "PG", AllowedLibraries: tc.libraries}, rights: "rights", saved: &listingStore{docs: map[string][]byte{}},
				layout: func() {
					if _, err := db.Exec(`INSERT INTO personalize_pages(page,document,revision) VALUES('home','{}',2)`); err != nil {
						t.Fatal(err)
					}
				},
				written: func() {
					if _, err := db.Exec(`UPDATE viewer_policy_epoch SET generation=generation+1 WHERE id=1`); err != nil {
						t.Fatal(err)
					}
				}}
			for i := range 25 {
				key := core.MovieKey(int64(i + 1))
				w.titles[key] = core.Title{Key: key, Type: core.TypeMovie, Title: fmt.Sprint("Film ", i+1), ContentRating: "G", Released: time.Now().Add(-time.Hour)}
				w.collections.members[key] = true
			}
			var made atomic.Int32 // new rows can be made behind while it is read
			var alone atomic.Int32
			var behind sync.WaitGroup
			now := time.Now()
			start := func() *RowViewService {
				options := relayOptions(db, &now, 100, true, nil)
				options.VelaRowKey = make([]byte, 32)
				receipts, err := NewReceipts(options)
				if err != nil {
					t.Fatal(err)
				}
				service, err := NewRuntimeRowViews(RuntimeRowViews{DB: db, Protocol: "vela", Receipts: receipts, Collections: w.collections,
					Active: func(context.Context, int64) (*core.User, error) { viewer := w.viewer; return &viewer, nil },
					Visibility: Visibility{Policy: libraryRule{w.held}, TitleScope: func(ctx context.Context, _ *core.User, _ *core.Title) (context.Context, bool) {
						return core.WithLibraryVisibilityScope(ctx, core.Filter{}), true
					}, PrepareTitleScope: func(ctx context.Context, _ *core.User, _ []core.Title) context.Context { return ctx }},
					CachedGet: func(_ context.Context, key core.RatingKey) (*core.Title, error) {
						if title, ok := w.titles[key]; ok {
							return &title, nil
						}
						return nil, core.ErrNotFound
					},
					CachedGetMany: func(_ context.Context, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
						out := map[core.RatingKey]core.Title{}
						for _, key := range keys {
							if title, ok := w.titles[key]; ok {
								out[key] = title
							}
						}
						return out, nil
					},
					CurrentAvailable: func(_ context.Context, batch []core.Title) []core.Title {
						if len(batch) == 1 {
							alone.Add(1)
						}
						return slices.DeleteFunc(slices.Clone(batch), func(title core.Title) bool { return w.unavailable[title.Key] })
					},
					Situation: func(frontend.RowRequest) core.HomeSituation { return core.HomeSituation{Now: now} },
					Snapshot: func(context.Context, frontend.RowRequest, core.HomeSituation) ([]frontend.Row, error) {
						made.Add(1)
						rows := []frontend.Row{{ID: "mixed", Kind: "taste", Title: "Mixed", Purpose: frontend.RowRecommendation}, {ID: "col", Kind: "collection", Title: "Collection", Purpose: frontend.RowRecommendation, Collection: collection},
							{ID: "other", Kind: "collection", Title: "The same in another order", Purpose: frontend.RowRecommendation, Collection: collection}}
						for i := 25; i > 15; i-- {
							if title, ok := w.titles[core.MovieKey(int64(i))]; ok {
								rows[2].Entries = append(rows[2].Entries, frontend.RowEntry{Kind: frontend.RowEntryTitle, Title: &title})
							}
						}
						for i := range 20 {
							if title, ok := w.titles[core.MovieKey(int64(i+1))]; ok {
								rows[i/10].Entries = append(rows[i/10].Entries, frontend.RowEntry{Kind: frontend.RowEntryTitle, Title: &title})
							}
						}
						return rows, nil
					},
					Saved: &SavedListings{Store: w.saved,
						Rights: func(context.Context, *core.User) (string, error) { return w.rights, nil },
						Background: func(work func(context.Context)) bool {
							behind.Go(func() { work(context.Background()) })
							return true
						},
						Read: func(ctx context.Context) context.Context { return ctx },
					},
				})
				if err != nil {
					t.Fatal(err)
				}
				return service
			}
			open := func(service *RowViewService) (shown map[string][]string, pending bool) {
				t.Helper()
				ctx, answered := context.WithCancel(reqmemo.With(t.Context()))
				ctx = frontend.WithHomeWorkPending(ctx, func() { pending = true })
				device, viewer := core.Device{ID: "phone", Platform: "android"}, w.viewer
				views, err := service.ListRowViews(ctx, frontend.RowViewRequest{Viewer: &viewer, Device: device, Protocol: "vela", Placement: frontend.PlacementHome})
				if err != nil {
					t.Fatal(err)
				}
				shown = map[string][]string{}
				for _, view := range views {
					page, err := service.ResolveRowView(ctx, frontend.RowViewPageRequest{Viewer: &viewer, Device: device, Protocol: "vela", ID: view.ID, Limit: 50})
					if err != nil {
						t.Fatal(err)
					}
					for _, entry := range page.Entries {
						shown[view.Key] = append(shown[view.Key], entry.Title.Title)
					}
				}
				answered()
				return shown, pending
			}
			if shown, pending := open(start()); made.Load() != 1 || pending || len(shown["mixed"]) != 10 || len(shown["col"]) != 10 {
				t.Fatalf("the first opening: %v, pending %t, made %d times", shown, pending, made.Load())
			}
			behind.Wait()
			if tc.change != nil {
				tc.change(t, w)
			}
			made.Store(0)
			alone.Store(0)
			service := start()
			shown, pending := open(service)
			if n := alone.Load(); n != 0 && tc.libraries == nil {
				t.Errorf("whether a title can be played was asked for one alone, %d times", n)
			}
			if made.Load() != int32(tc.made) && tc.later == 0 || pending != (tc.later > 0) {
				t.Errorf("made %d times for it, want %d; pending %t", made.Load(), tc.made, pending)
			}
			if tc.other != nil && !slices.Equal(shown["other"], tc.other) {
				t.Errorf("the other row of the collection: %v, want %v", shown["other"], tc.other)
			}
			if tc.mixed != nil && !slices.Equal(shown["mixed"], tc.mixed) || tc.mixed != nil && !slices.Equal(shown["col"], tc.col) {
				t.Errorf("shown:\n%s\nwant:\n%s\n%s", strings.ReplaceAll(fmt.Sprint(shown), "] ", "]\n"), tc.mixed, tc.col)
			}
			behind.Wait()
			if made.Load() != int32(tc.made+tc.later) {
				t.Errorf("made %d times in all, want %d", made.Load(), tc.made+tc.later)
			}
			// What was made is what the next start shows, as it is.
			made.Store(0)
			if _, pending := open(start()); made.Load() != 0 || pending {
				t.Errorf("the start after that: made %d times, pending %t", made.Load(), pending)
			}
		})
	}
}

// New rows for a viewer are made at most once in a while, and those who wait for a page go first,
// though not for ever.
func TestSavedRowsWaitForTheirRound(t *testing.T) {
	busy := false
	l := &savedListingRuntime{d: RuntimeRowViews{Saved: &SavedListings{Busy: func() bool { return busy }}}, every: time.Hour, yield: time.Hour, rounds: map[int64]time.Time{}}
	soon := func() context.Context {
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		t.Cleanup(cancel)
		return ctx
	}
	if !l.waitForRound(t.Context(), 1) || !l.waitForRound(t.Context(), 2) {
		t.Fatal("the first round of two viewers did not begin")
	}
	if l.waitForRound(soon(), 1) {
		t.Fatal("a second round began within the hour")
	}
	l.rounds[1] = time.Now().Add(-2 * time.Hour)
	if !l.waitForRound(t.Context(), 1) {
		t.Fatal("no round an hour later")
	}
	busy = true
	if l.waitForRound(soon(), 3) {
		t.Fatal("a round began although somebody waits for a page")
	}
	l.yield = time.Millisecond
	if !l.waitForRound(t.Context(), 4) {
		t.Fatal("a round waits for ever while somebody waits for a page")
	}
}

// What rows are made from is counted in one run. The counts of another say nothing.
func TestSavedRowsCompareCountsOfTheSameRunOnly(t *testing.T) {
	counts := "1"
	l := &savedListingRuntime{d: RuntimeRowViews{Saved: &SavedListings{Counts: func() string { return counts }}}, run: "this"}
	saved := savedListing{Run: "this", Counts: l.counts(t.Context())}
	if !l.sameCounts(t.Context(), saved) {
		t.Fatal("unchanged counts differ")
	}
	counts = "2"
	if l.sameCounts(t.Context(), saved) {
		t.Fatal("a change was not noticed")
	}
	saved.Run = "earlier"
	if !l.sameCounts(t.Context(), saved) {
		t.Fatal("the counts of another run were compared")
	}
}

// Something that is never finished must not cost everybody a slow Home with each new title. The
// saved rows stay the answer, and only once they are old one opening in savedListingFresh makes
// its own.
func TestARoundThatCameToNothingMakesNobodyWait(t *testing.T) {
	type behindKey struct{}
	behind := func(ctx context.Context) bool { return ctx.Value(behindKey{}) != nil }
	for _, why := range []string{"a source never answers", "the viewer can't be read"} {
		t.Run(why, func(t *testing.T) {
			db := rowViewTables(t)
			var broken atomic.Bool
			var front, rounds atomic.Int32
			var working sync.WaitGroup
			saved := &listingStore{docs: map[string][]byte{}}
			title := core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Film 1", Released: time.Now().Add(-time.Hour)}
			d := RuntimeRowViews{DB: db, Protocol: "vela",
				Active: func(ctx context.Context, id int64) (*core.User, error) {
					if broken.Load() && behind(ctx) && why == "the viewer can't be read" {
						rounds.Add(1)
						return nil, errors.New("busy")
					}
					return &core.User{ID: id}, nil
				},
				CachedGetMany: func(context.Context, []core.RatingKey) (map[core.RatingKey]core.Title, error) {
					return map[core.RatingKey]core.Title{title.Key: title}, nil
				},
				Situation: func(frontend.RowRequest) core.HomeSituation { return core.HomeSituation{} },
				Saved: &SavedListings{Store: saved, Rights: func(context.Context, *core.User) (string, error) { return "rights", nil },
					Read: func(ctx context.Context) context.Context { return context.WithValue(ctx, behindKey{}, true) },
					Background: func(work func(context.Context)) bool {
						working.Go(func() { work(context.Background()) })
						return true
					}}}
			l := &savedListingRuntime{d: d, options: &RowViewOptions{}, places: make(chan struct{}, 1), rounds: map[int64]time.Time{},
				renewed: map[string]bool{}, direct: map[string]bool{}, asked: map[string]time.Time{},
				build: func(ctx context.Context, req frontend.RowViewRequest) ([]RowViewSnapshot, string, error) {
					if behind(ctx) {
						rounds.Add(1)
					} else {
						front.Add(1)
					}
					if broken.Load() {
						frontend.ReportHomeWorkPending(ctx)
					}
					revision, err := d.rowViewRevision(ctx, req.Viewer)
					return []RowViewSnapshot{{Row: frontend.Row{ID: "row", Kind: "taste"}, Revision: revision, Entries: []core.NeutralEntryRef{{Kind: string(frontend.RowEntryTitle), ID: title.Key.String()}}}}, revision, err
				}}
			open := func() {
				t.Helper()
				if _, err := db.Exec(`UPDATE viewer_policy_epoch SET generation=generation+1 WHERE id=1`); err != nil {
					t.Fatal(err)
				}
				ctx, answered := context.WithCancel(reqmemo.With(t.Context()))
				rows, err := l.rows(ctx, frontend.RowViewRequest{Viewer: &core.User{ID: 7}, Protocol: "vela", Placement: frontend.PlacementHome})
				answered()
				if err != nil || len(rows) != 1 || len(rows[0].Entries) != 1 {
					t.Fatalf("rows %v, %v", rows, err)
				}
				working.Wait()
			}
			open()
			broken.Store(true)
			for range 10 {
				open()
			}
			if front.Load() != 1 || rounds.Load() != 10 {
				t.Errorf("%d openings made their own rows, want the first only; %d rounds, want 10", front.Load(), rounds.Load())
			}
			saved.age(t, 30*time.Minute)
			for range 10 {
				open()
			}
			if front.Load() != 2 {
				t.Errorf("with old rows %d openings made their own, want one more", front.Load()-1)
			}
			// One failure is forgotten once a round was whole: whoever comes back the next day
			// is shown the saved rows.
			broken.Store(false)
			open()
			clear(l.asked)
			saved.age(t, 30*time.Minute)
			open()
			if front.Load() != 2 {
				t.Error("an opening made its own rows although the last round was whole")
			}
		})
	}
}
