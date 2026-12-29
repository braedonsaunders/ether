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

func TestWhatSomebodyPressedIsKnown(t *testing.T) {
	for want, requests := range map[bool][][2]string{
		true: {{"GET", "/:/timeline"}, {"POST", "/:/timeline"}, {"GET", "/:/scrobble"}, {"GET", "/:/unscrobble"}, {"GET", "/:/rate"}, {"GET", "/:/progress"}, {"PUT", "/:/rate"},
			{"POST", "/jellyfin/Sessions/Playing/Stopped"}, {"POST", "/Sessions/Playing/Progress"}, {"POST", "/UserPlayedItems/1"}, {"DELETE", "/UserFavoriteItems/1"},
			{"POST", "/vela/v0/sessions/1/observations"}, {"POST", "/vela/v0/sessions/1/commands"}, {"POST", "/vela/v0/titles/1/watch"},
			{"POST", "/api/v2/playback/1/progress"}, {"PUT", "/ether/api/users/7"}, {"PUT", "/:/prefs"}},
		false: {{"GET", "/library/sections/1/all"}, {"GET", "/Items"}, {"GET", "/:/prefs"}, {"GET", "/:/websockets/notifications"}, {"HEAD", "/Items"},
			{"POST", "/Items/1/PlaybackInfo"}, {"POST", "/vela/v0/playback"}, {"POST", "/api/v2/playback/start"}, {"GET", "/video/:/transcode/universal/decision"},
			{"POST", "/video/:/transcode/universal/decision"}, {"POST", "/ether/mcp"}, {"POST", "/Library/Refresh"}},
	} {
		for _, request := range requests {
			if got := savesSomething(request[0], request[1]); got != want {
				t.Errorf("%s %s says what somebody pressed: %t, want %t", request[0], request[1], got, want)
			}
		}
	}
}
