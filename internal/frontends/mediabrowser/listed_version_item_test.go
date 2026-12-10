package mediabrowser

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
)

// listedOnlyHandles knows one listed version id of item 5: it resolves only
// through ResolveListed with the title named, like a configured version slot
// a list row showed but nothing has played yet.
type listedOnlyHandles struct {
	handle  string
	release string
}

func (h *listedOnlyHandles) Issue(_ context.Context, _ frontend.VersionScope, item frontend.RatingKey, release string) (string, error) {
	if item != 5 || release != h.release {
		return "", frontend.ErrNotFound
	}
	return h.handle, nil
}
func (h *listedOnlyHandles) Resolve(context.Context, frontend.VersionScope, string) (frontend.VersionTarget, error) {
	return frontend.VersionTarget{}, frontend.ErrNotFound
}
func (h *listedOnlyHandles) MatchSession(context.Context, frontend.VersionScope, string, string) error {
	return frontend.ErrNotFound
}
func (h *listedOnlyHandles) ListedHandle(frontend.VersionScope, frontend.RatingKey, string) string {
	return h.handle
}
func (h *listedOnlyHandles) ResolveListed(_ context.Context, scope frontend.VersionScope, item frontend.RatingKey, handle string) (frontend.VersionTarget, error) {
	if item != 5 || handle != h.handle || scope.Device.ID != "tv" {
		return frontend.VersionTarget{}, frontend.ErrNotFound
	}
	return frontend.VersionTarget{Item: item, Release: h.release}, nil
}

// Jellyfin Web opens a picked version as /Items/{mediaSourceId} before it
// plays. A listed version id the viewer's device was shown resolves to its
// title; one it was not shown stays unknown.
func TestListedVersionOpensAsItem(t *testing.T) {
	inst, handles, get := mountListedVersionItem(t)
	if w := get("tv"); w.Code != 404 {
		t.Fatalf("unshown listed id: %d %s", w.Code, w.Body.String())
	}
	inst.listed.remember(frontend.VersionScope{Viewer: &frontend.Viewer{ID: 1}, Device: frontend.Device{ID: "tv"}}, handles.handle, 5)
	w := get("tv")
	var dto map[string]any
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &dto) != nil {
		t.Fatalf("shown listed id: %d %s", w.Code, w.Body.String())
	}
	if dto["Id"] != handles.handle {
		t.Fatalf("Id = %v, want the version id", dto["Id"])
	}
	// Another device was not shown the id: it stays unknown there.
	if w := get("phone"); w.Code != 404 {
		t.Fatalf("other device: %d", w.Code)
	}
}

// The item page names a version through detailVersionHandle; the id it shows
// opens as an item on that device afterwards.
func TestDetailVersionOpensAsItem(t *testing.T) {
	inst, handles, get := mountListedVersionItem(t)
	r := httptest.NewRequest("GET", "/Items/x", nil)
	scope := frontend.VersionScope{Viewer: &frontend.Viewer{ID: 1}, Device: frontend.Device{ID: "tv"}, Protocol: "jellyfin"}
	if got := inst.detailVersionHandle(r, scope, 5, handles.release); got != handles.handle {
		t.Fatalf("handle = %q", got)
	}
	if w := get("tv"); w.Code != 200 {
		t.Fatalf("detail id: %d %s", w.Code, w.Body.String())
	}
}

func mountListedVersionItem(t *testing.T) (*instance, *listedOnlyHandles, func(string) *httptest.ResponseRecorder) {
	t.Helper()
	viewer := &frontend.Viewer{ID: 1}
	identity := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }}
	experience := frontendtest.Experience{ItemFunc: func(_ context.Context, req frontend.ItemRequest) (frontend.ItemDetail, error) {
		if req.Key != 5 {
			return frontend.ItemDetail{}, frontend.ErrNotFound
		}
		return frontend.ItemDetail{Title: frontend.Title{Key: 5, Type: "movie", Title: "Film"}}, nil
	}}
	handles := &listedOnlyHandles{handle: "e7781e35-adfc-4044-b173-36d470013e9c", release: "slot-2"}
	inst, err := (Jellyfin{MachineID: "test"}).Mount(context.Background(), frontend.Host{Identity: identity, Experience: experience, Capabilities: frontendtest.Capabilities{}, VersionHandles: handles})
	if err != nil {
		t.Fatal(err)
	}
	get := func(device string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "/Items/"+handles.handle, nil)
		r.Header.Set("Authorization", `MediaBrowser Token="grant", DeviceId="`+device+`"`)
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		return w
	}
	return inst.(*instance), handles, get
}
