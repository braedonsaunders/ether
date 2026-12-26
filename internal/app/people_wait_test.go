package app

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// Work that nobody waits for stands back for everybody who waits: for a list, a Home, a
// search or the page of a title, in every app. Pictures, streams, and what an app asks for
// again and again don't count, or it would never begin.
func TestWhoWaitsForAPage(t *testing.T) {
	for surface, paths := range map[string]map[bool][]string{
		"plex": {
			true:  {"/hubs/promoted", "/hubs/search", "/library/sections/1/all", "/library/metadata/1", "/search"},
			false: {"/photo/:/transcode", "/:/eventsource/notifications", "/library/parts/1/2/file.mkv", "/identity", "/status/sessions"},
		},
		"vela": {
			true: {"/vela/v0/bootstrap", "/vela/v0/rows/1", "/vela/v0/libraries/1/items", "/vela/v0/search", "/vela/v0/titles/1", "/vela/v0/titles/1/versions",
				"/vela/v0/people/1", "/vela/v0/people/1/titles", "/vela/v0/collections/1", "/vela/v0/live/guide", "/vela/v0/playlists/1/entries"},
			false: {"/vela/v0/events", "/vela/v0/search/updates", "/vela/v0/search/ai/1", "/vela/v0/images/x", "/vela/v0/live/stream", "/vela/v0/titles/1/watch",
				"/vela/v0/sessions/1", "/vela/v0/playlists/import", "/vela/v0/playlists/import/1", "/vela/v0/capabilities"},
		},
		"silo": {
			true: {"/silo/api/v2/home/sections", "/silo/api/v2/search", "/silo/api/v2/catalog", "/silo/api/v2/catalog/items/1", "/silo/api/v2/catalog/people/1",
				"/silo/api/v2/catalog/series/1/seasons", "/silo/api/v2/collections/1/items"},
			false: {"/silo/api/v2/events/ws", "/silo/api/v2/images/1", "/silo/api/v2/stream/1", "/silo/api/v2/catalog/search/capabilities", "/silo/api/v2/playback/transcode/1/x"},
		},
		"jellyfin": {
			true: {"/UserViews", "/Items", "/Items/1", "/Users/2/Items/1", "/Users/2/Items/Latest", "/Search/Hints", "/Shows/1/Episodes", "/Persons/x", "/Genres", "/LiveTv/Channels",
				"/jellyfin/Items/1"},
			false: {"/Items/1/Images/Primary", "/Videos/1/stream", "/Sessions", "/System/Info", "/Users/2", "/Items/1/Download", "/socket"},
		},
	} {
		for want, list := range paths {
			for _, path := range list {
				if got := asksForPage(surface, httptest.NewRequest(http.MethodGet, path, nil)); got != want {
					t.Errorf("%s %s: somebody waits for it %t, want %t", surface, path, got, want)
				}
			}
		}
	}
}
