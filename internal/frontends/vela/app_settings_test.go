package vela

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/appprefs"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// fakeAppSettings keeps one document per viewer, as package app does.
type fakeAppSettings struct {
	docs map[int64]appprefs.Document
}

func (f *fakeAppSettings) AppSettings(_ context.Context, viewerID int64) (appprefs.Reply, error) {
	doc, ok := f.docs[viewerID]
	if !ok {
		doc = appprefs.Default()
	}
	return appprefs.Reply{Settings: doc, Stored: ok}, nil
}

func (f *fakeAppSettings) AppSettingsMany(context.Context, []int64) (map[int64]appprefs.Document, error) {
	return nil, nil
}

func (f *fakeAppSettings) SaveAppSettings(_ context.Context, viewerID int64, change json.RawMessage) (appprefs.Reply, error) {
	current, _ := f.AppSettings(context.Background(), viewerID)
	next, err := appprefs.Patch(current.Settings, change)
	if err != nil {
		return appprefs.Reply{}, err
	}
	f.docs[viewerID] = next
	return appprefs.Reply{Settings: next, Stored: true}, nil
}

func (f *fakeAppSettings) SaveFirstAppSettings(ctx context.Context, viewerID int64, settings json.RawMessage) (appprefs.Reply, error) {
	if doc, ok := f.docs[viewerID]; ok {
		return appprefs.Reply{Settings: doc, Stored: true}, nil
	}
	return f.SaveAppSettings(ctx, viewerID, settings)
}

func appSettingsRequest(t *testing.T, i *instance, method, body string) (*httptest.ResponseRecorder, appprefs.Reply) {
	t.Helper()
	// The body travels on the request itself, as from a real client: PUT is
	// not read by the idempotency layer, so nothing puts it in the context.
	r := httptest.NewRequest(method, "/vela/v0/app-settings", strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer token")
	r.Header.Set("X-Vela-Device-Id", "device")
	w := httptest.NewRecorder()
	i.appSettings(w, r)
	var reply appprefs.Reply
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil {
			t.Fatalf("reply %s: %v", w.Body.String(), err)
		}
	}
	return w, reply
}

func TestAppSettingsReadAndSave(t *testing.T) {
	settings := &fakeAppSettings{docs: map[int64]appprefs.Document{}}
	i := &instance{host: frontend.Host{Identity: identityFake{}, AppSettings: settings}}

	w, reply := appSettingsRequest(t, i, http.MethodGet, "")
	if w.Code != http.StatusOK || reply.Stored || reply.Settings != appprefs.Default() {
		t.Fatalf("first read = %d %+v", w.Code, reply)
	}
	w, reply = appSettingsRequest(t, i, http.MethodPut, `{"idempotencyKey":"k1","settings":{"skipIntro":"automatic","stillWatching":5}}`)
	if w.Code != http.StatusOK || !reply.Stored || reply.Settings.SkipIntro != "automatic" || reply.Settings.StillWatching != 5 {
		t.Fatalf("save = %d %s", w.Code, w.Body.String())
	}
	if saved := settings.docs[1]; saved.SkipIntro != "automatic" || saved.SkipCredits != "button" {
		t.Fatalf("stored for viewer 1 = %+v", saved)
	}
	w, reply = appSettingsRequest(t, i, http.MethodGet, "")
	if w.Code != http.StatusOK || !reply.Stored || reply.Settings.SkipIntro != "automatic" {
		t.Fatalf("read back = %d %+v", w.Code, reply)
	}
}

// A device sends what it had, asking to keep it only if it is the first.
func TestAppSettingsFirstUpload(t *testing.T) {
	const upload = `{"settings":{"autoplayNext":true,"skipIntro":"automatic"},"firstUpload":true}`
	settings := &fakeAppSettings{docs: map[int64]appprefs.Document{}}
	i := &instance{host: frontend.Host{Identity: identityFake{}, AppSettings: settings}}
	if w, reply := appSettingsRequest(t, i, http.MethodPut, upload); w.Code != http.StatusOK || !reply.Stored || reply.Settings.SkipIntro != "automatic" {
		t.Fatalf("the first upload = %d %s", w.Code, w.Body)
	}
	owner := appprefs.Default()
	owner.AutoplayNext, owner.SkipIntro = false, "off"
	settings.docs[1] = owner
	if w, reply := appSettingsRequest(t, i, http.MethodPut, upload); w.Code != http.StatusOK || !reply.Stored || reply.Settings != owner || settings.docs[1] != owner {
		t.Fatalf("an upload after the owner's change = %d %s, stored %+v", w.Code, w.Body, settings.docs[1])
	}
	// Without the mark it is an ordinary change.
	if _, reply := appSettingsRequest(t, i, http.MethodPut, `{"settings":{"skipIntro":"button"}}`); reply.Settings.SkipIntro != "button" || reply.Settings.AutoplayNext {
		t.Fatalf("a later change = %+v", reply)
	}
}

func TestAppSettingsRefusesBadChanges(t *testing.T) {
	settings := &fakeAppSettings{docs: map[int64]appprefs.Document{}}
	i := &instance{host: frontend.Host{Identity: identityFake{}, AppSettings: settings}}
	for _, body := range []string{
		`{"idempotencyKey":"k1"}`,
		`{"idempotencyKey":"k2","settings":[]}`,
		`{"idempotencyKey":"k3","settings":{"skipIntro":"sometimes"}}`,
		`{"idempotencyKey":"k4","settings":{"streamingQualityWifi":"720p"}}`,
	} {
		if w, _ := appSettingsRequest(t, i, http.MethodPut, body); w.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", body, w.Code)
		}
	}
	if len(settings.docs) != 0 {
		t.Fatalf("a refused change was stored: %+v", settings.docs)
	}
	w, _ := appSettingsRequest(t, i, http.MethodPut, `{"idempotencyKey":"k5","settings":{"skipIntro":"sometimes"}}`)
	if !strings.Contains(w.Body.String(), "Skip intro") {
		t.Fatalf("the refusal must say why: %s", w.Body.String())
	}
}

func TestAppSettingsMissingOnOlderHosts(t *testing.T) {
	i := &instance{host: frontend.Host{Identity: identityFake{}}}
	if w, _ := appSettingsRequest(t, i, http.MethodGet, ""); w.Code != http.StatusNotFound {
		t.Fatalf("status %d, want 404 so Vela keeps settings per device", w.Code)
	}
	r := httptest.NewRequest(http.MethodGet, "/vela/v0/app-settings", nil)
	w := httptest.NewRecorder()
	i.appSettings(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("signed-out status %d, want 401", w.Code)
	}
}
