package app

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// Work that stands back sees everybody who waits for a page, in every app and on both
// databases, for as long as they wait. A picture, a stream or an open event connection is
// nobody who waits.
func TestEveryAppsPageCountsAsSomebodyWaiting(t *testing.T) {
	for _, tc := range []struct {
		app, method, path string
		waits             bool
	}{
		{"plex", "GET", "/hubs/promoted", true},
		{"plex", "GET", "/hubs/continueWatching", true},
		{"plex", "GET", "/library/metadata/5", true},
		{"jellyfin", "GET", "/jellyfin/UserViews", true},
		{"jellyfin", "GET", "/jellyfin/Users/5/Items/Latest", true},
		{"emby", "GET", "/emby/Users/5/Views", true},
		{"silo", "GET", "/silo/api/v2/home/sections", true},
		{"vela", "GET", "/vela/v0/bootstrap", true},
		{"vela", "POST", "/vela/v0/search", true},
		{"plex", "GET", "/photo/:/transcode", false},
		{"plex", "GET", "/:/eventsource/notifications", false},
		{"jellyfin", "GET", "/jellyfin/Items/5/Images/Primary", false},
		{"jellyfin", "GET", "/jellyfin/socket", false},
		{"jellyfin", "GET", "/jellyfin/Videos/5/stream", false},
	} {
		a := &App{}
		within := false
		h := countAsking(tc.app, &a.pageBuilds, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { within = a.somebodyWaits() }))
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(tc.method, tc.path, nil))
		if within != tc.waits || a.somebodyWaits() {
			t.Errorf("%s %s: somebody waits %t, afterwards %t", tc.app, tc.path, within, a.somebodyWaits())
		}
	}
	var none *atomic.Int64
	countAsking("plex", none, http.NotFoundHandler()).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/hubs", nil))
}
