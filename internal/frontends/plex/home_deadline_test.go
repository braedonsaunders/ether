package plex

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

func TestWholeHomeDeadlineReusesReadyAndFinishedRows(t *testing.T) {
	for _, available := range []bool{true, false} {
		name := "continue ready"
		if !available {
			name = "no rows ready"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv := newTestServer(testServerDeps{HomeCache: &testHomeCache{Revision: func(context.Context, *frontend.User) (frontend.HomeRevision, error) {
					return frontend.HomeRevision{Viewer: "stable"}, nil
				}}})
				defer srv.Close()
				release := make(chan struct{})
				unblock := sync.OnceFunc(func() { close(release) })
				defer unblock()
				var builds atomic.Int32
				progress := model.Hub{HubIdentifier: "home.continue", Title: "Continue Watching", Size: 1,
					Metadata: []model.Metadata{{RatingKey: "17", Title: "In Progress"}}}
				build := func(ctx context.Context, r *http.Request) homeBuild {
					builds.Add(1)
					mc := hubContainer()
					if available {
						mc.Hub = []model.Hub{progress}
						mc.Size = len(mc.Hub)
						pr := FromContext(ctx)
						srv.checkpointHomeRows(r, mc.Hub, srv.hubContext(pr, 0), 12, false, false, false, homeHubSelection{}, nil)
					}
					select {
					case <-release:
					case <-ctx.Done():
						return homeBuild{err: ctx.Err()}
					}
					mc.Hub = append(mc.Hub, model.Hub{HubIdentifier: "movie.new", Title: "Finished Movies", Size: 1})
					mc.Size = len(mc.Hub)
					return homeBuild{mc: mc}
				}
				serve := func() *httptest.ResponseRecorder {
					ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
					defer cancel()
					ctx = frontend.WithHomeResponseBudget(ctx, time.Second)
					ctx = withRequest(ctx, &Request{User: &ownerUser, Format: model.JSON, Product: "Plex for Apple TV", Platform: "tvOS"})
					w := httptest.NewRecorder()
					srv.serveHome(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/hubs", nil), "hubs", build)
					return w
				}
				for open := range 2 {
					started := time.Now()
					got := serve()
					if elapsed := time.Since(started); elapsed >= time.Second {
						t.Fatalf("Home waited %s on an unfinished screen", elapsed)
					}
					if available {
						if open == 1 && time.Since(started) != 0 {
							t.Fatal("the reopen waited for a new response budget")
						}
						if got.Code != http.StatusOK || got.Header().Get("X-Ether-Home-Partial") != "1" ||
							got.Header().Get("Cache-Control") != "no-store" || !strings.Contains(got.Body.String(), "Continue Watching") ||
							strings.Contains(got.Body.String(), "Finished Movies") {
							t.Fatalf("partial Home = %d %v %s", got.Code, got.Header(), got.Body.String())
						}
					} else if got.Code != http.StatusServiceUnavailable {
						t.Fatalf("Home without a ready row returned %d", got.Code)
					}
				}
				unblock()
				synctest.Wait()
				got := serve()
				if builds.Load() != 1 || got.Code != http.StatusOK || got.Header().Get("X-Ether-Home-Partial") != "" ||
					!strings.Contains(got.Body.String(), "Finished Movies") {
					t.Fatalf("finished Home after %d builds = %d %v %s", builds.Load(), got.Code, got.Header(), got.Body.String())
				}
			})
		})
	}
}

func TestWholeHomeKeepsCompletePageDuringRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var recommendation atomic.Uint64
		var permission atomic.Int64
		var builds atomic.Int32
		var pending atomic.Bool
		srv := newTestServer(testServerDeps{HomeCache: &testHomeCache{Revision: func(context.Context, *frontend.User) (frontend.HomeRevision, error) {
			return frontend.HomeRevision{Viewer: "stable", Policy: permission.Load(), Recommendations: recommendation.Load()}, nil
		}}})
		defer srv.Close()
		viewer := frontend.User{ID: 2, MaxContentRating: "PG"}
		build := func(ctx context.Context, _ *http.Request) homeBuild {
			builds.Add(1)
			mc := hubContainer()
			mc.Hub = []model.Hub{{HubIdentifier: "movie.new", Title: "New Movies", Size: 1}}
			switch {
			case pending.Load():
				frontend.ReportHomeWorkPending(ctx)
			case permission.Load() == 0:
				mc.Hub = append(mc.Hub, model.Hub{HubIdentifier: "movie.private", Title: "Private Movies", Size: 1})
			}
			mc.Size = len(mc.Hub)
			return homeBuild{mc: mc}
		}
		serve := func() *httptest.ResponseRecorder {
			ctx := frontend.WithHomeResponseBudget(t.Context(), 8*time.Second)
			ctx = withRequest(ctx, &Request{User: &viewer, Format: model.JSON})
			w := httptest.NewRecorder()
			srv.serveHome(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/hubs", nil), "hubs", build)
			return w
		}
		first := serve()
		if first.Code != http.StatusOK || !strings.Contains(first.Body.String(), "Private Movies") {
			t.Fatalf("initial Home: %d %s", first.Code, first.Body.String())
		}
		pending.Store(true)
		recommendation.Store(1)
		for range 2 {
			reopened := serve()
			if reopened.Code != http.StatusOK || reopened.Header().Get("X-Ether-Home-Partial") != "" ||
				reopened.Body.String() != first.Body.String() {
				t.Fatalf("reopen replaced complete Home: %d %v %s", reopened.Code, reopened.Header(), reopened.Body.String())
			}
			synctest.Wait()
		}
		if got := builds.Load(); got != 2 {
			t.Fatalf("reopening pending refresh built %d pages, want initial and one refresh", got)
		}
		pending.Store(false)
		permission.Store(1)
		safe := serve()
		if safe.Code != http.StatusOK || strings.Contains(safe.Body.String(), "Private Movies") {
			t.Fatalf("reopen reused obsolete permissions: %d %s", safe.Code, safe.Body.String())
		}
	})
}

func TestWholeHomeGivesOrdinaryRowsTimeToFinish(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := newTestServer(testServerDeps{HomeCache: &testHomeCache{Revision: func(context.Context, *frontend.User) (frontend.HomeRevision, error) {
			return frontend.HomeRevision{Viewer: "stable"}, nil
		}}})
		defer srv.Close()
		var builds atomic.Int32
		build := func(ctx context.Context, r *http.Request) homeBuild {
			builds.Add(1)
			mc := hubContainer()
			mc.Hub = []model.Hub{{HubIdentifier: "home.continue", Title: "Continue Watching", Size: 1}}
			srv.checkpointHome(r, mc)
			time.Sleep(4 * time.Second)
			mc.Hub = append(mc.Hub, model.Hub{HubIdentifier: "movie.new", Title: "New Movies", Size: 1})
			mc.Size = len(mc.Hub)
			return homeBuild{mc: mc}
		}
		serve := func() *httptest.ResponseRecorder {
			ctx := frontend.WithHomeResponseBudget(t.Context(), 8*time.Second)
			ctx = withRequest(ctx, &Request{User: &ownerUser, Format: model.JSON})
			w := httptest.NewRecorder()
			srv.serveHome(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/hubs/promoted", nil), "hubs/promoted", build)
			return w
		}
		started := time.Now()
		for range 2 {
			got := serve()
			if got.Code != http.StatusOK || got.Header().Get("X-Ether-Home-Partial") != "" ||
				!strings.Contains(got.Body.String(), "New Movies") || builds.Load() != 1 {
				t.Fatalf("Home after %d builds: %d %v %s", builds.Load(), got.Code, got.Header(), got.Body.String())
			}
		}
		if elapsed := time.Since(started); elapsed != 4*time.Second {
			t.Fatalf("cold open and reopen took %s, want 4s", elapsed)
		}
	})
}

func TestWholeHomeServesReadyMoviesBeforeBlockedShowRow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := newTestServer(testServerDeps{
			Catalog: &fakeCatalog{},
			HomeCache: &testHomeCache{Revision: func(context.Context, *frontend.User) (frontend.HomeRevision, error) {
				return frontend.HomeRevision{Viewer: "stable"}, nil
			}},
		})
		defer srv.Close()
		release := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		movie := frontend.Title{Key: frontend.MovieKey(100), Type: frontend.TypeMovie}
		show := frontend.Title{Key: frontend.ShowKey(101), Type: frontend.TypeShow}
		build := func(ctx context.Context, r *http.Request) homeBuild {
			pr := FromContext(ctx)
			pages := []hubRender{
				{titles: []frontend.Title{show}, paint: func(ctx context.Context) model.Hub {
					select {
					case <-release:
					case <-ctx.Done():
						return model.Hub{}
					}
					return model.Hub{HubIdentifier: "tv.new", Title: "Ready Shows", Metadata: []model.Metadata{{Title: "Show"}}}
				}},
				{titles: []frontend.Title{movie}, paint: func(context.Context) model.Hub {
					return model.Hub{HubIdentifier: "movie.new", Title: "Ready Movies", Metadata: []model.Metadata{{Title: "Movie"}}}
				}},
			}
			container := func(rows []model.Hub) *model.MediaContainer {
				mc := hubContainer()
				mc.Hub = stableHomeHubs(pr, rows)
				mc.Size = len(mc.Hub)
				return mc
			}
			rows := srv.paintHomePagesWithReady(ctx, pr, pages, nil, func(rows []model.Hub) {
				srv.checkpointHome(r, container(rows))
			})
			return homeBuild{mc: container(rows)}
		}
		serve := func() *httptest.ResponseRecorder {
			ctx := frontend.WithHomeResponseBudget(t.Context(), 8*time.Second)
			ctx = withRequest(ctx, &Request{User: &ownerUser, Format: model.JSON})
			w := httptest.NewRecorder()
			srv.serveHome(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/hubs", nil), "hubs", build)
			return w
		}
		first := serve()
		if first.Code != http.StatusOK || first.Header().Get("X-Ether-Home-Partial") != "1" ||
			!strings.Contains(first.Body.String(), "Ready Movies") || strings.Contains(first.Body.String(), "Ready Shows") {
			t.Fatalf("Home while the show row was blocked: %d %v %s", first.Code, first.Header(), first.Body.String())
		}
		unblock()
		synctest.Wait()
		finished := serve()
		body := finished.Body.String()
		if shows, movies := strings.Index(body, "Ready Shows"), strings.Index(body, "Ready Movies"); finished.Code != http.StatusOK ||
			finished.Header().Get("X-Ether-Home-Partial") != "" || shows < 0 || movies <= shows {
			t.Fatalf("completed Home changed row order: %d %v %s", finished.Code, finished.Header(), body)
		}
	})
}

type slowHomeRecommender struct {
	fakeRecommender
	release <-chan struct{}
	calls   atomic.Int32
}

func (r *slowHomeRecommender) HomeHubs(ctx context.Context, _ *frontend.User, _ int) ([]frontend.Hub, error) {
	r.calls.Add(1)
	select {
	case <-r.release:
		return nil, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (r *slowHomeRecommender) SectionHubs(ctx context.Context, viewer *frontend.User, _ frontend.MediaType, count int) ([]frontend.Hub, error) {
	return r.HomeHubs(ctx, viewer, count)
}

func TestWholeHomeDeadlineServesOwnedPlaylistWithoutContinue(t *testing.T) {
	for _, path := range []string{
		"/hubs?excludeContinueWatching=1",
		"/hubs/promoted?contentDirectoryID=1,playlists&excludeContinueWatching=1",
	} {
		t.Run(path, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{})
				unblock := sync.OnceFunc(func() { close(release) })
				rec := &slowHomeRecommender{release: release}
				playlists := newFakePlaylists()
				if _, err := playlists.Create(t.Context(), ownerUser.ID, "Owned Playlist", nil); err != nil {
					t.Fatal(err)
				}
				if _, err := playlists.Create(t.Context(), ownerUser.ID+1, "Private Playlist", nil); err != nil {
					t.Fatal(err)
				}
				srv := newTestServer(testServerDeps{
					Catalog:     &fakeCatalog{},
					Playlists:   playlists,
					Recommender: rec,
					HomeCache: &testHomeCache{Revision: func(context.Context, *frontend.User) (frontend.HomeRevision, error) {
						return frontend.HomeRevision{Viewer: "stable"}, nil
					}},
				})
				defer srv.Close()
				defer unblock()
				serve := func() *httptest.ResponseRecorder {
					ctx := frontend.WithHomeResponseBudget(t.Context(), time.Second)
					ctx = withRequest(ctx, &Request{User: &ownerUser, Format: model.JSON, Product: "Plex Web"})
					w := httptest.NewRecorder()
					req := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
					srv.homeHubs(w, req, req.URL.Path == "/hubs/promoted")
					return w
				}
				assertPlaylist := func(w *httptest.ResponseRecorder, partial string) {
					t.Helper()
					if w.Code != http.StatusOK || w.Header().Get("X-Ether-Home-Partial") != partial ||
						partial != "" && w.Header().Get("Cache-Control") != "no-store" ||
						!strings.Contains(w.Body.String(), "Owned Playlist") || strings.Contains(w.Body.String(), "Private Playlist") ||
						strings.Contains(w.Body.String(), "home.continue") {
						t.Fatalf("Home with ready playlist returned %d %v %s", w.Code, w.Header(), w.Body.String())
					}
				}
				assertPlaylist(serve(), "1")
				if rec.calls.Load() == 0 {
					t.Fatal("the recommendation source was never reached")
				}
				unblock()
				synctest.Wait()
				assertPlaylist(serve(), "")
			})
		})
	}
}
