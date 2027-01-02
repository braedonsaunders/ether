package admin_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/netip"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestLocalLoginAdmissionReportsTheActualFailure(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	users, err := auth.New(ctx, db, auth.Options{})
	if err != nil {
		t.Fatal(err)
	}
	local, _ := identity.NewLocal(db)
	grants, _ := identity.NewGrants(db, users, time.Hour, nil)
	now := func() time.Time { return time.Unix(1800000000, 0) }
	limited, _ := identity.NewLoginLimiter(db, time.Minute, 1, 1, now)
	closed := store.OpenTest(t)
	away, _ := identity.NewLoginLimiter(closed, time.Minute, 1, 1, now)
	_ = closed.Close()
	if ok, err := limited.Allow(ctx, "alice", netip.MustParseAddr("192.168.1.50")); err != nil || !ok {
		t.Fatalf("prime the limiter: %v %v", ok, err)
	}
	registry := events.NewRegistry()
	events.RegisterAuthSchemas(registry)
	bus := events.NewBus(events.BusOptions{Registry: registry})
	t.Cleanup(bus.Close)
	sub := bus.Subscribe(events.SubscriptionOptions{Patterns: []string{events.EventAuthLoginFailed}})
	for _, path := range []string{"/ether/api/me/login", "/ether/api/auth/local"} {
		for _, row := range []struct {
			reason string
			limit  *identity.LoginLimiter
			status int
		}{
			{"client_address_unknown", limited, http.StatusUnauthorized},
			{"unavailable", away, http.StatusServiceUnavailable},
			{"rate_limited", limited, http.StatusTooManyRequests},
		} {
			t.Run(path+"/"+row.reason, func(t *testing.T) {
				h := admin.NewHandler(admin.Deps{Config: newStore(t, nil), LocalIdentity: local, IdentityGrants: grants, IdentityLimiter: row.limit, EventBus: bus})
				r := req(http.MethodPost, path, `{"username":"alice","password":"unused-password"}`)
				if row.reason == "client_address_unknown" {
					r.Header.Set("X-Forwarded-For", "100.64.2.9")
				}
				if got := serve(h, r); got.Code != row.status {
					t.Errorf("sign-in responded %d %s, want %d", got.Code, got.Body, row.status)
				}
				select {
				case ev := <-sub.C():
					var p events.AuthLoginFailedPayload
					if err := json.Unmarshal(ev.Payload, &p); err != nil || p.Reason != row.reason {
						t.Fatalf("reported %s, want %q: %v", ev.Payload, row.reason, err)
					}
				default:
					t.Fatal("sign-in failure was not reported")
				}
			})
		}
	}
}

// The right password while the server can't store the sign-in: "try again later".
// It does not count. A wrong password does, and a wrong name can't be told from it.
func TestLoginThatCannotBeStoredIsNotAWrongPassword(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	users, err := auth.New(ctx, db, auth.Options{})
	if err != nil {
		t.Fatal(err)
	}
	local, _ := identity.NewLocal(db)
	grants, _ := identity.NewGrants(db, users, time.Hour, nil)
	limiter, _ := identity.NewLoginLimiter(db, 15*time.Minute, 100, 10, nil)
	deps := admin.Deps{Config: newStore(t, nil), LocalIdentity: local, IdentityGrants: grants, IdentityLimiter: limiter,
		RefreshViewers:       users.RefreshViewers,
		LocalOwnerConfigured: func(ctx context.Context) bool { x, err := users.Owner(ctx); return err == nil && x.PlexID == 0 }}
	if setup := serve(admin.NewHandler(deps), req("POST", "/ether/api/setup/local", `{"username":"owner","password":"owner-secret-12"}`)); setup.Code != 200 {
		t.Fatalf("setup: %d %s", setup.Code, setup.Body)
	}
	away := store.OpenTest(t)
	deps.IdentityGrants, _ = identity.NewGrants(away, users, time.Hour, nil)
	_ = away.Close()
	h := admin.NewHandler(deps)
	here := deps
	here.IdentityGrants = grants
	answering := admin.NewHandler(here)
	for _, path := range []string{"/ether/api/me/login", "/ether/api/auth/local"} {
		login := func(name, password string, want int) string {
			t.Helper()
			res := serve(h, req("POST", path, fmt.Sprintf(`{"username":%q,"password":%q}`, name, password)))
			if res.Code != want {
				t.Fatalf("%s %s: %d %s, want %d", path, name, res.Code, res.Body, want)
			}
			return res.Body.String()
		}
		for range 12 {
			login("owner", "owner-secret-12", http.StatusServiceUnavailable)
		}
		if name, password := login("nobody", "wrong-secret-12", 401), login("owner", "wrong-secret-12", 401); name != password {
			t.Fatalf("wrong name %s, wrong password %s", name, password)
		}
		for range 9 {
			login("owner", "wrong-secret-12", 401)
		}
		login("owner", "owner-secret-12", http.StatusTooManyRequests)
		if _, err := limiter.ClearAll(ctx); err != nil {
			t.Fatal(err)
		}
		if res := serve(answering, req("POST", path, `{"username":"owner","password":"owner-secret-12"}`)); res.Code != 200 {
			t.Fatalf("%s: %d %s", path, res.Code, res.Body)
		}
	}
}
