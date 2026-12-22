package plex

import (
	"context"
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

func TestPinnedPromotedHomeWaitsForColdPluginShelves(t *testing.T) {
	const rowID = "plugin:9:facet:genre:documentary"
	restricted := &frontend.User{ID: ownerUser.ID + 1, MaxContentRating: "PG", AllowedLibraries: []frontend.LibraryID{1, 9}}
	denied := &frontend.User{ID: ownerUser.ID + 2, MaxContentRating: "PG", AllowedLibraries: []frontend.LibraryID{1}}
	for _, tc := range []struct {
		name       string
		viewer     *frontend.User
		slow       bool
		android    bool
		pageBudget bool
	}{
		{name: "owner", viewer: &ownerUser},
		{name: "restricted", viewer: restricted},
		{name: "plugin library denied", viewer: denied},
		{name: "Apple TV shelf completes within the whole page budget", viewer: restricted, pageBudget: true},
		{name: "Apple TV blocked source", viewer: restricted, slow: true},
		{name: "Android TV ready source", viewer: restricted, android: true},
		{name: "Android TV blocked source", viewer: restricted, slow: true, android: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				movie := frontend.Title{Key: frontend.MovieKey(100), Type: frontend.TypeMovie, Title: "Healthy Movie", ContentRating: "PG", Year: 2025}
				items := kindClipItems()
				for i := range items {
					items[i].ContentRating = "PG"
				}
				base := testServerDeps{
					Catalog: &fakeCatalog{titles: map[frontend.RatingKey]frontend.Title{movie.Key: movie}},
					Recommender: presentLayout{
						fakeRecommender: &fakeRecommender{section: map[frontend.MediaType][]frontend.Hub{
							frontend.TypeMovie: {{ID: "movie.featured", Title: "Featured Movies", Type: frontend.TypeMovie, Items: []frontend.Title{movie}, Promoted: true}},
						}},
						stamp: "pinned-home",
						order: []string{"movie.featured", rowID},
						present: map[string]frontend.RowPresentation{
							rowID: {Library: 9, ExplicitLibrary: true},
						},
					},
				}
				var reads atomic.Int32
				release := make(chan struct{})
				base.Experience = &revisionedPluginShelfExperience{pluginShelfTestExperience: &pluginShelfTestExperience{
					kindVideoHubExperience: &kindVideoHubExperience{Experience: base.experienceService()},
					read: func(ctx context.Context, viewer *frontend.Viewer, _ frontend.Device, view, _ string) ([]frontend.Row, error) {
						if view != "9" {
							return nil, nil
						}
						reads.Add(1)
						if tc.slow {
							select {
							case <-ctx.Done():
								return nil, ctx.Err()
							case <-release:
							}
						} else if tc.pageBudget {
							time.Sleep(2 * pluginShelfHomeReadBudget)
						} else {
							time.Sleep(time.Millisecond)
						}
						visible := items
						if !viewer.IsOwner {
							visible = items[:1]
						}
						return []frontend.Row{{ID: rowID, Title: "Documentaries", Items: visible}}, nil
					},
				}}
				srv := newTestServer(base)
				defer srv.Close()
				var pageBuilds atomic.Int32
				srv.mutateHost(func(host *frontend.Host) {
					host.BrowseBoundary = func(context.Context, time.Time) (time.Time, error) {
						pageBuilds.Add(1)
						return time.Time{}, nil
					}
				})
				serve := func() *httptest.ResponseRecorder {
					budget := 15 * time.Second
					pr := &Request{User: tc.viewer, Format: model.JSON, Product: "Plex for Apple TV", Platform: "tvOS"}
					path := "/hubs/promoted?contentDirectoryID=1,2&pinnedContentDirectoryID=1,2&includeMeta=1&excludeFields=summary&count=12&includeExternalMetadata=1&includeRecentChannels=1"
					if tc.android {
						pr.Product, pr.Platform, pr.Version = "Plex for Android (TV)", "Android", "2026.24.1"
						path = "/hubs/promoted?contentDirectoryID=1&pinnedContentDirectoryID=1&count=20&excludeContinueWatching=1&excludeFields=file,tagline&includeDetails=1&includeMeta=1&includeOnDeck=1"
					}
					ctx, cancel := context.WithTimeout(t.Context(), budget)
					defer cancel()
					if tc.pageBudget {
						ctx = frontend.WithHomeResponseBudget(ctx, time.Second)
					}
					ctx = withRequest(ctx, pr)
					rr := httptest.NewRecorder()
					srv.handlePromotedHubs(rr, httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil))
					return rr
				}
				assertComplete := func(rr *httptest.ResponseRecorder) {
					t.Helper()
					body := rr.Body.String()
					allowed := tc.viewer != denied
					if rr.Code != http.StatusOK || rr.Header().Get("X-Ether-Home-Partial") != "" ||
						!strings.Contains(body, movie.Title) || strings.Contains(body, rowID) != allowed ||
						strings.Contains(body, items[0].Title) != allowed || strings.Contains(body, items[1].Title) != tc.viewer.IsOwner {
						t.Fatalf("complete Home: status=%d headers=%v body=%s", rr.Code, rr.Header(), body)
					}
				}
				started := time.Now()
				first := serve()
				if waited := time.Since(started); tc.slow && waited != pluginShelfHomeReadBudget {
					t.Errorf("a blocked plugin held Home for %s, want %s", waited, pluginShelfHomeReadBudget)
				}
				if tc.slow {
					srv.pluginShelfLastGood.mu.Lock()
					completeSnapshots := len(srv.pluginShelfLastGood.entries)
					srv.pluginShelfLastGood.mu.Unlock()
					close(release)
					if completeSnapshots != 0 {
						t.Fatalf("blocked plugin published %d complete snapshots", completeSnapshots)
					}
					if first.Code != http.StatusOK || first.Header().Get("X-Ether-Home-Partial") != "1" || first.Header().Get("Cache-Control") != "no-store" ||
						!strings.Contains(first.Body.String(), movie.Title) || strings.Contains(first.Body.String(), rowID) {
						t.Fatalf("Home at cutoff: status=%d headers=%v body=%s", first.Code, first.Header(), first.Body.String())
					}
					synctest.Wait()
					assertComplete(serve())
				} else {
					assertComplete(first)
					second := serve()
					assertComplete(second)
					if tc.pageBudget && (pageBuilds.Load() != 1 || second.Body.String() != first.Body.String()) {
						t.Fatalf("unchanged second open rebuilt Home: %d page builds", pageBuilds.Load())
					}
				}
				wantReads := int32(1)
				if tc.viewer == denied {
					wantReads = 0
				}
				if got := reads.Load(); got != wantReads {
					t.Fatalf("plugin reads = %d, want %d", got, wantReads)
				}
			})
		})
	}
}
