package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/availability"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/plextv"
)

// Feeds that the household begins to watch have Keep's leader look at once, for until
// then nothing may have been due. When it stops nobody is told.
func TestWatchingFeedsWakesKeep(t *testing.T) {
	a := setupTestApp(t, true)
	av, err := availability.New(availability.Deps{DB: a.db, Config: a.cfg.Read, Feeds: &pageFeed{}, Catalog: a.catalog, Validator: a.resolver, Logger: quietLog()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(av.Close)
	woken := 0
	set := func(on bool, wakes int) {
		t.Helper()
		if err := a.cfg.Update(func(c *config.Config) error { c.Availability.Monitor = on; return nil }); err != nil {
			t.Fatal(err)
		}
		if a.availability.WatchesFeeds() != on || woken != wakes {
			t.Errorf("watched %t: woken %d times, want %d", on, woken, wakes)
		}
	}
	a.availability = av
	set(false, 0)
	defer a.keepRunner.Store.OnChange(func(context.Context) { woken++ })()
	set(true, 1)
	set(true, 1)
	set(false, 1)
	set(true, 2)
}

// Keep is off until the owner switches it on in the settings, for the API and
// the leader alike and without a restart. A settings document of an older
// console, which does not know the switch, leaves it as it is.
func TestKeepSwitch(t *testing.T) {
	a := setupTestApp(t, true)
	if err := a.users.SetOwner(t.Context(), plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	request := func(method, path, body string, status int) map[string]any {
		t.Helper()
		req := httptest.NewRequest(method, "/ether/api"+path, strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:1000"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Ether-Admin-Token", "test-owner")
		req.Header.Set("X-Ether-Request", "1")
		rec := httptest.NewRecorder()
		a.Handler().ServeHTTP(rec, req)
		out := map[string]any{}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != status {
			t.Fatalf("%s %s: %d %s, want %d", method, path, rec.Code, rec.Body, status)
		}
		return out
	}
	woken := 0
	defer a.keepRunner.Store.OnChange(func(context.Context) { woken++ })()
	expect := func(when string, on bool, wakes int) {
		t.Helper()
		if a.keepRunner.Enabled() != on || a.keptService().On() != on || request(http.MethodGet, "/kept", "", 200)["enabled"] != on {
			t.Fatalf("%s: the leader %t, the API %t, want %t", when, a.keepRunner.Enabled(), a.keptService().On(), on)
		}
		if missing := request(http.MethodGet, "/kept-lists", "", 200)["missing"].([]any); slices.Contains(missing, any("keep")) == on {
			t.Fatalf("%s: missing for lists: %v", when, missing)
		}
		if woken != wakes {
			t.Fatalf("%s: the leader was woken %d times, want %d", when, woken, wakes)
		}
	}
	expect("new server", false, 0)
	const film = "/kept/424242"
	refused, _ := request(http.MethodPut, film, "", http.StatusConflict)["error"].(map[string]any)
	if refused["code"] != "keep_off" {
		t.Fatal(refused)
	}

	request(http.MethodPut, "/config/keep", `{"enabled":true}`, 200)
	expect("switched on", true, 1)
	request(http.MethodPut, "/config/keep", `{"enabled":true}`, 200)
	expect("saved again", true, 1)
	doc := request(http.MethodGet, "/config", "", 200)["config"].(map[string]any)
	if doc["keep"] == nil {
		t.Fatal("the settings do not show the switch")
	}
	delete(doc, "keep")
	older, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	request(http.MethodPut, "/config", string(older), 200)
	expect("saved by an older console", true, 1)

	// Held items stay protected when Keep is switched off.
	if _, err := a.keepRunner.Store.Add(t.Context(), keep.Keep{TitleKey: core.MovieKey(5)}, keep.Reason{Reason: "owner", Source: "1"}); err != nil {
		t.Fatal(err)
	}
	woken = 0
	request(http.MethodPut, "/config/keep", `{"enabled":false}`, 200)
	expect("switched off", false, 1)
	if keeps := request(http.MethodGet, "/kept", "", 200)["keeps"].([]any); len(keeps) != 1 {
		t.Fatalf("%d titles are listed, want 1", len(keeps))
	}
	if !a.debrid.KeepProtectionInstalled() {
		t.Fatal("no protection while off")
	}
}
