package silo

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
)

type householdTestIdentity struct {
	frontendtest.Identity
	viewers map[int64]*frontend.Viewer
	group   []int64
	pins    map[int64]string
}

func (h householdTestIdentity) HouseholdMembers(_ context.Context, viewer int64) ([]frontend.Profile, error) {
	in := false
	for _, id := range h.group {
		in = in || id == viewer
	}
	if !in {
		return []frontend.Profile{{ID: viewer}}, nil
	}
	out := []frontend.Profile{}
	for _, id := range h.group {
		_, pin := h.pins[id]
		out = append(out, frontend.Profile{ID: id, Name: h.viewers[id].Username, PINRequired: pin})
	}
	return out, nil
}

func (h householdTestIdentity) HouseholdViewer(_ context.Context, anchor, target int64) (*frontend.Viewer, error) {
	a, b := false, false
	for _, id := range h.group {
		a, b = a || id == anchor, b || id == target
	}
	if anchor != target && !(a && b) {
		return nil, core.ErrNotFound
	}
	return h.viewers[target], nil
}

func (h householdTestIdentity) CheckHouseholdPIN(_ context.Context, target int64, pin, _ string) error {
	want, ok := h.pins[target]
	switch {
	case !ok:
		return core.ErrLivePINSetup
	case pin != want:
		return core.ErrLivePINIncorrect
	}
	return nil
}

func TestHouseholdProfilesSwitchWithinViewerGroup(t *testing.T) {
	at := time.Unix(10000, 0)
	viewers := map[int64]*frontend.Viewer{
		1:  {ID: 1, Username: "owner", IsOwner: true, CreatedAt: at, UpdatedAt: at},
		11: {ID: 11, Username: "virginie", CreatedAt: at, UpdatedAt: at},
		12: {ID: 12, Username: "thomas", CreatedAt: at, UpdatedAt: at},
		20: {ID: 20, Username: "friend", CreatedAt: at, UpdatedAt: at},
	}
	ident := householdTestIdentity{
		Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewers[1], nil }},
		viewers:  viewers, group: []int64{1, 11, 12}, pins: map[int64]string{1: "4321"},
	}
	tracks := &testTracks{value: frontend.TrackPreferences{SubtitleMode: "off"}}
	exp := frontendtest.Experience{UserDataFunc: func(context.Context, *frontend.Viewer, []frontend.RatingKey) (map[frontend.RatingKey]frontend.WatchStatus, error) {
		return map[frontend.RatingKey]frontend.WatchStatus{}, nil
	}}
	inst, err := (Frontend{MachineID: "test"}).Mount(context.Background(), frontend.Host{Identity: ident, Preferences: profileTestSettings(map[string]json.RawMessage{}), TrackPreferences: tracks, Experience: exp})
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, path, body string, headers ...string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer grant")
		r.Header.Set("X-Silo-Device-Id", "tv")
		for k := 0; k+1 < len(headers); k += 2 {
			r.Header.Set(headers[k], headers[k+1])
		}
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		return w
	}
	w := call("GET", "/api/v2/profiles", "")
	var list struct {
		Items []struct {
			ID      string `json:"id"`
			Name    string `json:"name"`
			HasPIN  bool   `json:"has_pin"`
			Primary bool   `json:"is_primary"`
		} `json:"items"`
		Max int `json:"max_profiles"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || w.Code != 200 {
		t.Fatalf("profiles %d %s", w.Code, w.Body.String())
	}
	if len(list.Items) != 3 || list.Max != 3 || !list.Items[0].Primary || !list.Items[0].HasPIN || list.Items[1].Name != "virginie" || list.Items[1].HasPIN {
		t.Fatalf("household = %+v", list)
	}
	// A member without a PIN is used directly.
	if w := call("GET", "/api/v2/account/me", "", "X-Profile-Id", "11"); w.Code != 200 || !strings.Contains(w.Body.String(), `"username":"virginie"`) {
		t.Fatalf("as virginie %d %s", w.Code, w.Body.String())
	}
	// A viewer outside the group is refused.
	if w := call("GET", "/api/v2/account/me", "", "X-Profile-Id", "20"); w.Code != 401 {
		t.Fatalf("outsider %d %s", w.Code, w.Body.String())
	}
	// The anchor viewer's PIN-protected profile needs the proof from verify-pin.
	if w := call("POST", "/api/v2/profiles/1/verify-pin", `{"pin":"0000"}`); w.Code != 200 || !strings.Contains(w.Body.String(), `"valid":false`) {
		t.Fatalf("wrong pin %d %s", w.Code, w.Body.String())
	}
	if w := call("POST", "/api/v2/profiles/20/verify-pin", `{"pin":"0000"}`); w.Code != 404 {
		t.Fatalf("outsider pin %d %s", w.Code, w.Body.String())
	}
	ok := call("POST", "/api/v2/profiles/1/verify-pin", `{"pin":"4321"}`)
	var proof struct {
		Valid bool   `json:"valid"`
		Token string `json:"profile_token"`
	}
	if json.Unmarshal(ok.Body.Bytes(), &proof) != nil || !proof.Valid || proof.Token == "" {
		t.Fatalf("pin %d %s", ok.Code, ok.Body.String())
	}
	ident.Identity.ResolveFunc = func(context.Context, string) (*frontend.Viewer, error) { return viewers[11], nil }
	inst, err = (Frontend{MachineID: "test"}).Mount(context.Background(), frontend.Host{Identity: ident, Preferences: profileTestSettings(map[string]json.RawMessage{}), TrackPreferences: tracks, Experience: exp})
	if err != nil {
		t.Fatal(err)
	}
	if w := call("GET", "/api/v2/account/me", "", "X-Profile-Id", "1"); w.Code != 401 {
		t.Fatalf("owner without pin %d %s", w.Code, w.Body.String())
	}
	if w := call("POST", "/api/v2/profiles/1/verify-pin", `{"pin":"4321"}`); w.Code != 200 {
		t.Fatalf("pin from virginie %d", w.Code)
	} else {
		var p struct {
			Token string `json:"profile_token"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &p)
		if me := call("GET", "/api/v2/account/me", "", "X-Profile-Id", "1", "X-Profile-Token", p.Token); me.Code != 200 || !strings.Contains(me.Body.String(), `"username":"owner"`) {
			t.Fatalf("owner with proof %d %s", me.Code, me.Body.String())
		}
	}
	if w := call("GET", "/api/v2/account/me", "", "X-Profile-Id", "1", "X-Profile-Token", proof.Token); w.Code != 401 {
		t.Fatalf("proof from another anchor %d", w.Code)
	}
}
