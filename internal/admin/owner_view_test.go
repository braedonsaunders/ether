package admin_test

import (
	"context"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestOwnerOpensViewerPage(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	users, err := auth.New(ctx, db, auth.Options{})
	if err != nil {
		t.Fatal(err)
	}
	local, _ := identity.NewLocal(db)
	ownerID, err := local.CreateOwner(ctx, "owner", "password-1234")
	if err != nil {
		t.Fatal(err)
	}
	viewerID, err := local.CreateViewer(ctx, "viewer", "password-1234")
	if err != nil {
		t.Fatal(err)
	}
	if err = users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	grants, _ := identity.NewGrants(db, users, time.Hour, nil)
	owner, _ := grants.Issue(ctx, ownerID, nil, "owner", core.Device{})
	portal, _ := grants.Issue(ctx, viewerID, nil, "viewer-portal", core.Device{})
	h := admin.NewHandler(admin.Deps{Config: newStore(t, nil), IdentityGrants: grants, ActiveViewer: users.ActiveUser})
	path := func(id int64) string { return "/ether/api/viewers/" + strconv.FormatInt(id, 10) + "/me-session" }
	do := func(method, target, token, body string) (int, map[string]any) {
		r := req(method, target, body)
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		res := serve(h, r)
		var out map[string]any
		if res.Body.Len() > 0 {
			decode(t, res, &out)
		}
		return res.Code, out
	}

	if code, _ := do("POST", path(viewerID), portal, "{}"); code == 200 {
		t.Fatal("a viewer page session opened another viewer page")
	}
	if code, _ := do("POST", path(viewerID), "", "{}"); code == 200 {
		t.Fatal("tokenless request opened a viewer page")
	}
	if code, _ := do("POST", path(ownerID), owner, "{}"); code != http.StatusBadRequest {
		t.Fatal("owner's own id", code)
	}
	if code, _ := do("POST", path(999), owner, "{}"); code != http.StatusNotFound {
		t.Fatal("unknown viewer", code)
	}
	code, body := do("POST", path(viewerID), owner, "{}")
	token, _ := body["token"].(string)
	if code != 200 || token == "" || body["name"] != "viewer" {
		t.Fatal(code, body)
	}
	code, me := do("GET", "/ether/api/me", token, "")
	if code != 200 || me["id"] != float64(viewerID) || me["isOwner"] != nil {
		t.Fatal("viewer page session", code, me)
	}
	if code, _ := do("POST", path(viewerID), token, "{}"); code == 200 {
		t.Fatal("viewer page session reached the console")
	}
	if code, _ := do("DELETE", path(viewerID), owner, `{"token":"`+portal+`"}`); code != 200 {
		t.Fatal("close with a foreign token", code)
	}
	if code, _ := do("GET", "/ether/api/me", portal, ""); code != 200 {
		t.Fatal("closing revoked the viewer's own session", code)
	}
	if code, _ := do("DELETE", path(viewerID), owner, `{"token":"`+token+`"}`); code != 200 {
		t.Fatal("close", code)
	}
	if code, _ := do("GET", "/ether/api/me", token, ""); code != http.StatusUnauthorized {
		t.Fatal("closed session still works", code)
	}
}
