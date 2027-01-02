package plex

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

// A plugin that is down, for days perhaps, doesn't hold anybody's Home: not the first one
// and not the next. The other rows are there, and the plugin's are back once it works.
func TestHomeDoesNotWaitForABrokenPlugin(t *testing.T) {
	for name, failure := range map[string]error{"answers with an error": errors.New("HTTP 503"), "is not available": frontend.ErrNotAvailable, "never answers": nil} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				movie := frontend.Title{Key: frontend.MovieKey(100), Type: frontend.TypeMovie, Title: "Healthy Movie", Year: 2025}
				base := testServerDeps{
					Catalog: &fakeCatalog{titles: map[frontend.RatingKey]frontend.Title{movie.Key: movie}},
					Recommender: &multiLibraryRecommender{bySection: map[int][]frontend.Hub{
						1: {{ID: "movie.featured", Title: "Healthy Movies", Type: frontend.TypeMovie, Items: []frontend.Title{movie}, Promoted: true}},
					}},
				}
				var works atomic.Bool
				exp := &revisionedPluginShelfExperience{pluginShelfTestExperience: &pluginShelfTestExperience{
					kindVideoHubExperience: &kindVideoHubExperience{Experience: base.experienceService()},
					read: func(ctx context.Context, _ *frontend.Viewer, _ frontend.Device, _, _ string) ([]frontend.Row, error) {
						if works.Load() {
							return []frontend.Row{{ID: "plugin:9:shelf:featured", Title: "Featured", Items: kindClipItems()}}, nil
						}
						if failure == nil {
							<-ctx.Done()
							return nil, ctx.Err()
						}
						return nil, failure
					},
				}}
				srv := newTestServer(testServerDeps{Experience: exp})
				defer srv.Close()
				srv.mutateHost(func(host *frontend.Host) {
					host.Now = time.Now
					host.PageFreshness = func() frontend.PageFreshness { return frontend.PageFreshness{Config: 1, Layout: 1, KindSync: 1} }
				})
				open := func() (body string, took time.Duration) {
					ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
					defer cancel()
					w, start := httptest.NewRecorder(), time.Now()
					ctx = withRequest(ctx, &Request{User: &ownerUser, Format: model.JSON, Product: "Plex Web", Platform: "Chrome"})
					srv.handlePromotedHubs(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/hubs/promoted?contentDirectoryID=1,9", nil))
					return w.Body.String(), time.Since(start)
				}
				for _, pause := range []time.Duration{0, time.Minute, time.Hour} {
					time.Sleep(pause)
					body, took := open()
					t.Logf("%s later: after %s", pause, took)
					if !strings.Contains(body, "Healthy Movie") || took > pluginShelfHomeWait+time.Second {
						t.Errorf("%s later: after %s: %.200s", pause, took, body)
					}
				}
				works.Store(true)
				for range 3 {
					time.Sleep(time.Minute)
					open()
				}
				if body, _ := open(); !strings.Contains(body, "Opening Cut") {
					t.Errorf("the plugin works again, its row isn't there: %.300s", body)
				}
			})
		})
	}
}
