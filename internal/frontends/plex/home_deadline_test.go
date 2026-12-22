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
						srv.checkpointHomeContinue(r, progress, srv.hubContext(pr, 0), 12, false, false, false, homeHubSelection{})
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
				for range 2 {
					started := time.Now()
					got := serve()
					if elapsed := time.Since(started); elapsed >= time.Second {
						t.Fatalf("Home waited %s on an unfinished screen", elapsed)
					}
					if available {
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
