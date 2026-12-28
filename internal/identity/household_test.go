package identity_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"slices"
	"testing"
	"time"

	_ "github.com/braedonsaunders/ether/internal/admins"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/plugins/signinwire"
	"github.com/braedonsaunders/ether/internal/store"
)

func householdSealer(t *testing.T) *config.Store {
	t.Helper()
	s, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// householdDialects runs a test on SQLite and, when one is set, PostgreSQL.
func householdDialects(t *testing.T, run func(t *testing.T, db *sql.DB)) {
	t.Helper()
	open := func(t *testing.T, db *sql.DB) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), `INSERT INTO auth_users(id,username,origin,is_owner,created_at,updated_at) VALUES
			(1,'owner','local',1,0,0),(2,'bea','local',0,0,0),(3,'adam','local',0,0,0),(4,'friend','local',0,0,0)`); err != nil {
			t.Fatal(err)
		}
		run(t, db)
	}
	t.Run("sqlite", func(t *testing.T) { open(t, store.OpenTest(t)) })
	t.Run("postgres", func(t *testing.T) {
		raw := os.Getenv(store.TestPostgresEnv)
		if raw == "" {
			t.Skip("set " + store.TestPostgresEnv + " to run PostgreSQL tests")
		}
		db, err := store.OpenTestPostgres(context.Background(), raw)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		open(t, db)
	})
}

func householdGrants(t *testing.T, db *sql.DB, now *time.Time, sealer config.FieldSealer) *identity.Grants {
	t.Helper()
	g, err := identity.NewGrants(db, members{db}, time.Hour, func() time.Time { return *now }, sealer)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func householdIDs(t *testing.T, g *identity.Grants, viewer int64) []int64 {
	t.Helper()
	list, err := g.HouseholdMembers(t.Context(), viewer)
	if err != nil {
		t.Fatal(err)
	}
	ids := []int64{}
	for _, m := range list {
		ids = append(ids, m.Viewer.ID)
	}
	return ids
}

func TestHouseholdApprovalFollowsThePIN(t *testing.T) {
	householdDialects(t, func(t *testing.T, db *sql.DB) {
		ctx, now := t.Context(), time.Now()
		sealer := householdSealer(t)
		first, second := householdGrants(t, db, &now, sealer), householdGrants(t, db, &now, sealer)
		_, err := first.SaveProfileGroup(ctx, identity.ProfileGroup{Name: "Family", ViewerIDs: []int64{2, 3}})
		if err != nil {
			t.Fatal(err)
		}
		open := func(target int64, approval string) error {
			t.Helper()
			v, err := second.HouseholdViewer(ctx, 2, target, approval)
			if err == nil && (v == nil || v.ID != target) {
				t.Fatalf("viewer = %+v", v)
			}
			return err
		}
		approve := func(anchor int64, pin string) string {
			t.Helper()
			approval, expires, err := first.OpenHouseholdProfile(ctx, anchor, 3, pin, "tv")
			if err != nil || !expires.After(now.Add(24*time.Hour)) {
				t.Fatalf("approval until %s: %v", expires, err)
			}
			return approval
		}
		setPIN := func(pin *string) {
			t.Helper()
			if err := first.SetProfilePIN(ctx, 3, pin); err != nil {
				t.Fatal(err)
			}
		}
		old, next := "4321", "8765"

		if err := open(3, ""); err != nil {
			t.Fatalf("profile without a PIN: %v", err)
		}
		if _, _, err := first.OpenHouseholdProfile(ctx, 2, 3, old, "tv"); !errors.Is(err, core.ErrLivePINSetup) {
			t.Fatalf("PIN check without a PIN: %v", err)
		}
		setPIN(&old)
		if err := open(3, ""); !errors.Is(err, frontend.ErrProfilePINRequired) {
			t.Fatalf("no approval: %v", err)
		}
		if _, _, err := first.OpenHouseholdProfile(ctx, 2, 3, "0000", "tv"); !errors.Is(err, core.ErrLivePINIncorrect) {
			t.Fatalf("wrong PIN: %v", err)
		}
		approval := approve(2, old)
		// The other server of the cluster accepts it.
		if err := open(3, approval); err != nil {
			t.Fatalf("approval on another server: %v", err)
		}
		other := householdGrants(t, db, &now, householdSealer(t))
		if _, err := other.HouseholdViewer(ctx, 2, 3, approval); !errors.Is(err, frontend.ErrProfilePINRequired) {
			t.Fatalf("approval under another key: %v", err)
		}
		// An unsealed value, or one made for another signed-in viewer, is not an approval.
		for _, forged := range []string{"99999999999999", approve(3, old), approval + "A"} {
			if err := open(3, forged); !errors.Is(err, frontend.ErrProfilePINRequired) {
				t.Fatalf("forged approval %q: %v", forged, err)
			}
		}
		setPIN(&next)
		if err := open(3, approval); !errors.Is(err, frontend.ErrProfilePINRequired) {
			t.Fatalf("approval after the PIN changed: %v", err)
		}
		now = now.Add(time.Minute) // a new attempt window
		approval = approve(2, next)
		setPIN(nil)
		setPIN(&next)
		if err := open(3, approval); !errors.Is(err, frontend.ErrProfilePINRequired) {
			t.Fatalf("approval after the same digits were set again: %v", err)
		}
	})
}

func TestHouseholdApprovalExpiresAndEndsWithTheGroup(t *testing.T) {
	householdDialects(t, func(t *testing.T, db *sql.DB) {
		ctx, now := t.Context(), time.Now()
		g := householdGrants(t, db, &now, householdSealer(t))
		pin := "4321"
		if err := g.SetProfilePIN(ctx, 3, &pin); err != nil {
			t.Fatal(err)
		}
		group, err := g.SaveProfileGroup(ctx, identity.ProfileGroup{Name: "Family", ViewerIDs: []int64{2, 3}})
		if err != nil {
			t.Fatal(err)
		}
		approval, expires, err := g.OpenHouseholdProfile(ctx, 2, 3, pin, "tv")
		if err != nil {
			t.Fatal(err)
		}
		start := now
		now = expires
		if _, err := g.HouseholdViewer(ctx, 2, 3, approval); !errors.Is(err, frontend.ErrProfilePINRequired) {
			t.Fatalf("expired approval: %v", err)
		}
		now = start
		if _, err := g.HouseholdViewer(ctx, 2, 3, approval); err != nil {
			t.Fatal(err)
		}
		if err := g.DeleteProfileGroup(ctx, group.ID, group.Revision); err != nil {
			t.Fatal(err)
		}
		if _, err := g.HouseholdViewer(ctx, 2, 3, approval); !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("approval after the group was deleted: %v", err)
		}
		if ids := householdIDs(t, g, 2); !slices.Equal(ids, []int64{2}) {
			t.Fatalf("household without a group = %v", ids)
		}
	})
}

// A profile that must have a PIN and has none is hidden from its group, as in
// the Vela switcher, but its own viewer can still use it.
func TestHouseholdHidesAProfileMissingItsPIN(t *testing.T) {
	householdDialects(t, func(t *testing.T, db *sql.DB) {
		ctx, now := t.Context(), time.Now()
		g := householdGrants(t, db, &now, householdSealer(t))
		pin := "4321"
		if err := g.SetProfilePIN(ctx, 1, &pin); err != nil {
			t.Fatal(err)
		}
		if _, err := g.SaveProfileGroup(ctx, identity.ProfileGroup{Name: "Family", ViewerIDs: []int64{1, 2, 3}}); err != nil {
			t.Fatal(err)
		}
		// Ordered by name after the signed-in viewer; members{} leaves names empty, so by ID.
		if ids := householdIDs(t, g, 2); !slices.Equal(ids, []int64{2, 1, 3}) {
			t.Fatalf("household = %v", ids)
		}
		if _, err := db.ExecContext(ctx, `DELETE FROM vela_profile_pins WHERE viewer_id=1`); err != nil {
			t.Fatal(err)
		}
		if ids := householdIDs(t, g, 2); !slices.Equal(ids, []int64{2, 3}) {
			t.Fatalf("household with an owner missing its PIN = %v", ids)
		}
		if _, err := g.HouseholdViewer(ctx, 2, 1, ""); !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("owner without a PIN opened by the group: %v", err)
		}
		if _, _, err := g.OpenHouseholdProfile(ctx, 2, 1, pin, "tv"); !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("PIN check for a hidden profile: %v", err)
		}
		if ids := householdIDs(t, g, 1); !slices.Equal(ids, []int64{1, 2, 3}) {
			t.Fatalf("the owner's own household = %v", ids)
		}
		if v, err := g.HouseholdViewer(ctx, 1, 1, ""); err != nil || v.ID != 1 {
			t.Fatalf("the owner's own profile: %+v, %v", v, err)
		}
		if _, err := g.HouseholdViewer(ctx, 2, 4, ""); !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("viewer outside the group: %v", err)
		}
	})
}

type householdProvider struct {
	down    bool
	revoked string
	asked   []string
}

func (p *householdProvider) SignInEnabled(context.Context, string) (bool, error) { return true, nil }
func (p *householdProvider) VerifySignIn(context.Context, string, string, string) (signinwire.SignInIdentity, error) {
	return signinwire.SignInIdentity{}, core.ErrUnauthorized
}
func (p *householdProvider) LookupSignIn(_ context.Context, _, id string) (signinwire.SignInIdentity, error) {
	p.asked = append(p.asked, id)
	if p.down {
		return signinwire.SignInIdentity{}, errors.New("provider down")
	}
	return signinwire.SignInIdentity{ExternalID: id, Active: id != p.revoked, Groups: []signinwire.SignInGroup{{ID: "family"}}}, nil
}

// Both viewers are asked again at their sign-in provider, as on a Vela switch.
func TestHouseholdRechecksTheSignInProvider(t *testing.T) {
	for _, revoked := range []string{"anchor", "target"} {
		householdDialects(t, func(t *testing.T, db *sql.DB) {
			ctx, now := t.Context(), time.Now()
			if _, err := db.ExecContext(ctx, `UPDATE auth_users SET origin='sign_in' WHERE id IN (2,3)`); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO identity_links(viewer_id,provider,subject) VALUES
				(2,'plugin:directory','anchor'),(3,'plugin:directory','target')`); err != nil {
				t.Fatal(err)
			}
			g := householdGrants(t, db, &now, householdSealer(t))
			if _, err := g.SaveProfileGroup(ctx, identity.ProfileGroup{Name: "Family", ViewerIDs: []int64{2, 3}}); err != nil {
				t.Fatal(err)
			}
			local, err := identity.NewLocal(db)
			if err != nil {
				t.Fatal(err)
			}
			provider := &householdProvider{}
			identity.ConnectSignInProviders(local, g, func() []config.SignInProvider {
				return []config.SignInProvider{{PluginID: "directory", Groups: []config.SignInGroup{{Group: "family", ViewerID: 4}}}}
			}, func() identity.SignInBackend { return provider }, func(context.Context) error { return nil })
			if _, err := g.HouseholdViewer(ctx, 2, 3, ""); err != nil || !slices.Equal(provider.asked, []string{"anchor", "target"}) {
				t.Fatalf("asked %v, %v", provider.asked, err)
			}
			stale := func() {
				t.Helper()
				if _, err := db.ExecContext(ctx, `UPDATE identity_links SET verified_at=0`); err != nil {
					t.Fatal(err)
				}
			}
			stale()
			provider.down = true
			if _, err := g.HouseholdViewer(ctx, 2, 3, ""); !errors.Is(err, frontend.ErrIdentityUnavailable) {
				t.Fatalf("provider down: %v", err)
			}
			provider.down, provider.revoked = false, revoked
			stale()
			if v, err := g.HouseholdViewer(ctx, 2, 3, ""); err == nil {
				t.Fatalf("%s lost access at the provider, still opened %+v", revoked, v)
			}
		})
	}
}
