package plex

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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
		age            time.Duration
	}
	franchise := core.CollectionKey(8092)
	for _, tc := range []struct {
		name   string
		off    func(*server) // what happens while the server is off
		shown  bool          // the page of before is shown
		gone   string        // what is not on it any more
		short  bool          // the page of before lacked rows
		only   string        // "kid" or "owner", if it is about one of them
		update bool          // the app is another version
		other  bool          // the page is from a release that wrote it in another way
	}{
		{name: "nothing changed", off: func(*server) {}, shown: true},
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
		{name: "another layout", off: func(s *server) { s.layout = "other" }},
		{name: "a film was watched", off: func(s *server) { s.rev.Viewer = "2.1.1.1.1.1.1.0" }},
		{name: "something is on the watchlist", off: func(s *server) { s.rev.Viewer = "1.1.1.2.1.1.1.0" }},
		{name: "a month later", off: func(s *server) { s.age = 31 * 24 * time.Hour }},
		{name: "a day later", off: func(s *server) { s.age = 24 * time.Hour }, shown: true},
		{name: "it lacked rows", off: func(*server) {}, short: true},
		{name: "another version of the app", off: func(*server) {}, update: true},
		{name: "a page of another release", off: func(*server) {}, other: true},
	} {
		for _, who := range []string{"kid", "owner"} {
			if tc.only != "" && tc.only != who {
				continue
			}
			t.Run(tc.name+"/"+who, func(t *testing.T) {
				state := &server{titles: map[core.RatingKey]core.Title{}, cols: map[core.RatingKey]core.Collection{
					franchise: {Key: franchise, Title: "Fight Collection", Kind: "franchise", Type: core.TypeMovie, ChildCount: 1}},
					rev:    experience.HomeRevision{ScopedSectionHubs: true, Viewer: "1.1.1.1.1.1.1.0", ViewerVisibility: "1", ViewerHidden: "1.1"},
					viewer: frontend.User{ID: 3, Username: "kid", MaxContentRating: "PG"}, rights: "rights", layout: "layout"}
				if who == "owner" {
					state.viewer = ownerUser
				}
				for _, id := range []int64{1, 2} {
					state.titles[core.MovieKey(id)] = film(id, "G")
				}
				kept := &keptPages{pages: map[string][]byte{}}
				version, run := "1", 0
				var builds, behind int
				start := func() (get func() string, stop func()) {
					run++
					var mu sync.Mutex
					f := newFixture(func(d *testServerDeps) {
						catalog := batchCatalog{d.Catalog.(*fakeCatalog), nil, nil}
						catalog.titles, d.Collections.(*fakeCollections).cols = state.titles, state.cols
						d.Catalog = catalog
						d.HomeCache = &testHomeCache{Revision: func(context.Context, *core.User) (experience.HomeRevision, error) { return state.rev, nil }}
					})
					f.srv.mutateHost(func(host *frontend.Host) {
						host.PageFreshness = func() frontend.PageFreshness { return state.fresh }
						host.PersonalHomes = kept
						host.SavedPageInputs = func(context.Context, *frontend.Viewer) (string, string, error) {
							return state.rights, state.layout, nil
						}
					})
					get = func() string {
						ctx := withRequest(t.Context(), &Request{User: &state.viewer, ClientID: "tv", Format: model.JSON, Product: "Plex Web", Version: version})
						w := httptest.NewRecorder()
						f.srv.serveHome(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/hubs/promoted", nil), "hubs/promoted", func(ctx context.Context, _ *http.Request) homeBuild {
							mu.Lock()
							defer mu.Unlock()
							if ctx.Value(homeRefreshKey{}) != nil {
								behind++
							} else {
								builds++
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
				tc.off(state)
				if state.age > 0 || tc.other {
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
						kept.pages[key] = packHome(t, saved)
					}
				}
				if tc.update {
					version = "2"
				}
				builds, behind = 0, 0
				get, stop = start()
				defer stop()
				again := get()
				if shown := strings.Contains(again, "run 1"); shown != tc.shown || shown == (builds > 0) {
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

// What the viewer has done since is on a new page only. It is waited for, but not for long.
func TestSavedHomeWaitsForWhatTheViewerHasDone(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change bool
		takes  time.Duration
		build  int
		took   time.Duration
	}{
		{"nothing", false, 5 * time.Second, 1, 0},
		{"a quick build", true, 2 * time.Second, 11, 2 * time.Second},
		{"a slow build", true, 9 * time.Second, 1, homeStoredTime},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				kept := &keptPages{pages: map[string][]byte{}}
				for run := range 2 {
					h := newHomeBuildFixture(t)
					h.srv.mutateHost(func(host *frontend.Host) {
						host.PersonalHomes = kept
						host.SavedPageInputs = func(context.Context, *frontend.Viewer) (string, string, error) { return "rights", "layout", nil }
					})
					if run == 0 {
						h.getOnce(t, 15*time.Second)
						homeQuiet(h.srv)
						h.srv.Close()
						continue
					}
					h.builds.Store(10)
					h.takes = tc.takes
					if tc.change {
						h.changeRev(func(rev *experience.HomeRevision) { rev.Viewer = "2.1.1.1.1.1.1.0" })
					}
					if n, took := h.getOnce(t, 15*time.Second); n != tc.build || took != tc.took {
						t.Errorf("build %d after %s, want %d after %s", n, took, tc.build, tc.took)
					}
					time.Sleep(time.Minute)
					h.srv.Close()
				}
			})
		})
	}
}
