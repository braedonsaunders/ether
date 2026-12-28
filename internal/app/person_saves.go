package app

import (
	"net/http"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

// appSaves lets what somebody enters in an app wait for the database as long as in the console:
// a sign-in, another profile, settings, a playlist. An update can hold its only writer for half a
// minute, and a second try would wait as long. Positions, marks and lists don't come here: they
// are kept in memory meanwhile (state.State). A Play waits for nothing of ours.
func appSaves(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead && entersSomething(r.URL.Path) {
			r = r.WithContext(store.WithPersonSave(r.Context()))
		}
		next.ServeHTTP(w, r)
	})
}

func entersSomething(path string) bool {
	return slices.ContainsFunc(strings.Split(strings.ToLower(path), "/"), func(part string) bool {
		switch part {
		case "auth", "authenticatebyname", "authenticatewithquickconnect", "authenticate", "quickconnect", "password",
			"profiles", "playlists", "displaypreferences", "configuration", "policy", "settings", "setting", "overrides",
			"recordings", "recording-rules", "subscriptions", "seriestimers", "timers":
			return true
		}
		return false
	})
}
