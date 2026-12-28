package app

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

func TestWhatWaitsForTheDatabaseInAnApp(t *testing.T) {
	for want, requests := range map[bool][][2]string{
		true: {{"POST", "/vela/v0/auth/sign-in"}, {"POST", "/vela/v0/profiles/switch"}, {"POST", "/vela/v0/playlists"}, {"PUT", "/silo/api/v2/settings/values/x"},
			{"POST", "/Users/AuthenticateByName"}, {"POST", "/Playlists/1/Items"}, {"POST", "/DisplayPreferences/usersettings"}, {"PUT", "/playlists/1/items"}},
		false: {{"GET", "/playlists/1/items"}, {"POST", "/vela/v0/playback"}, {"POST", "/vela/v0/titles/1/watch"}, {"POST", "/Sessions/Playing/Progress"}, {"PUT", "/:/rate"}},
	} {
		for _, request := range requests {
			waits := false
			appSaves(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { waits = store.PersonSaves(r.Context()) })).
				ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(request[0], request[1], nil))
			if waits != want {
				t.Errorf("%s %s waits for the database as long as it takes: %t, want %t", request[0], request[1], waits, want)
			}
		}
	}
}
