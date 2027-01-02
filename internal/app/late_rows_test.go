package app

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

// Suggestions, guides and details stand back while somebody waits for a page. A page that
// has nothing left to do but wait for the rows they make doesn't count for that time, or
// both would wait for each other until the end of the request. It counts again when it is
// built once more, and anybody else who waits counts all the time.
func TestPageThatWaitsForLateRowsHoldsNothingUp(t *testing.T) {
	db := store.OpenTest(t)
	for _, gate := range []*store.CatalogueReadGate{nil, store.NewCatalogueReadGate(db, db)} {
		for app, path := range map[string]string{"plex": "/hubs/promoted", "jellyfin": "/jellyfin/UserViews", "emby": "/emby/Users/5/Views", "vela": "/vela/v0/bootstrap", "silo": "/silo/api/v2/home/sections"} {
			a := &App{sqliteReadGate: gate}
			serve := func(page http.HandlerFunc) {
				countAsking(app, &a.pageBuilds, catalogueDeadline(app, page, nil, nil, nil, gate)).
					ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil))
			}
			serve(func(_ http.ResponseWriter, r *http.Request) {
				if !a.somebodyWaits() {
					t.Errorf("%s: a page that is built doesn't count", app)
				}
				made := false
				frontend.DuringLateRows(r.Context(), func() {
					made = !a.somebodyWaits() // what makes the late row looks like this
					serve(func(http.ResponseWriter, *http.Request) {
						if !a.somebodyWaits() {
							t.Errorf("%s: somebody else who waits doesn't count", app)
						}
					})
				})
				if !made {
					t.Errorf("%s, gate %t: the late row stands back for the page that waits for it", app, gate != nil)
				}
				if !a.somebodyWaits() {
					t.Errorf("%s: the page doesn't count when it is built again", app)
				}
			})
			if a.somebodyWaits() {
				t.Errorf("%s: counts when it is over", app)
			}
		}
	}
	// A page that is given up while it waits doesn't stay in the count, nor come back to it.
	a := &App{}
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	enter := func() func() { a.pageBuilds.Add(1); return func() { a.pageBuilds.Add(-1) } }
	ctx, done := countWaiting(r.Context(), enter)
	frontend.DuringLateRows(ctx, done)
	if n := a.pageBuilds.Load(); n != 0 {
		t.Errorf("%d pages counted after the end of the request", n)
	}
}
