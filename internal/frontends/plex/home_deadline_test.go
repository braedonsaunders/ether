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
