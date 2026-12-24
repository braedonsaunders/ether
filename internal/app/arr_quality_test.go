package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/admins"
	"github.com/braedonsaunders/ether/internal/config"
)

// The profiles of a connection are read with its key and saved. Whatever the
// server answers, the key stays out of answers and logs.
func TestImportProfilesFromArrConnection(t *testing.T) {
	const key = "0123456789abcdef-secret"
	mode := ""
	arr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != key {
			t.Error("request without the key")
		}
		switch mode {
		case "denied":
			w.WriteHeader(http.StatusUnauthorized)
			return
		case "failing":
			http.Error(w, key, http.StatusInternalServerError)
			return
		case "moved":
			http.Redirect(w, r, "/login?apikey="+key, http.StatusFound)
			return
		case "malformed":
			_, _ = fmt.Fprintf(w, `[{"id":%q}`, key)
			return
		case "other shape":
			_, _ = fmt.Fprintf(w, `[{"id":%q}]`, key)
			return
		}
		switch r.URL.Path {
		case "/tv/api/v3/qualityprofile":
			_, _ = fmt.Fprint(w, `[{"id":2,"name":"Series","upgradeAllowed":true,"cutoff":20,"items":[
				{"quality":{"id":3,"name":"WEBDL-1080p","source":"web","resolution":1080},"items":[],"allowed":true},
				{"quality":{"id":20,"name":"Bluray-1080p Remux","source":"blurayRaw","resolution":1080},"items":[],"allowed":true}],
				"minFormatScore":0,"cutoffFormatScore":0,"minUpgradeFormatScore":1,"formatItems":[{"format":1,"name":"Pack","score":10},{"format":2,"name":"Arabic","score":5}]}]`)
		case "/tv/api/v3/customformat":
			_, _ = fmt.Fprint(w, `[{"id":1,"name":"Pack","specifications":[{"name":"Pack","implementation":"ReleaseTypeSpecification","negate":false,"required":true,"fields":[{"order":0,"name":"value","value":3,"type":"select"}]}]},
				{"id":2,"name":"Arabic","specifications":[{"name":"Arabic","implementation":"LanguageSpecification","negate":false,"required":true,"fields":[{"order":0,"name":"value","value":26,"type":"select"},{"order":1,"name":"exceptLanguage","value":false,"type":"checkbox"}]}]}]`)
		case "/api/v3/qualityprofile":
			_, _ = fmt.Fprint(w, `[{"id":6,"name":"Evening","upgradeAllowed":true,"cutoff":1002,"items":[
				{"quality":{"id":1,"name":"SDTV","source":"tv","resolution":480,"modifier":"none"},"items":[],"allowed":false},
				{"name":"WEB 1080p","items":[{"quality":{"id":15,"name":"WEBRip-1080p"},"items":[],"allowed":true},{"quality":{"id":3,"name":"WEBDL-1080p"},"items":[],"allowed":true}],"allowed":true,"id":1002}],
				"minFormatScore":0,"cutoffFormatScore":100,"minUpgradeFormatScore":1,"formatItems":[{"format":2,"name":"Codec","score":25}],"language":{"id":-2,"name":"Original"}}]`)
		case "/api/v3/customformat":
			_, _ = fmt.Fprint(w, `[{"id":2,"name":"Codec","includeCustomFormatWhenRenaming":false,"specifications":[{"name":"x265","implementation":"ReleaseTitleSpecification","negate":false,"required":true,"fields":[{"order":0,"name":"value","value":"x265","type":"textbox"}]}]}]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer arr.Close()
	var logs bytes.Buffer
	a := setupTestAppOwnerWith(t, Options{Logger: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))})
	if err := a.cfg.Update(func(c *config.Config) error {
		c.ArrIntegrations = []config.ArrIntegration{
			{ID: "films", Kind: "radarr", Name: "Films", URL: arr.URL, APIKey: key},
			{ID: "shows", Kind: "sonarr", Name: "Shows", URL: arr.URL + "/tv", APIKey: key},
			{ID: "off", Kind: "sonarr", Name: "Off", URL: arr.URL, APIKey: key, Disabled: true},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	const base = "/api/releases/arr"
	do := func(method, path, body string, code int, want string) {
		t.Helper()
		w := doAdminAPI(t, a, method, base+path, body)
		if w.Code != code || !strings.Contains(w.Body.String(), want) {
			t.Errorf("%s %s (%s): %d %s, want %d %q", method, path, mode, w.Code, w.Body, code, want)
		}
		if strings.Contains(w.Body.String(), key) {
			t.Errorf("%s %s (%s) shows the key", method, path, mode)
		}
	}
	do("GET", "", "", 200, `{"items":[{"id":"films","app":"radarr","name":"Films"},{"id":"shows","app":"sonarr","name":"Shows"}]}`)
	do("GET", "/off/profiles", "", 404, "")
	for m, want := range map[string]string{
		"denied": "Radarr didn't accept that API key", "failing": "Radarr returned HTTP 500", "moved": "Radarr returned HTTP 302",
		"malformed": "Radarr returned an invalid response", "other shape": "Radarr returned an invalid response",
	} {
		mode = m
		do("GET", "/films/profiles", "", 502, want)
	}
	mode = ""
	do("GET", "/films/profiles", "", 200, `"name":"Evening"`)
	do("POST", "/films/preview", `{"profiles":["6"]}`, 200, `"status":"add"`)
	do("POST", "/films/import", `{"profiles":[{"id":"6","name":"From films"}]}`, 200, `"formatsAdded":1`)
	profiles := a.cfg.Get().Quality.Profiles
	saved := profiles[len(profiles)-1]
	if saved.Name != "From films" || saved.Upgrade == nil || saved.Upgrade.UntilQuality != "webdl-1080" || saved.Import != nil {
		raw, _ := json.Marshal(saved)
		t.Errorf("saved %s", raw)
	}
	do("GET", "/shows/profiles", "", 200, `"name":"Series"`)
	do("POST", "/shows/preview", `{"profiles":["2"]}`, 200, "Uses Sonarr's release type, which Ether doesn't match")
	do("POST", "/shows/import", `{"profiles":[{"id":"2"}]}`, 200, `{"formatsAdded":1,"names":["Series"]}`)
	cfg := a.cfg.Get()
	saved = cfg.Quality.Profiles[len(cfg.Quality.Profiles)-1]
	format := cfg.Resolver.CustomFormats[len(cfg.Resolver.CustomFormats)-1]
	if saved.Upgrade.UntilQuality != "remux-1080" || format.App != "sonarr" || string(format.Specifications[0].Fields["value"]) != "31" {
		t.Errorf("saved until %q with %+v", saved.Upgrade.UntilQuality, format)
	}
	arr.Close()
	do("GET", "/films/profiles", "", 502, "Couldn't reach Radarr at that address")
	if strings.Contains(logs.String(), key) {
		t.Error("the log has the key")
	}

	// The connections themselves are the owner's alone.
	found := 0
	for _, route := range a.adminRoutes.Routes() {
		if strings.HasPrefix(route.Pattern, "/api/releases/arr") {
			found++
			if (admins.Role{FullAccess: true}).Allows(route.Method, route.Pattern) {
				t.Errorf("%s %s admits a delegated administrator", route.Method, route.Pattern)
			}
		}
	}
	if found < 4 {
		t.Errorf("%d routes registered", found)
	}
}
