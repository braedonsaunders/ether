package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/sync/semaphore"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/itemtotal"
	"github.com/braedonsaunders/ether/internal/store"
)

// The owner's first page in Infuse can wait long for the number of a list. Meanwhile it
// keeps no place that somebody else needs, nor one that the owner's next list needs.
func TestAPageThatWaitsForItsNumberKeepsNobodyWaiting(t *testing.T) {
	for name, serve := range map[string]func(*testing.T, http.Handler) http.Handler{
		"PostgreSQL, one place busy": func(_ *testing.T, page http.Handler) http.Handler {
			places := semaphore.NewWeighted(store.PostgresCatalogueCapacity)
			places.TryAcquire(1)
			return catalogueDeadline("jellyfin", page, places, nil, nil, nil,
				semaphore.NewWeighted(store.PostgresCatalogueCapacity-1))
		},
		"SQLite, two places": func(t *testing.T, page http.Handler) http.Handler {
			db := store.OpenTest(t)
			return catalogueDeadline("jellyfin", page, nil, semaphore.NewWeighted(2), semaphore.NewWeighted(1), store.NewCatalogueReadGate(db, db))
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var totals itemtotal.Kept
				h := serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					viewer := int64(2)
					list := r.URL.Query().Get("uncounted")
					if list != "" {
						viewer = 1
					}
					frontend.ServeCatalogueViewer(w, r, viewer, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if list != "" {
							totals.Exact(core.WithFirstPageItemTotal(r.Context()), list, "one", true, func(context.Context) (int, error) {
								time.Sleep(time.Minute)
								return 7000, nil
							})
						}
						if frontend.BeginCataloguePageAssembly(r.Context()) != nil {
							t.Error("no place to make the page")
						}
						_, _ = w.Write([]byte("whole"))
					}))
				}))
				var asked sync.WaitGroup
				ask := func(path string, longest time.Duration) {
					asked.Go(func() {
						begun, rec := time.Now(), httptest.NewRecorder()
						h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
						if waited := time.Since(begun); rec.Code != http.StatusOK || rec.Body.String() != "whole" || waited > longest {
							t.Errorf("%s: %d after %v, want the page after %v at most", path, rec.Code, waited, longest)
						}
					})
				}
				for _, list := range []string{"films", "series", "drama"} {
					ask("/jellyfin/Items?uncounted="+list, 10*time.Second)
				}
				synctest.Wait()
				for _, path := range []string{"/jellyfin/Items?a", "/jellyfin/Items?b", "/jellyfin/Items/Latest", "/jellyfin/Users/2/Views"} {
					ask(path, 0)
				}
				asked.Wait()
				time.Sleep(5 * time.Minute) // until the counts have ended
			})
		})
	}
}

// Only the wait for a list's number gives the place back. A Home that waits for something
// else, or asks whether it has to, still reads in its place afterwards.
func TestHomesReadInTheirPlaces(t *testing.T) {
	old := smallCatalogueHost
	defer func() { smallCatalogueHost = old }()
	smallCatalogueHost = func() bool { return true }
	for name, homes := range map[string]struct {
		surface, path string
		places        *semaphore.Weighted
		most          int
	}{
		"a small machine": {"jellyfin", "/jellyfin/UserViews", nil, 3},
		"PostgreSQL":      {"vela", "/vela/v0/bootstrap", semaphore.NewWeighted(store.PostgresCatalogueCapacity), store.PostgresCatalogueCapacity},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var reading, most int
				var mu sync.Mutex
				count := func(n int) {
					mu.Lock()
					defer mu.Unlock()
					reading += n
					most = max(most, reading)
				}
				page := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
					_ = core.DuringPublicationWait(r.Context(), func() error { return nil })
					count(1)
					defer count(-1)
					time.Sleep(time.Second)
				})
				h := catalogueDeadline(homes.surface, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					viewer, _ := strconv.ParseInt(r.URL.Query().Get("viewer"), 10, 64)
					frontend.ServeCatalogueViewer(w, r, viewer, page)
				}), homes.places, nil, nil, nil)
				var asked sync.WaitGroup
				for viewer := range 5 {
					asked.Go(func() {
						rec := httptest.NewRecorder()
						h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, homes.path+"?viewer="+strconv.Itoa(viewer+1), nil))
						if rec.Code != http.StatusOK {
							t.Errorf("a Home answers %d", rec.Code)
						}
					})
				}
				asked.Wait()
				if most != homes.most {
					t.Errorf("%d Homes read at once, want %d", most, homes.most)
				}
			})
		})
	}
}
