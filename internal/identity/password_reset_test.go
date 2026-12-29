package identity_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPasswordReset(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	local, err := identity.NewLocal(db)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1000, 0)
	viewer, err := local.CreateViewer(ctx, "sam", "first-password-1")
	if err != nil {
		t.Fatal(err)
	}
	create := func() string {
		t.Helper()
		secret, err := local.CreatePasswordReset(ctx, viewer, now)
		if err != nil {
			t.Fatal(err)
		}
		return secret
	}
	signsIn := func(password string) {
		t.Helper()
		if id, _, err := local.Authenticate(ctx, "sam", password); err != nil || id != viewer {
			t.Fatalf("sign in with %q: %d %v", password, id, err)
		}
	}
	refused := func(why, secret string) {
		t.Helper()
		if _, _, _, err := local.ResetPassword(ctx, secret, "other-password-9", now); !errors.Is(err, core.ErrUnauthorized) {
			t.Fatalf("%s: %v", why, err)
		}
		if _, err := local.PasswordResetUsername(ctx, secret, now); !errors.Is(err, core.ErrUnauthorized) {
			t.Fatalf("%s lookup: %v", why, err)
		}
	}

	replaced := create()
	secret := create()
	refused("replaced link", replaced)
	refused("made-up link", "nonsense")
	signsIn("first-password-1")
	if name, err := local.PasswordResetUsername(ctx, secret, now); err != nil || name != "sam" {
		t.Fatalf("lookup: %q %v", name, err)
	}
	if _, _, _, err := local.ResetPassword(ctx, secret, "short", now); !errors.Is(err, identity.ErrPasswordTooShort) {
		t.Fatalf("short password: %v", err)
	}
	id, link, name, err := local.ResetPassword(ctx, secret, "second-password-2", now)
	if err != nil || id != viewer || link == 0 || name != "sam" {
		t.Fatalf("reset: %d %d %q %v", id, link, name, err)
	}
	signsIn("second-password-2")
	if _, _, err := local.Authenticate(ctx, "sam", "first-password-1"); err == nil {
		t.Fatal("old password still works")
	}
	refused("used link", secret)

	// A password chosen another way ends the link.
	secret = create()
	if err := local.UpsertPassword(ctx, viewer, "sam", "third-password-3"); err != nil {
		t.Fatal(err)
	}
	refused("link from before a password change", secret)
	signsIn("third-password-3")

	secret = create()
	now = now.Add(identity.PasswordResetTTL)
	refused("expired link", secret)

	secret = create()
	if _, err := db.Exec(`UPDATE auth_users SET active=0 WHERE id=?`, viewer); err != nil {
		t.Fatal(err)
	}
	refused("paused viewer", secret)
	if _, err := local.CreatePasswordReset(ctx, viewer, now); !errors.Is(err, core.ErrUnauthorized) {
		t.Fatalf("link for a paused viewer: %v", err)
	}
	if _, err := db.Exec(`UPDATE auth_users SET active=1,is_owner=1 WHERE id=?`, viewer); err != nil {
		t.Fatal(err)
	}
	refused("viewer who became the owner", secret)

	var bare int64
	if err := db.QueryRow(`INSERT INTO auth_users(plex_id,created_at,updated_at) VALUES(123,0,0) RETURNING id`).Scan(&bare); err != nil {
		t.Fatal(err)
	}
	if _, err := local.CreatePasswordReset(ctx, bare, now); !errors.Is(err, identity.ErrNoLocalSignIn) {
		t.Fatalf("viewer without a password: %v", err)
	}
}
