package app

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
	"golang.org/x/sync/semaphore"
)

// On PostgreSQL a Home keeps its admission until it is built, which can take longer than
// an app waits. Continue Watching, asked for alone, never waits for one: not for those of
// other people, nor for all that the viewer's own apps have begun.
func TestContinueWatchingNeverWaitsForAHome(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		homes := make(chan struct{})
		inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			viewer, _ := strconv.ParseInt(r.Header.Get("viewer"), 10, 64)
			frontend.ServeCatalogueViewer(w, r, viewer, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/hubs/promoted" {
					<-homes
				}
				_, _ = w.Write([]byte("whole"))
			}))
		})
		h := catalogueDeadline("plex", inner, semaphore.NewWeighted(store.PostgresCatalogueCapacity), nil, nil, nil,
			semaphore.NewWeighted(store.PostgresCatalogueCapacity-1))
		ask := func(viewer int, path string) *httptest.ResponseRecorder {
			r := httptest.NewRequest(http.MethodGet, path, nil)
			r.Header.Set("viewer", strconv.Itoa(viewer))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			return rec
		}
		for i := range 12 {
			go ask(1+i%4, "/hubs/promoted")
		}
		synctest.Wait()
		for viewer := 1; viewer <= 8; viewer++ {
			for _, path := range []string{"/hubs/continueWatching", "/hubs/continueWatching/items", "/hubs/home/continueWatching"} {
				begun := time.Now()
				if rec := ask(viewer, path); rec.Code != http.StatusOK || rec.Body.String() != "whole" || time.Since(begun) != 0 {
					t.Errorf("viewer %d, %s: %d %q after %s", viewer, path, rec.Code, rec.Body, time.Since(begun))
				}
			}
		}
		close(homes)
	})
}
