package identity_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/mediacheck"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestSilentRevocationsForgetPieces(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	if _, err := db.Exec(`INSERT INTO auth_users(id,plex_id,created_at,updated_at) VALUES(1,1,0,0)`); err != nil {
		t.Fatal(err)
	}
	now := func() time.Time { return time.Unix(20000, 0) }
	g, err := identity.NewGrants(db, members{db}, time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	defer g.ViewerTimes().Close(ctx)
	g.SetOnRevoked(func(id int64, kind, reason string) {
		t.Errorf("unexpected revocation event for %d, %s, %s", id, kind, reason)
	})
	for _, path := range []string{"surface", "refresh replay"} {
		t.Run(path, func(t *testing.T) {
			device := core.Device{ID: path}
			access, err := g.Issue(ctx, 1, nil, "vela", device)
			if err != nil {
				t.Fatal(err)
			}
			var used string
			if path == "refresh replay" {
				used, err = g.IssueRefresh(ctx, "vela", access, device)
				if err != nil {
					t.Fatal(err)
				}
				access, _, err = g.Refresh(ctx, "vela", used, device)
				if err != nil {
					t.Fatal(err)
				}
			}
			ref, _, err := g.GrantReference(ctx, "vela", access)
			if err != nil {
				t.Fatal(err)
			}
			var play mediacheck.Play
			g.OnForget = func(id int64) {
				if id == 1 {
					play.Forget()
				}
			}
			read := func(down bool, want int) {
				t.Helper()
				k := mediacheck.Keeper{Down: func() bool { return down }, Now: now, Window: 45 * time.Second}
				w := httptest.NewRecorder()
				k.Serve(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if _, err := g.Resolve(r.Context(), "vela", access); err != nil {
						t.Fatal(err)
					}
					w.WriteHeader(200)
				}), w, httptest.NewRequest("GET", "/piece", nil), &play, access, false)
				if w.Code != want {
					t.Fatalf("piece got %d, want %d", w.Code, want)
				}
			}
			read(false, 200)
			read(true, 200)
			if used == "" {
				if ok, err := g.RevokeSurface(ctx, 1, "vela", ref); !ok || err != nil {
					t.Fatalf("revoke %t, %v", ok, err)
				}
			} else if _, _, err := g.Refresh(ctx, "vela", used, device); !errors.Is(err, core.ErrUnauthorized) {
				t.Fatal(err)
			}
			read(true, 503)
		})
	}
}

// Kept pages hang on the revocations. A new sign-in and a renewal leave them
// standing, everything that takes a sign-in away does not.
func TestRenewalIsNoRevocation(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	if _, err := db.Exec(`INSERT INTO auth_users(id,plex_id,created_at,updated_at) VALUES(1,1,0,0),(2,2,0,0)`); err != nil {
		t.Fatal(err)
	}
	g, err := identity.NewGrants(db, members{db}, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	signIn := func(device string) (access, refresh string) {
		t.Helper()
		d := core.Device{ID: device}
		if access, err = g.Issue(ctx, 1, nil, "vela", d); err != nil {
			t.Fatal(err)
		}
		if refresh, err = g.IssueRefresh(ctx, "vela", access, d); err != nil {
			t.Fatal(err)
		}
		return access, refresh
	}
	step := func(what string, revokes bool, do func()) {
		t.Helper()
		before, generation := g.Revocations(), g.Generation()
		do()
		if (g.Revocations() != before) != revokes {
			t.Errorf("%s: revocations moved %v, want %v", what, g.Revocations() != before, revokes)
		}
		if revokes && g.Generation() == generation {
			t.Errorf("%s: the generation stood still", what)
		}
	}
	var access, refresh, used string
	tv := core.Device{ID: "tv"}
	step("a new sign-in", false, func() { access, refresh = signIn("tv") })
	step("a renewal", false, func() {
		old, generation := access, g.Generation()
		used = refresh
		if access, refresh, err = g.Refresh(ctx, "vela", refresh, tv); err != nil {
			t.Fatal(err)
		}
		if _, err := g.Resolve(ctx, "vela", old); !errors.Is(err, core.ErrUnauthorized) || g.Generation() == generation {
			t.Fatalf("the renewed credential still works: %v", err)
		}
	})
	step("a used renewal token", true, func() {
		if _, _, err := g.Refresh(ctx, "vela", used, tv); !errors.Is(err, core.ErrUnauthorized) {
			t.Fatal(err)
		}
	})
	signIn("tv")
	step("a device signed out", true, func() { err = errors.Join(err, g.RevokeDevice(ctx, 1, "tv")) })
	signIn("phone")
	step("a viewer signed out", true, func() { _, err = g.SignOutViewer(ctx, 1) })
	step("a group of profiles", true, func() {
		_, err = g.SaveProfileGroup(ctx, identity.ProfileGroup{Name: "Family", ViewerIDs: []int64{1, 2}})
	})
	if err != nil {
		t.Fatal(err)
	}
}
