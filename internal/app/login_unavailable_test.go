package app

import (
	"errors"
	"net/netip"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/store"
)

// appSignIn signs alice in to an app. The sign-ins are stored in a database of
// their own while away is set, and that one is closed.
type appSignIn struct {
	t     *testing.T
	a     *App
	local *identity.Local
	login *identity.LoginLimiter
	here  *identity.Grants
	gone  *identity.Grants
	away  bool
}

func newAppSignIn(t *testing.T) *appSignIn {
	a := setupTestApp(t, true)
	if err := a.users.SetOwner(t.Context(), plextv.Account{ID: 77, Username: "owner"}, "owner-token"); err != nil {
		t.Fatal(err)
	}
	owner, err := a.users.Owner(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	f := &appSignIn{t: t, a: a}
	f.local, _ = identity.NewLocal(a.db)
	if err := f.local.Create(t.Context(), owner.ID, "alice", "correct-password-12"); err != nil {
		t.Fatal(err)
	}
	f.here, _ = identity.NewGrants(a.db, a.users, time.Hour, nil)
	closed := store.OpenTest(t)
	f.gone, _ = identity.NewGrants(closed, a.users, time.Hour, nil)
	_ = closed.Close()
	f.login, _ = identity.NewLoginLimiter(a.db, 15*time.Minute, 100, 10, nil)
	return f
}

func (f *appSignIn) try(password string, want error) {
	f.t.Helper()
	s := surfaceIdentity{app: f.a, surface: "vela", local: f.local, grants: f.here, login: f.login}
	if f.away {
		s.grants = f.gone
	}
	ctx := frontend.WithClientIP(f.t.Context(), netip.MustParseAddr("198.51.100.44"))
	if _, err := s.SignIn(ctx, "alice", password, core.Device{ID: "tv", Product: "Vela"}); !errors.Is(err, want) {
		f.t.Fatalf("%v, want %v", err, want)
	}
}

// The apps tell "could not store it" from "wrong password".
func TestAppSignInThatCannotBeStoredIsNotAWrongPassword(t *testing.T) {
	f := newAppSignIn(t)
	f.away = true
	f.try("correct-password-12", frontend.ErrIdentityUnavailable)
	f.try("wrong-password-12", core.ErrUnauthorized)
	f.away = false
	f.try("correct-password-12", nil)
}
