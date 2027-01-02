package plex

import (
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
	"github.com/braedonsaunders/ether/internal/store"
)

// heldRowRecommender is a row still being made: until ready, it has the
// row's name and nothing in it, and it reports its work as pending, as
// a row whose work after a restart has not finished yet.
type heldRowRecommender struct {
	ownRowRecommender
	ready *atomic.Bool
}

func (r *heldRowRecommender) HomeHubs(ctx context.Context, u *core.User, limit int) ([]core.Hub, error) {
	hubs, err := r.ownRowRecommender.HomeHubs(ctx, u, limit)
	if err == nil && !r.ready.Load() {
		frontend.ReportHomeWorkPending(ctx)
		for n := range hubs {
			hubs[n].Items = nil
		}
	}
	return hubs, err
}

type rowPressRecommender struct {
	ownRowRecommender
	read func(context.Context, []core.Hub) []core.Hub
}

func (r *rowPressRecommender) HomeHubs(ctx context.Context, u *core.User, limit int) ([]core.Hub, error) {
	hubs, err := r.ownRowRecommender.HomeHubs(ctx, u, limit)
	if err != nil {
		return nil, err
	}
	return r.read(ctx, hubs), nil
}

// rowPressStage is one server with the trending row of one viewer,
// for pressing play on the row without any stored generation in play.
func rowPressStage(t *testing.T, rows *rowPressRecommender) (*fixture, []string) {
	t.Helper()
	viewer := core.User{ID: 3, PlexID: 3003, Username: "kid", MaxContentRating: "PG", Thumb: "https://plex.tv/users/1/avatar?c=1"}
	users := map[string]core.User{"viewer": viewer}
	var changes atomic.Int64
	rows.changes = &changes
	f := newFixture(func(d *testServerDeps) {
		d.DisableEnrichment = true
		d.Recommender = rows
		catalog := d.Catalog.(*fakeCatalog)
		for n := range int64(40) {
			film := rows.film(viewer.ID, n+1)
			catalog.titles[film.Key] = film
		}
		d.Catalog = batchCatalog{catalog, nil, nil, nil}
		setDepsAuth(d, &fakeAuth{users: maps.Clone(users)})
		// Keep this read outside the shared candidate cache, which has
		// its own observer independent of the play queue.
		d.HomeCache = nil
	})
	t.Cleanup(func() { f.srv.Close() })
	want := []string{}
	for n := range int64(40) {
		if n+1 == 3 {
			continue
		}
		want = append(want, rows.film(viewer.ID, n+1).Key.String())
	}
	slices.Sort(want)
	return f, want
}

func pressRow(t *testing.T, f *fixture) *httptest.ResponseRecorder {
	t.Helper()
	uri := "/hubs/items?identifier=trending.week.movie"
	return f.request(t, http.MethodPost, "/playQueues?type=video&uri="+url.QueryEscape(uri),
		map[string]string{"Accept": "application/json", "X-Plex-Token": "viewer", "X-Plex-Version": "9.9"})
}

// A plugin shelf whose index is still being built plays at once and
// whole: a page-observed read leaves it out and reports pending (as
// pluginitems does), the unobserved read is exact, and the resolve
// whose answer is played is never the observed one.
func TestPluginShelfRowPlaysAtOnceWholeWhileBuilding(t *testing.T) {
	t.Run("overlapping presses", playableShelfDuringAnotherShelfProbe)
	base := testServerDeps{}
	exp := &pluginShelfTestExperience{
		kindVideoHubExperience: &kindVideoHubExperience{Experience: base.experienceService()},
		read: func(ctx context.Context, _ *frontend.Viewer, _ frontend.Device, view, _ string) ([]frontend.Row, error) {
			row := frontend.Row{ID: "plugin:" + view + ":shelf:featured", Title: "Featured", Items: kindClipItems()}
			if core.HomePageWorkObserved(ctx) {
				frontend.ReportHomeWorkPending(ctx)
				row.Items = nil
			}
			return []frontend.Row{row}, nil
		},
	}
	srv := newTestServer(testServerDeps{Experience: exp})
	defer srv.Close()
	pr := &Request{User: &ownerUser, Format: model.JSON}
	ctx := withRequest(t.Context(), pr)
	start := time.Now()
	keys, err := srv.expandURIWith(ctx, pr, "/hubs/items?identifier=plugin:9:shelf:featured&contentDirectoryID=9", true,
		func(_ context.Context, k frontend.RatingKey) ([]frontend.RatingKey, error) {
			return []frontend.RatingKey{k}, nil
		})
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("press took %v, want at once", took)
	}
	if err != nil {
		t.Fatal(err)
	}
	want := []frontend.RatingKey{}
	for _, item := range kindClipItems() {
		want = append(want, item.Key)
	}
	if !slices.Equal(keys, want) {
		t.Fatalf("press got %v, want the whole row %v", keys, want)
	}
}

func TestOrdinaryRowPlaysDuringPluginIndexing(t *testing.T) {
	var observed atomic.Bool
	f, want := rowPressStage(t, &rowPressRecommender{read: func(ctx context.Context, hubs []core.Hub) []core.Hub {
		// A Home build can omit the plugin shelf while its index is pending.
		if core.HomePageWorkObserved(ctx) {
			observed.Store(true)
			frontend.ReportHomeWorkPending(ctx)
			return hubs
		}
		return append(hubs, core.Hub{ID: "plugin:9:shelf:featured", Items: kindClipItems()})
	}})
	checkRowPress(t, f, want)
	if observed.Load() {
		t.Fatal("a playable ordinary row triggered a pending-work probe")
	}
}

func TestRowSettlesBetweenPlayAndProbe(t *testing.T) {
	for _, appearance := range []string{"missing", "empty"} {
		t.Run(appearance, func(t *testing.T) {
			var ready atomic.Bool
			f, want := rowPressStage(t, &rowPressRecommender{read: func(ctx context.Context, hubs []core.Hub) []core.Hub {
				if ready.Load() {
					return hubs
				}
				if core.HomePageWorkObserved(ctx) {
					// Publication won the race with the probe. It sees no pending
					// work, but the first result belongs to an older epoch.
					ready.Store(true)
					core.HomeWorkSettled()
					return hubs
				}
				if appearance == "missing" {
					return nil
				}
				hubs[0].Items = nil
				return hubs
			}})
			checkRowPress(t, f, want)
		})
	}
}

func TestSettledHomeRowResponses(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
	}{{"missing", http.StatusNotFound}, {"empty", http.StatusOK}} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := rowPressStage(t, &rowPressRecommender{read: func(ctx context.Context, hubs []core.Hub) []core.Hub {
				if tc.name == "missing" {
					return nil
				}
				hubs[0].Items = nil
				return hubs
			}})
			w := pressRow(t, f)
			if w.Code != tc.status {
				t.Fatalf("press got %d, want %d", w.Code, tc.status)
			}
			if w.Code == http.StatusOK && len(decodeShelfContainer(t, w.Body.Bytes()).Metadata) != 0 {
				t.Fatal("empty row supplied items")
			}
		})
	}
}

func checkRowPress(t *testing.T, f *fixture, want []string) {
	t.Helper()
	w := pressRow(t, f)
	if w.Code != http.StatusOK {
		t.Fatalf("press = %d %s", w.Code, w.Body.String())
	}
	var got []string
	for _, item := range decodeShelfContainer(t, w.Body.Bytes()).Metadata {
		got = append(got, item.RatingKey)
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("press got %v, want %v", got, want)
	}
}

// D17: right after the update, playing or shuffling a whole row from
// Plex's Home fails until Home has been opened twice. Home and the
// play press send the same app version, as a real app does. With
// beta.1's stored data (v3: generations) the stored row already
// plays. With 0.4.2's stored data (v2: generations, no longer read)
// the row has to be made again while the person waits: the press
// must get the finished row the first time, with the row of whoever
// asks, and a second viewer naming the first one's generation gets
// nothing of it.
func TestStoredHomeRowPlaysBeforeSecondOpening(t *testing.T) {
	for _, tc := range []struct {
		name      string
		downgrade bool // rewrite the stored generations' scope to 0.4.2's v2:
		finish    bool // the row's work finishes while the press waits
		unready   bool // the work never finishes: a repeatable 503, no empty queue
	}{
		{name: "beta.1 data"},
		{name: "0.4.2 data", downgrade: true, finish: true},
		{name: "0.4.2 data not ready in time", downgrade: true, unready: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := store.OpenPath(t.Context(), filepath.Join(t.TempDir(), "home.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			viewer := core.User{ID: 3, PlexID: 3003, Username: "kid", MaxContentRating: "PG", Thumb: "https://plex.tv/users/1/avatar?c=1"}
			other := core.User{ID: 4, PlexID: 4004, Username: "sibling", MaxContentRating: "PG", Thumb: "https://plex.tv/users/1/avatar?c=1"}
			kept := &keptPages{pages: map[string][]byte{}}
			users := map[string]core.User{"viewer": viewer, "other": other}
			var changes atomic.Int64
			ready := &atomic.Bool{}
			ready.Store(true)
			rows := &heldRowRecommender{ownRowRecommender: ownRowRecommender{changes: &changes}, ready: ready}
			start := func() *fixture {
				f := newFixture(func(d *testServerDeps) {
					d.DB, d.DisableEnrichment = db, true
					d.Recommender = rows
					catalog := d.Catalog.(*fakeCatalog)
					for _, u := range []core.User{viewer, other} {
						for n := range int64(40) {
							film := rows.film(u.ID, n+1)
							catalog.titles[film.Key] = film
						}
					}
					d.Catalog = batchCatalog{catalog, nil, nil, nil}
					setDepsAuth(d, &fakeAuth{users: maps.Clone(users)})
					d.HomeCache = &testHomeCache{Revision: func(context.Context, *core.User) (experience.HomeRevision, error) {
						n := changes.Load()
						return experience.HomeRevision{ScopedSectionHubs: true, Viewer: "1.1.1.1.1.1.1.0", Policy: n, MovieHubs: frontend.SectionHubRevision{Visibility: n}}, nil
					}}
				})
				f.srv.mutateHost(func(host *frontend.Host) {
					host.PersonalHomes = kept
					host.SavedPageInputs = func(context.Context, *frontend.Viewer) (string, string, error) { return "rights", "layout", nil }
				})
				return f
			}
			f := start()
			defer func() { f.srv.Close() }()

			w := f.get(t, "/hubs/promoted?count=12", "Accept", "application/json", "X-Plex-Token", "viewer", "X-Plex-Version", "9.9")
			if w.Code != http.StatusOK {
				t.Fatalf("first Home: %d", w.Code)
			}
			mc := decodeShelfContainer(t, w.Body.Bytes())
			var firstKey string
			for _, h := range mc.Hub {
				if h.HubIdentifier == "trending.week.movie" {
					firstKey = h.Key
				}
			}
			if firstKey == "" {
				t.Fatal("the row is not on Home")
			}
			homeQuiet(f.srv)
			waitShelfWrites(t, f.srv)

			// The update and a restart, with the row being made again.
			ready.Store(false)
			f.srv.Close()
			if tc.downgrade {
				if _, err := db.ExecContext(t.Context(), `UPDATE plex_shelf_generations SET scope='v2:'||substr(scope,4)`); err != nil {
					t.Fatal(err)
				}
			}
			f = start()
			if tc.finish {
				go func() {
					time.Sleep(600 * time.Millisecond)
					ready.Store(true)
					core.HomeWorkSettled()
				}()
			}

			want := []string{}
			for n := range int64(40) {
				if n+1 == 3 {
					continue // the R film a child may not see
				}
				want = append(want, rows.film(viewer.ID, n+1).Key.String())
			}
			play := func(extra, token string) *httptest.ResponseRecorder {
				return f.request(t, http.MethodPost, "/playQueues?type=video"+extra+"&uri="+url.QueryEscape(firstKey),
					map[string]string{"Accept": "application/json", "X-Plex-Token": token, "X-Plex-Version": "9.9"})
			}
			if tc.unready {
				if w := play("", "viewer"); w.Code != http.StatusServiceUnavailable {
					t.Fatalf("play a row not ready in time: %d %s, want a repeatable 503", w.Code, w.Body.String())
				}
				return
			}
			for _, extra := range []string{"", "&shuffle=1"} {
				w := play(extra, "viewer")
				if w.Code != http.StatusOK {
					t.Fatalf("play the stored row%s before Home is opened again: %d %s", extra, w.Code, w.Body.String())
				}
				mc := decodeShelfContainer(t, w.Body.Bytes())
				got := []string{}
				for _, item := range mc.Metadata {
					got = append(got, item.RatingKey)
				}
				slices.Sort(got)
				sortedWant := append([]string(nil), want...)
				slices.Sort(sortedWant)
				if !slices.Equal(got, sortedWant) {
					t.Fatalf("play the stored row%s: got %v, want %v", extra, got, sortedWant)
				}
			}

			// A second viewer naming the first one's generation gets
			// nothing of the first one's row: their own row, or none.
			ready.Store(true)
			w = play("", "other")
			if w.Code == http.StatusOK {
				mc := decodeShelfContainer(t, w.Body.Bytes())
				for _, item := range mc.Metadata {
					if slices.Contains(want, item.RatingKey) {
						t.Fatalf("second viewer got the first viewer's title %s from their generation", item.RatingKey)
					}
				}
			}
		})
	}
}

// A missing shelf's pending-work probe must not supply the ordinary read
// for a different shelf in the same library.
func playableShelfDuringAnotherShelfProbe(t *testing.T) {
	probing, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	base := testServerDeps{}
	exp := &revisionedPluginShelfExperience{revision: "known", pluginShelfTestExperience: &pluginShelfTestExperience{
		kindVideoHubExperience: &kindVideoHubExperience{Experience: base.experienceService()},
		read: func(ctx context.Context, _ *frontend.Viewer, _ frontend.Device, view, _ string) ([]frontend.Row, error) {
			if core.HomePageWorkObserved(ctx) {
				once.Do(func() { close(probing) })
				<-release
				frontend.ReportHomeWorkPending(ctx)
				return nil, nil
			}
			// A truncated scan supplies the shelf but leaves no saved fallback.
			return []frontend.Row{{ID: "plugin:" + view + ":shelf:featured", Title: "Featured", ScanTruncated: true, Items: kindClipItems()}}, nil
		},
	}}
	srv := newTestServer(testServerDeps{Experience: exp})
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	done := make(chan struct{})
	defer func() { cancel(); close(release); <-done }()
	press := func(name string) ([]frontend.RatingKey, error) {
		pr := &Request{User: &ownerUser, Format: model.JSON, ClientID: "tv"}
		return srv.expandURIWith(withRequest(ctx, pr), pr, "/hubs/items?identifier=plugin:9:shelf:"+name+"&contentDirectoryID=9", true, func(_ context.Context, k frontend.RatingKey) ([]frontend.RatingKey, error) {
			return []frontend.RatingKey{k}, nil
		})
	}
	go func() { defer close(done); _, _ = press("removed") }()
	select {
	case <-probing:
	case <-ctx.Done():
		t.Fatal("missing shelf did not start a probe")
	}
	keys, err := press("featured")
	clips := kindClipItems()
	if err != nil || !slices.Equal(keys, []frontend.RatingKey{clips[0].Key, clips[1].Key}) {
		t.Fatalf("play during probe: %v, %v", keys, err)
	}
}
