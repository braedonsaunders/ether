package admin_test

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/contactinfo"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestOwnerContactIsPublicAndOnlyContact(t *testing.T) {
	cfg := newStore(t, func(c *config.Config) {
		seededConfig(c)
		c.SetupComplete = true
		c.Server.FriendlyName = "Private Name"
		c.Server.Contact = config.OwnerContact{
			Email: "owner@example.com", Telegram: "@owner_tg",
			OtherURL: "https://example.com/help", OtherLabel: "Help",
			Note: "Message me if something doesn't play",
			// A hand-edited value that does not validate is never served.
			Discord: "javascript:alert(1)",
		}
	})
	h := admin.NewHandler(admin.Deps{Config: cfg, IsOwnerToken: storedOwner(cfg)})
	r := req(http.MethodGet, "/ether/api/me/owner-contact", "")
	r.RemoteAddr = "203.0.113.9:4000" // outside the home network, no token
	rec := serve(h, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("public contact: %d %s", rec.Code, rec.Body)
	}
	var top map[string]json.RawMessage
	decode(t, rec, &top)
	if len(top) != 1 || top["contact"] == nil {
		t.Fatalf("response carries more than the contact: %s", rec.Body)
	}
	var contact map[string]string
	if err := json.Unmarshal(top["contact"], &contact); err != nil {
		t.Fatal(err)
	}
	var keys []string
	for k := range contact {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if got := strings.Join(keys, ","); got != "email,note,otherLabel,otherUrl,telegram" {
		t.Fatalf("contact keys = %s (%s)", got, rec.Body)
	}
	if contact["email"] != "owner@example.com" || contact["otherUrl"] != "https://example.com/help" {
		t.Fatalf("contact = %v", contact)
	}
	for _, leak := range []string{"Private Name", ownerToken, "pw-one", "javascript"} {
		if strings.Contains(rec.Body.String(), leak) {
			t.Fatalf("public contact leaks %q: %s", leak, rec.Body)
		}
	}

	empty := admin.NewHandler(admin.Deps{Config: newStore(t, nil)})
	rec = serve(empty, req(http.MethodGet, "/ether/api/me/owner-contact", ""))
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"contact":{}}` {
		t.Fatalf("empty contact: %d %s", rec.Code, rec.Body)
	}
}

func TestViewerContactInfoIsolation(t *testing.T) {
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
	aliceID, err := local.CreateViewer(ctx, "alice", "password-1234")
	if err != nil {
		t.Fatal(err)
	}
	bobID, err := local.CreateViewer(ctx, "bob", "password-1234")
	if err != nil {
		t.Fatal(err)
	}
	if err = users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	grants, _ := identity.NewGrants(db, users, time.Hour, nil)
	owner, _ := grants.Issue(ctx, ownerID, nil, "owner", core.Device{})
	alice, _ := grants.Issue(ctx, aliceID, nil, "viewer-portal", core.Device{})
	bob, _ := grants.Issue(ctx, bobID, nil, "viewer-portal", core.Device{})
	contacts := &contactinfo.Store{DB: db}
	h := admin.NewHandler(admin.Deps{
		Config: newStore(t, nil), IdentityGrants: grants, ActiveViewer: users.ActiveUser, ViewerContacts: contacts,
	})
	do := func(method, path, token, body string) (int, string) {
		r := req(method, path, body)
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		rec := serve(h, r)
		return rec.Code, rec.Body.String()
	}
	idPath := func(id int64) string { return "/ether/api/viewers/" + itoa(id) + "/contact-info" }

	const aliceBody = `{"email":"alice@example.com","discord":"","whatsapp":"","telegram":"@alice_tg","note":"Evenings only"}`
	if code, body := do("PUT", "/ether/api/me/contact-info", alice, aliceBody); code != 200 || !strings.Contains(body, "alice@example.com") {
		t.Fatalf("alice saves: %d %s", code, body)
	}
	if code, body := do("GET", "/ether/api/me/contact-info", alice, ""); code != 200 || !strings.Contains(body, "@alice_tg") {
		t.Fatalf("alice reads: %d %s", code, body)
	}
	// Bob's portal only ever answers with Bob's own details.
	if code, body := do("GET", "/ether/api/me/contact-info", bob, ""); code != 200 || strings.Contains(body, "alice") {
		t.Fatalf("bob reads alice: %d %s", code, body)
	}
	if code, _ := do("GET", idPath(aliceID), bob, ""); code == 200 {
		t.Fatal("bob's portal token reached the owner route")
	}
	if code, _ := do("PUT", idPath(aliceID), bob, `{"email":"bob@example.com"}`); code == 200 {
		t.Fatal("bob's portal token edited alice")
	}
	if code, _ := do("GET", "/ether/api/me/contact-info", owner, ""); code != http.StatusUnauthorized {
		t.Fatal("owner token used as a portal token", code)
	}
	if code, _ := do("GET", "/ether/api/me/contact-info", "", ""); code != http.StatusUnauthorized {
		t.Fatal("anonymous read", code)
	}
	// The owner sees and edits each viewer's details.
	if code, body := do("GET", idPath(aliceID), owner, ""); code != 200 || !strings.Contains(body, "alice@example.com") {
		t.Fatalf("owner reads alice: %d %s", code, body)
	}
	if code, body := do("PUT", idPath(bobID), owner, `{"email":"","discord":"bob.d","whatsapp":"","telegram":"","note":""}`); code != 200 || !strings.Contains(body, "bob.d") {
		t.Fatalf("owner edits bob: %d %s", code, body)
	}
	if code, body := do("GET", "/ether/api/me/contact-info", bob, ""); code != 200 || !strings.Contains(body, "bob.d") || strings.Contains(body, "alice") {
		t.Fatalf("bob after owner edit: %d %s", code, body)
	}
	if code, _ := do("GET", "/ether/api/viewers/999/contact-info", owner, ""); code != http.StatusNotFound {
		t.Fatal("unknown viewer", code)
	}
	// Invalid details are refused with the field named.
	code, body := do("PUT", "/ether/api/me/contact-info", alice, `{"email":"nope","discord":"","whatsapp":"","telegram":"","note":""}`)
	if code != http.StatusBadRequest || !strings.Contains(body, `"field":"email"`) {
		t.Fatalf("invalid email: %d %s", code, body)
	}
	if got, _ := contacts.Get(ctx, aliceID); got.Email != "alice@example.com" {
		t.Fatalf("invalid save changed stored details: %+v", got)
	}
	r := req("PUT", "/ether/api/me/contact-info", aliceBody)
	r.Header.Set("Authorization", "Bearer "+alice)
	r.Header.Del("X-Ether-Request")
	if rec := serve(h, r); rec.Code != http.StatusForbidden {
		t.Fatal("portal accepted a missing CSRF header", rec.Code)
	}
}
