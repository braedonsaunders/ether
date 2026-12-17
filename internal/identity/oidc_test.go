package identity_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	_ "github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/store"
)

const issuer = "https://auth.example.com"

func oidcFixture(t *testing.T) (*sql.DB, *identity.Local, *identity.Grants) {
	t.Helper()
	ctx := context.Background()
	db := store.OpenTest(t)
	for _, q := range []string{
		`INSERT INTO auth_users(id,username,title,email,is_owner,active,origin,created_at,updated_at) VALUES(1,'owner','Owner','owner@example.com',1,1,'local',0,0)`,
		`INSERT INTO auth_users(id,username,title,email,is_owner,active,origin,created_at,updated_at) VALUES(2,'alice','Alice','Alice@Example.com',0,1,'local',0,0)`,
		`INSERT INTO auth_users(id,username,title,email,is_owner,active,origin,created_at,updated_at) VALUES(3,'viewer1','Viewer One','shared@example.com',0,1,'local',0,0)`,
		`INSERT INTO auth_users(id,username,title,email,is_owner,active,origin,created_at,updated_at) VALUES(4,'viewer2','Viewer Two','shared@example.com',0,1,'local',0,0)`,
		`INSERT INTO auth_users(id,username,title,email,is_owner,active,origin,created_at,updated_at) VALUES(5,'gone','Gone','gone@example.com',0,0,'local',0,0)`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	l, err := identity.NewLocal(db)
	if err != nil {
		t.Fatal(err)
	}
	g, err := identity.NewGrants(db, members{db}, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	return db, l, g
}

func sub(s string) string { return issuer + "|" + s }

func TestOIDCExplicitLinkSignsInAndConflictsAreRefused(t *testing.T) {
	ctx := context.Background()
	_, l, _ := oidcFixture(t)
	if _, err := l.OIDCViewer(ctx, sub("a")); !errors.Is(err, core.ErrUnauthorized) {
		t.Fatalf("unknown subject = %v, want ErrUnauthorized", err)
	}
	if err := l.LinkOIDC(ctx, 2, sub("a"), "alice"); err != nil {
		t.Fatal(err)
	}
	link, err := l.OIDCViewer(ctx, sub("a"))
	if err != nil || link.ViewerID != 2 || link.IdentityID == 0 || link.Auto {
		t.Fatalf("link = %+v, %v", link, err)
	}
	if err := l.LinkOIDC(ctx, 2, sub("a"), "alice renamed"); err != nil {
		t.Fatalf("relinking the same account: %v", err)
	}
	if err := l.LinkOIDC(ctx, 3, sub("a"), "viewer1"); !errors.Is(err, identity.ErrIdentityLinked) {
		t.Fatalf("linking someone else's account = %v, want ErrIdentityLinked", err)
	}
	if err := l.LinkOIDC(ctx, 5, sub("b"), "gone"); err == nil {
		t.Fatal("linked an inactive viewer")
	}
	// The owner can link their own account explicitly.
	if err := l.LinkOIDC(ctx, 1, sub("owner"), "owner"); err != nil {
		t.Fatal(err)
	}
	if link, err := l.OIDCViewer(ctx, sub("owner")); err != nil || link.ViewerID != 1 || link.Auto {
		t.Fatalf("owner link = %+v, %v", link, err)
	}
}

func TestOIDCAutoLinkByEmailNeverReachesTheOwnerOrAmbiguousViewers(t *testing.T) {
	ctx := context.Background()
	_, l, _ := oidcFixture(t)
	if _, err := l.AutoLinkOIDCEmail(ctx, issuer, "owner@example.com", sub("o"), "owner"); !errors.Is(err, identity.ErrNoMatch) {
		t.Fatalf("auto-link to the owner = %v, want ErrNoMatch", err)
	}
	if _, err := l.AutoLinkOIDCEmail(ctx, issuer, "shared@example.com", sub("s"), "shared"); !errors.Is(err, identity.ErrNoMatch) {
		t.Fatalf("ambiguous e-mail = %v, want ErrNoMatch", err)
	}
	if _, err := l.AutoLinkOIDCEmail(ctx, issuer, "gone@example.com", sub("g"), "gone"); !errors.Is(err, identity.ErrNoMatch) {
		t.Fatalf("inactive viewer = %v, want ErrNoMatch", err)
	}
	if _, err := l.AutoLinkOIDCEmail(ctx, issuer, "alice@example.com", "https://other.example.com|a", "alice"); !errors.Is(err, identity.ErrNoMatch) {
		t.Fatalf("subject from another issuer = %v, want ErrNoMatch", err)
	}
	id, err := l.AutoLinkOIDCEmail(ctx, issuer, "ALICE@example.com", sub("a"), "alice")
	if err != nil || id != 2 {
		t.Fatalf("auto-link = %d, %v", id, err)
	}
	link, err := l.OIDCViewer(ctx, sub("a"))
	if err != nil || link.ViewerID != 2 || !link.Auto {
		t.Fatalf("auto link = %+v, %v", link, err)
	}
	// A second account at the same issuer can't claim a viewer that is
	// already linked there.
	if _, err := l.AutoLinkOIDCEmail(ctx, issuer, "alice@example.com", sub("a2"), "alice"); !errors.Is(err, identity.ErrNoMatch) {
		t.Fatalf("second account = %v, want ErrNoMatch", err)
	}
	// Linking it again by hand makes it explicit.
	if err := l.LinkOIDC(ctx, 2, sub("a"), "alice"); err != nil {
		t.Fatal(err)
	}
	if link, _ := l.OIDCViewer(ctx, sub("a")); link.Auto {
		t.Fatal("an explicit link must clear the automatic mark")
	}
}

func TestOIDCProvisionCreatesAViewerNeverAnOwner(t *testing.T) {
	ctx := context.Background()
	db, l, _ := oidcFixture(t)
	id, err := l.ProvisionOIDCViewer(ctx, sub("new"), "alice", "alice", "Alice", "alice2@example.com")
	if err != nil {
		t.Fatal(err)
	}
	var owner, active int
	var username string
	if err := db.QueryRowContext(ctx, `SELECT is_owner,active FROM auth_users WHERE id=?`, id).Scan(&owner, &active); err != nil {
		t.Fatal(err)
	}
	if owner != 0 || active != 1 {
		t.Fatalf("provisioned viewer owner=%d active=%d", owner, active)
	}
	if err := db.QueryRowContext(ctx, `SELECT subject FROM identity_links WHERE viewer_id=? AND provider='local'`, id).Scan(&username); err != nil || username != "alice2" {
		t.Fatalf("sign-in name = %q, %v (alice is taken)", username, err)
	}
	link, err := l.OIDCViewer(ctx, sub("new"))
	if err != nil || link.ViewerID != id || !link.Auto {
		t.Fatalf("provisioned link = %+v, %v", link, err)
	}
	if has, err := l.HasOIDC(ctx, id); err != nil || !has {
		t.Fatalf("HasOIDC = %v, %v", has, err)
	}
	if _, err := l.ProvisionOIDCViewer(ctx, sub("new"), "again", "again", "", ""); err == nil {
		t.Fatal("provisioned a second viewer for a linked account")
	}
}

func TestOIDCUnlinkAndBackchannelLogoutEndSessions(t *testing.T) {
	ctx := context.Background()
	_, l, g := oidcFixture(t)
	if err := l.LinkOIDC(ctx, 2, sub("a"), "alice"); err != nil {
		t.Fatal(err)
	}
	link, err := l.OIDCViewer(ctx, sub("a"))
	if err != nil {
		t.Fatal(err)
	}
	signedIn, err := g.IssueLogin(ctx, 2, &link.IdentityID, "viewer-portal", core.Device{Client: "Ether browser"})
	if err != nil {
		t.Fatal(err)
	}
	other, err := g.IssueLogin(ctx, 2, nil, "viewer-portal", core.Device{Client: "Ether browser"})
	if err != nil {
		t.Fatal(err)
	}
	if n, err := g.RevokeOIDCSessions(ctx, sub("unknown")); err != nil || n != 0 {
		t.Fatalf("unknown subject revoked %d, %v", n, err)
	}
	if n, err := g.RevokeOIDCSessions(ctx, sub("a")); err != nil || n != 1 {
		t.Fatalf("back-channel logout revoked %d, %v", n, err)
	}
	if _, err := g.Resolve(ctx, "viewer-portal", signedIn); !errors.Is(err, core.ErrUnauthorized) {
		t.Fatalf("single sign-on session survived logout: %v", err)
	}
	if _, err := g.Resolve(ctx, "viewer-portal", other); err != nil {
		t.Fatalf("a password session must survive the provider's logout: %v", err)
	}

	again, err := g.IssueLogin(ctx, 2, &link.IdentityID, "viewer-portal", core.Device{Client: "Ether browser"})
	if err != nil {
		t.Fatal(err)
	}
	if err := g.UnlinkOIDC(ctx, 3, link.IdentityID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("unlinking another viewer's link = %v, want ErrNotFound", err)
	}
	if _, err := g.Resolve(ctx, "viewer-portal", again); err != nil {
		t.Fatalf("a refused unlink must not revoke: %v", err)
	}
	if err := g.UnlinkOIDC(ctx, 2, link.IdentityID); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Resolve(ctx, "viewer-portal", again); !errors.Is(err, core.ErrUnauthorized) {
		t.Fatalf("session survived unlinking: %v", err)
	}
	if _, err := l.OIDCViewer(ctx, sub("a")); !errors.Is(err, core.ErrUnauthorized) {
		t.Fatalf("unlinked subject still signs in: %v", err)
	}
}
