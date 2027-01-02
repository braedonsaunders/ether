package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontends/mediabrowser"
	"github.com/braedonsaunders/ether/internal/identity"
)

// A language saved in Jellyfin or Emby stays selected there and becomes the
// viewer's audio language in every app.
func TestAudioLanguageSavedInJellyfinAndEmby(t *testing.T) {
	a := setupTestApp(t, true)
	ctx := context.Background()
	local, err := identity.NewLocal(a.db)
	if err != nil {
		t.Fatal(err)
	}
	id, err := local.CreateViewer(ctx, "ada", "password-1234")
	if err != nil {
		t.Fatal(err)
	}
	if err = a.users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	host := frontend.Host{
		Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) {
			return &frontend.Viewer{ID: id, Username: "ada"}, nil
		}},
		Preferences:      surfacePreferences{Preferences: identity.NewPreferences(a.db, "jellyfin"), app: a},
		TrackPreferences: surfaceTrackPreferences{app: a},
		Experience: frontendtest.Experience{ViewsFunc: func(context.Context, *frontend.Viewer) ([]frontend.View, error) {
			return []frontend.View{{ID: "1", Name: "Movies"}}, nil
		}},
		Sessions: frontendtest.Sessions{},
	}
	jellyfin, err := (mediabrowser.Jellyfin{MachineID: "test"}).Mount(ctx, host)
	if err != nil {
		t.Fatal(err)
	}
	emby, err := (mediabrowser.Emby{MachineID: "test"}).Mount(ctx, host)
	if err != nil {
		t.Fatal(err)
	}
	guid, err := ids.GUID(ids.User, id)
	if err != nil {
		t.Fatal(err)
	}
	call := func(inst frontend.Instance, method, path, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("X-Emby-Token", "grant")
		inst.Handler().ServeHTTP(w, r)
		return w
	}
	read := func(inst frontend.Instance) map[string]any {
		t.Helper()
		var user struct{ Configuration map[string]any }
		w := call(inst, http.MethodGet, "/Users/Me", "")
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &user) != nil {
			t.Fatalf("read %d %s", w.Code, w.Body.String())
		}
		return user.Configuration
	}
	save := func(inst frontend.Instance, change map[string]any) {
		t.Helper()
		// Clients post everything they read, with the change applied.
		config := read(inst)
		for key, value := range change {
			config[key] = value
		}
		body, _ := json.Marshal(config)
		if w := call(inst, http.MethodPost, "/Users/"+guid+"/Configuration", string(body)); w.Code != 204 {
			t.Fatalf("save %d %s", w.Code, w.Body.String())
		}
	}
	expect := func(step, shown string, original bool, languages ...string) {
		t.Helper()
		rules, err := a.trackprefs.GetRules(ctx, id)
		if err != nil || rules.PreferOriginal != original || !slices.Equal(rules.AudioLanguages, languages) {
			t.Fatalf("%s: stored %v original=%v %v, want %v", step, rules.AudioLanguages, rules.PreferOriginal, err, languages)
		}
		if got := read(jellyfin)["AudioLanguagePreference"]; got != shown {
			t.Fatalf("%s: Jellyfin shows %v, want %s", step, got, shown)
		}
	}

	save(jellyfin, map[string]any{"AudioLanguagePreference": "deu", "PlayDefaultAudioTrack": true})
	expect("Jellyfin saves German", "deu", false, "de")
	if got := read(emby)["AudioLanguagePreference"]; got != "deu" {
		t.Fatalf("Emby shows %v", got)
	}
	save(emby, map[string]any{"AudioLanguagePreference": "fra"})
	expect("Emby saves French", "fra", false, "fr")

	if err = a.trackprefs.SetAudioPreferences(ctx, id, []string{"pt-BR", "en"}); err != nil {
		t.Fatal(err)
	}
	save(jellyfin, map[string]any{"HidePlayedInLatest": false})
	expect("another setting keeps the list", "por", false, "pt-BR", "en")
	save(jellyfin, map[string]any{"AudioLanguagePreference": "OriginalLanguage"})
	expect("original language", "OriginalLanguage", true, "pt-BR", "en")

	if w := call(jellyfin, http.MethodPost, "/Users/"+guid+"/Configuration", `{"AudioLanguagePreference":"jpn"}`); w.Code != 204 {
		t.Fatalf("audio alone %d %s", w.Code, w.Body.String())
	}
	expect("audio alone", "jpn", false, "ja")
}
