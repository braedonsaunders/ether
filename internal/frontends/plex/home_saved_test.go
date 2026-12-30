package plex

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

// keptPages is a store that outlives a server.
type keptPages struct {
	mu    sync.Mutex
	pages map[string][]byte
}

func (k *keptPages) key(app string, viewer int64, config string) string {
	return fmt.Sprint(app, "|", viewer, "|", config)
}

func (k *keptPages) LoadPersonalHome(_ context.Context, app string, viewer int64, config string) ([]byte, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.pages[k.key(app, viewer, config)], nil
}

func (k *keptPages) SavePersonalHome(_ context.Context, app string, viewer int64, config string, body []byte) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.pages[k.key(app, viewer, config)] = body
	return nil
}

func (k *keptPages) PersonalHomeViewers(context.Context) ([]core.User, error) { return nil, nil }

func packHome(t *testing.T, saved savedHome) []byte {
	t.Helper()
	doc, err := json.Marshal(saved)
	if err != nil {
		t.Fatal(err)
	}
	var packed bytes.Buffer
	if err := writeGzip(&packed, doc); err != nil {
		t.Fatal(err)
	}
	return []byte(base64.StdEncoding.EncodeToString(packed.Bytes()))
}

// askedCatalog counts the titles that a viewer with limits is judged by.
type askedCatalog struct {
	batchCatalog
	asked *atomic.Int64
}

func (c askedCatalog) CachedGetMany(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
	c.asked.Add(int64(len(keys)))
	return c.batchCatalog.CachedGetMany(ctx, keys)
}

// The first Home after a start is the finished one of before. Everything that can have
// changed while the server was off is asked for first: nobody sees a title that they may
// not see now, not even once.
func TestFirstHomeAfterAStart(t *testing.T) {
	film := func(id int64, rating string) core.Title {
		return core.Title{Key: core.MovieKey(id), Type: core.TypeMovie, Title: fmt.Sprint("Film ", id), ContentRating: rating, Year: 2001, Released: time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)}
	}
	card := func(id int64) model.Metadata {
		return model.Metadata{RatingKey: core.MovieKey(id).String(), Title: fmt.Sprintf("Film %d.", id)}
	}
	type server struct {
		titles         map[core.RatingKey]core.Title
		cols           map[core.RatingKey]core.Collection
		rev            experience.HomeRevision
		fresh          frontend.PageFreshness
		viewer         frontend.User
		rights, layout string
		rows           map[string]string // what the layout has for each
		age            time.Duration
		plexRated      bool // Plex has rated a title since
		unseen         bool // nothing counts what has changed
	}
	franchise := core.CollectionKey(8092)
	for _, tc := range []struct {
		name    string
		off     func(*server) // what happens while the server is off
		shown   bool          // the page of before is shown
		gone    string        // what is not on it any more
		short   bool          // the page of before lacked rows
		only    string        // "kid" or "owner", if it is about one of them
		update  bool          // the app is another version
		other   bool          // the page is from a release that wrote it in another way
		oldTV   bool          // a no-guide live card saved without a time window
		oldLogo string        // a saved channel with a window but an invalid Image type
		same    bool          // nothing has changed that could take a title from the viewer
		during  bool          // it happens while the page is built, after its titles were read
		held    bool          // Plex has a rating that doesn't count yet
	}{
		{name: "nothing changed", off: func(*server) {}, shown: true, same: true},
		{name: "another order of the rows", off: func(s *server) { s.rev.Ranking = "b"; s.rev.Recommendations++ }, shown: true, same: true},
		{name: "a title got a higher rating during the build", only: "kid", during: true, off: func(s *server) { s.titles[core.MovieKey(2)] = film(2, "R") }, shown: true, gone: "Film 2."},
		{name: "Plex rated a title during the build", only: "kid", during: true, off: func(s *server) { s.titles[core.MovieKey(2)] = film(2, "R"); s.plexRated = true }, shown: true, gone: "Film 2."},
		{name: "a rating from Plex is not proven yet", only: "kid", held: true, off: func(*server) {}, shown: true},
		{name: "a rating from Plex is proven", only: "kid", held: true, off: func(s *server) { s.titles[core.MovieKey(2)] = film(2, "R"); s.unseen = true }, shown: true, gone: "Film 2."},
		{name: "Plex rated a title", only: "kid", off: func(s *server) { s.titles[core.MovieKey(2)] = film(2, "R"); s.plexRated = true }, shown: true, gone: "Film 2."},
		{name: "titles were written", off: func(s *server) { s.rev.Policy += 5; s.rev.MovieHubs.Visibility += 5 }, shown: true},
		{name: "the counters stand elsewhere", off: func(s *server) {
			s.fresh = frontend.PageFreshness{Config: 9, Libraries: 9, LibraryRights: 9, AccountAccess: 9, Safety: 9, Grants: 9, Layout: 9, LayoutSettings: 9, Availability: 9, KindSync: 9}
		}, shown: true},
		{name: "a title got a higher rating", only: "kid", off: func(s *server) { s.titles[core.MovieKey(2)] = film(2, "R") }, shown: true, gone: "Film 2."},
		{name: "a title was deleted", off: func(s *server) { delete(s.titles, core.MovieKey(2)) }, shown: true, gone: "Film 2."},
		{name: "a collection was deleted", off: func(s *server) { delete(s.cols, franchise) }, shown: true, gone: "Fight Collection"},
		{name: "a collection has another name", only: "kid", off: func(s *server) {
			c := s.cols[franchise]
			c.Title = "Film 9 Collection"
			s.cols[franchise] = c
		}, shown: true, gone: "Fight Collection"},
		{name: "a lower limit", only: "kid", off: func(s *server) { s.viewer.MaxContentRating = "G" }},
		{name: "fewer libraries", off: func(s *server) {
			s.viewer.AllowedLibraries = []core.LibraryID{core.LibraryShows}
			s.viewer.IsOwner = false
		}},
		{name: "settings, libraries or blocked words", off: func(s *server) { s.rights = "other" }},
		{name: "a title was hidden", off: func(s *server) { s.rev.ViewerHidden = "1.2" }},
		{name: "another rule of the viewer", off: func(s *server) { s.rev.ViewerVisibility = "7" }},
		{name: "another layout with the same rows", off: func(s *server) { s.layout = "other" }, shown: true},
		{name: "a row was removed", off: func(s *server) { s.layout = "other"; delete(s.rows, "c") }, shown: true, gone: "Fight Collection"},
		{name: "a row shows something else", off: func(s *server) { s.layout = "other"; s.rows["c"] = "changed" }, shown: true, gone: "Fight Collection"},
		{name: "none of its rows is left", off: func(s *server) { s.layout = "other"; clear(s.rows) }},
		{name: "a film was watched", off: func(s *server) { s.rev.Viewer = "2.1.1.1.1.1.1.0" }, shown: true},
		{name: "something is on the watchlist", off: func(s *server) { s.rev.Viewer = "1.1.1.2.1.1.1.0" }, shown: true},
		{name: "a month later", off: func(s *server) { s.age = 31 * 24 * time.Hour }},
		{name: "a day later", off: func(s *server) { s.age = 24 * time.Hour }, shown: true},
		{name: "it lacked rows", off: func(*server) {}, short: true},
		{name: "another version of the app", off: func(*server) {}, update: true},
		{name: "a page of another release", off: func(*server) {}, other: true},
		{name: "a channel saved without a guide window", off: func(*server) {}, oldTV: true},
		{name: "old JSON channel logo", off: func(*server) {}, oldLogo: `{"Image":[{"type":"logo"}]}`},
		{name: "old XML channel logo", off: func(*server) {}, oldLogo: `<Image type="logo"/>`},
	} {
		for _, name := range []string{"kid", "owner", "kid counted", "owner counted"} {
			who, counted := strings.CutSuffix(name, " counted")
			if tc.only != "" && tc.only != who {
				continue
			}
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				state := &server{titles: map[core.RatingKey]core.Title{}, cols: map[core.RatingKey]core.Collection{
					franchise: {Key: franchise, Title: "Fight Collection", Kind: "franchise", Type: core.TypeMovie, ChildCount: 1}},
					rev:    experience.HomeRevision{ScopedSectionHubs: true, Viewer: "1.1.1.1.1.1.1.0", ViewerVisibility: "1", ViewerHidden: "1.1"},
					viewer: frontend.User{ID: 3, Username: "kid", MaxContentRating: "PG"}, rights: "rights", layout: "layout", rows: map[string]string{"a": "first", "c": "second"}}
				if who == "owner" {
					state.viewer = ownerUser
				}
				for _, id := range []int64{1, 2} {
					state.titles[core.MovieKey(id)] = film(id, "G")
				}
				kept := &keptPages{pages: map[string][]byte{}}
				version, run := "1", 0
				var builds, behind int
				var asked atomic.Int64 // titles, whether they may be shown
				// What the database counts moves with every change to a title.
				count := func() string {
					if state.plexRated || state.unseen {
						return "as before"
					}
					ratings := map[core.RatingKey]string{}
					for key, title := range state.titles {
						ratings[key] = title.ContentRating
					}
					name := fmt.Sprint(ratings, state.cols, state.rev.Policy, state.rev.MovieHubs.Visibility)
					if name == fmt.Sprint(map[core.RatingKey]string{core.MovieKey(1): "G", core.MovieKey(2): "G"}, map[core.RatingKey]core.Collection{
						franchise: {Key: franchise, Title: "Fight Collection", Kind: "franchise", Type: core.TypeMovie, ChildCount: 1}}, 0, 0) {
						return "as before"
					}
					return name
				}
				start := func() (get func() string, stop func()) {
					run++
					var mu sync.Mutex
					f := newFixture(func(d *testServerDeps) {
						catalog := askedCatalog{batchCatalog{d.Catalog.(*fakeCatalog), nil, nil, nil}, &asked}
						catalog.titles, d.Collections.(*fakeCollections).cols = state.titles, state.cols
						d.Catalog = catalog
						d.HomeCache = &testHomeCache{Revision: func(context.Context, *core.User) (experience.HomeRevision, error) { return state.rev, nil }}
					})
					f.srv.mutateHost(func(host *frontend.Host) {
						host.PageFreshness = func() frontend.PageFreshness { return state.fresh }
						host.PersonalHomes = kept
						if counted {
							host.SavedPageTitles = func(context.Context) (string, error) { return count(), nil }
							host.RatedAbove = func(context.Context, []core.RatingKey, string) ([]core.RatingKey, error) {
								if tc.held {
									return []core.RatingKey{core.MovieKey(2)}, nil
								}
								return nil, nil
							}
							host.RatingsSince = func(context.Context, time.Time, []core.RatingKey) (bool, error) { return state.plexRated, nil }
						}
						host.SavedPageInputs = func(context.Context, *frontend.Viewer) (string, string, error) {
							return state.rights, state.layout, nil
						}
						host.ShownRows = func(_ context.Context, _ *frontend.Viewer, ids []string) (map[string]string, string) {
							return maps.Clone(state.rows), state.layout
						}
					})
					get = func() string {
						ctx := withRequest(t.Context(), &Request{User: &state.viewer, ClientID: "tv", Format: model.JSON, Product: "Plex Web", Version: version})
						w := httptest.NewRecorder()
						f.srv.serveHome(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/hubs/promoted", nil), "hubs/promoted", func(ctx context.Context, _ *http.Request) homeBuild {
							if !wholeHome(ctx) {
								return homeBuild{mc: &model.MediaContainer{}} // it has none of the rows that are built alone
							}
							mu.Lock()
							defer mu.Unlock()
							if ctx.Value(homeRefreshKey{}) != nil {
								behind++
							} else {
								builds++
							}
							if tc.during && run == 1 {
								tc.off(state)
							}
							return homeBuild{mc: &model.MediaContainer{Hub: []model.Hub{
								{HubIdentifier: "a", Title: fmt.Sprintf("run %d", run), Metadata: []model.Metadata{card(1), card(2)}},
								{HubIdentifier: "c", Title: "Fight Collection", Metadata: []model.Metadata{card(1)}}}},
								served: map[string]frontend.Hub{"c": {ID: "c", Key: franchise}}, partial: tc.short}
						})
						if w.Code != http.StatusOK {
							t.Fatalf("%d: %s", w.Code, w.Body)
						}
						return w.Body.String()
					}
					return get, func() { homeQuiet(f.srv); f.srv.Close() }
				}
				get, stop := start()
				first := get()
				stop()
				for _, on := range []string{"run 1", "Film 1.", "Film 2.", "Fight Collection"} {
					if !strings.Contains(first, on) {
						t.Fatalf("the first Home lacks %q: %s", on, first)
					}
				}
				if !tc.during {
					tc.off(state)
				}
				if state.age > 0 || tc.other || tc.oldTV || tc.oldLogo != "" {
					for key, page := range kept.pages {
						doc, err := unpackHome(page)
						if err != nil {
							t.Fatal(err)
						}
						var saved savedHome
						if err := json.Unmarshal(doc, &saved); err != nil {
							t.Fatal(err)
						}
						saved.BuiltAt = saved.BuiltAt.Add(-state.age)
						if tc.other {
							saved.Version++
						}
						if tc.oldTV {
							saved.Shows.Live = []savedAiring{{Channel: "one", Card: "channel-one", Row: "live"}}
						}
						if tc.oldLogo != "" {
							saved.Shows.Live = []savedAiring{{Channel: "one", Card: "channel-one", Row: "live", End: time.Now().Add(time.Hour).Unix()}}
							saved.Body += tc.oldLogo
						}
						kept.pages[key] = packHome(t, saved)
					}
				}
				if tc.update {
					version = "2"
				}
				builds, behind = 0, 0
				get, stop = start()
				defer stop()
				asked.Store(0)
				again := get()
				if n := asked.Load(); counted && tc.same && who == "kid" && n != 0 {
					t.Errorf("%d titles were asked for again although nothing has changed", n)
				}
				if shown := strings.Contains(again, "run 1"); shown != tc.shown || !shown && builds == 0 {
					t.Fatalf("the page of before is shown %t, with %d builds: %s", shown, builds, again)
				}
				if tc.shown {
					for _, on := range []string{"Film 1.", "Film 2.", "Fight Collection"} {
						if there := strings.Contains(again, on); there == (on == tc.gone) {
							t.Errorf("%q is there %t: %s", on, there, again)
						}
					}
				}
			})
		}
	}
}

// What was shown from before the start is replaced behind it, and the next opening has it.
func TestSavedHomeIsBuiltAnewBehindTheAnswer(t *testing.T) {
	kept := &keptPages{pages: map[string][]byte{}}
	for run, want := range []string{"build 1.", "build 1."} {
		h := newHomeBuildFixture(t)
		h.builds.Store(int32(10 * run))
		h.srv.mutateHost(func(host *frontend.Host) {
			host.PersonalHomes = kept
			host.SavedPageInputs = func(context.Context, *frontend.Viewer) (string, string, error) { return "rights", "layout", nil }
		})
		if n, _ := h.getOnce(t, 15*time.Second); fmt.Sprintf("build %d.", n) != want {
			t.Fatalf("start %d: build %d is shown, want %s", run+1, n, want)
		}
		homeQuiet(h.srv)
		if n, _ := h.getOnce(t, 15*time.Second); run == 1 && n != 11 {
			t.Errorf("the second opening shows build %d", n)
		}
		h.srv.Close()
	}
	// What was built last is what the next start shows.
	h := newHomeBuildFixture(t)
	defer h.srv.Close()
	h.srv.mutateHost(func(host *frontend.Host) {
		host.PersonalHomes = kept
		host.SavedPageInputs = func(context.Context, *frontend.Viewer) (string, string, error) { return "rights", "layout", nil }
	})
	if n, _ := h.getOnce(t, 15*time.Second); n != 11 {
		t.Errorf("the third start shows build %d", n)
	}
}

// Nobody waits when Home is opened for the first time after a start: the saved one is shown.
// What is new is on the next one. After the owner has changed the layout that is so for
// certain, however long it takes; nothing else is waited for in vain, or not again.
func TestSavedHomeIsShownAtOnceAndThenTheNewOne(t *testing.T) {
	const minute = time.Minute
	type opening struct {
		at    time.Duration // since the first
		build int           // the saved one is 1, and those of this start begin with 11
		after time.Duration
	}
	watched := func(h *homeBuildFixture) {
		h.changeRev(func(rev *experience.HomeRevision) { rev.Viewer = "2.1.1.1.1.1.1.0" })
	}
	for _, tc := range []struct {
		name     string
		change   func(*homeBuildFixture)
		layout   string
		lacks    time.Duration // until then a row is not ready
		restless bool          // other work of the server ends all the time
		takes    time.Duration
		open     []opening
	}{
		{name: "nothing", takes: 2 * time.Second, open: []opening{{0, 1, 0}, {time.Second, 1, 0}, {10 * time.Second, 11, 0}}},
		{name: "a film was watched", change: watched, takes: 2 * time.Second, open: []opening{{0, 1, 0}, {10 * time.Second, 11, 0}}},
		{name: "a film was watched, slow", change: watched, takes: 9 * time.Second, open: []opening{{0, 1, 0}, {5 * time.Second, 1, 0}, {10 * time.Second, 11, 0}}},
		{name: "another layout", layout: "other", takes: 9 * time.Second, open: []opening{{0, 1, 0}, {time.Second, 1, 0}, {5 * time.Second, 11, 4 * time.Second}}},
		{name: "another layout, slow", layout: "other", takes: 40 * time.Second, open: []opening{{0, 1, 0}, {5 * time.Second, 1, 13 * time.Second}, {30 * time.Second, 11, 10 * time.Second}}},
		{name: "a row gets ready", lacks: 3 * time.Second, takes: 2 * time.Second, open: []opening{{0, 1, 0}, {5 * time.Second, 12, 2 * time.Second}}},
		// A new one that is still being built when the row gets ready would take longer than
		// anybody should wait for one row, so the saved one is shown once more until it is done.
		{name: "a row gets ready meanwhile", lacks: 3 * time.Second, takes: 9 * time.Second,
			open: []opening{{0, 1, 0}, {5 * time.Second, 1, 0}, {10 * time.Second, 11, 0}, {15 * time.Second, 11, 0}, {30 * time.Second, 11, 0}}},
		{name: "a row does not get ready", lacks: time.Hour, restless: true, takes: 2 * time.Second,
			open: []opening{{0, 1, 0}, {5 * time.Second, 1, 2 * time.Second}, {15 * time.Second, 1, 0}, {25 * time.Second, 1, 0}, {2 * minute, 1, 2 * time.Second},
				{6 * minute, 1, 2 * time.Second}, {7 * minute, 16, 0}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				kept, layout := &keptPages{pages: map[string][]byte{}}, "layout"
				start := func() *homeBuildFixture {
					h := newHomeBuildFixture(t)
					h.srv.mutateHost(func(host *frontend.Host) {
						host.PersonalHomes = kept
						host.SavedPageInputs = func(context.Context, *frontend.Viewer) (string, string, error) { return "rights", layout, nil }
						host.ShownRows = func(context.Context, *frontend.Viewer, []string) (map[string]string, string) {
							return map[string]string{"row": "as it was"}, layout
						}
					})
					return h
				}
				h := start()
				h.getOnce(t, 15*time.Second)
				homeQuiet(h.srv)
				h.srv.Close()

				h = start()
				defer h.srv.Close()
				h.builds.Store(10)
				h.takes = tc.takes
				if tc.change != nil {
					tc.change(h)
				}
				if tc.layout != "" {
					layout = tc.layout
				}
				if tc.lacks > 0 {
					h.lacks.Store(true)
					time.AfterFunc(tc.lacks, func() { h.lacks.Store(false); core.HomeWorkSettled() })
				}
				begun := time.Now()
				for _, o := range tc.open {
					time.Sleep(time.Until(begun.Add(o.at)))
					if tc.restless {
						core.HomeWorkSettled()
					}
					if n, took := h.getOnce(t, 15*time.Second); n != o.build || took.Round(time.Second/2) != o.after {
						t.Errorf("opened after %s: build %d after %s, want %d after %s", o.at, n, took, o.build, o.after)
					}
				}
				h.lacks.Store(false)
				time.Sleep(minute)
			})
		})
	}
}
