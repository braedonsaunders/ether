package app

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontends/m3u"
	"github.com/braedonsaunders/ether/internal/frontends/silo"
	"github.com/braedonsaunders/ether/internal/frontends/stremio"
	"github.com/braedonsaunders/ether/internal/frontends/vela"
	"github.com/braedonsaunders/ether/internal/frontends/webdav"
	"github.com/braedonsaunders/ether/internal/frontends/xtream"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/store"
)

// askedIdentity answers every question about a sign-in with one error.
type askedIdentity struct {
	frontendtest.Identity
	err error
}

func (a askedIdentity) Resolve(context.Context, string) (*core.Viewer, error) { return nil, a.err }
func (a askedIdentity) ResolveDevice(context.Context, string, core.Device) (*core.Viewer, time.Time, error) {
	return nil, time.Time{}, a.err
}
func (a askedIdentity) AuthenticateAppPassword(context.Context, string, string) (*core.Viewer, error) {
	return nil, a.err
}

// A database that is away has refused nobody. Apps sign their user out on a 401, so only a
// sign-in that was looked up and refused may get one.
func TestSignInNobodyCouldLookUpIsNoRefusal(t *testing.T) {
	db := store.OpenTest(t)
	for _, tc := range []struct {
		app    string
		mount  frontend.Frontend
		path   string
		header map[string]string
	}{
		{"silo", silo.Frontend{MachineID: "test"}, "/api/v2/home/sections", nil},
		{"silo people", silo.Frontend{MachineID: "test"}, "/api/v2/catalog/people", nil},
		{"silo playlists", silo.Frontend{MachineID: "test"}, "/api/v2/playlists", nil},
		{"vela", vela.Frontend{DB: db, ReplayKey: make([]byte, 32)}, "/vela/v0/libraries", map[string]string{"X-Vela-Device-Id": "tv"}},
		{"xtream", xtream.Frontend{}, "/player_api.php?username=u&password=p", nil},
		{"m3u", m3u.Frontend{}, "/credential/playlist.m3u", nil},
		{"m3u guide", m3u.Frontend{}, "/credential/guide.xml", nil},
		{"stremio", stremio.Frontend{}, "/credential/manifest.json", nil},
		{"webdav", webdav.Frontend{}, "/", nil},
	} {
		t.Run(tc.app, func(t *testing.T) {
			for _, answer := range []struct {
				err  error
				want int
			}{
				{identityLookupErr(sqlConnGone(t)), http.StatusServiceUnavailable},
				{core.ErrUnauthorized, http.StatusUnauthorized},
			} {
				inst, err := tc.mount.Mount(t.Context(), frontend.Host{
					Identity: askedIdentity{err: answer.err}, Experience: frontendtest.Experience{}, Sessions: frontendtest.Sessions{},
					LiveTV: frontendtest.LiveTV{}, HostConfig: func() config.Config { return config.Config{} },
					ClientIP: func(*http.Request) (netip.Addr, bool) { return netip.MustParseAddr("192.0.2.1"), true },
				})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = inst.Close(context.Background()) })
				r := httptest.NewRequest(http.MethodGet, tc.path, nil)
				if tc.app == "webdav" {
					r.SetBasicAuth("1", "token")
				} else {
					r.Header.Set("Authorization", "Bearer token")
				}
				for name, value := range tc.header {
					r.Header.Set(name, value)
				}
				w := httptest.NewRecorder()
				inst.Handler().ServeHTTP(w, r)
				if w.Code != answer.want || (w.Code == http.StatusServiceUnavailable) != (w.Header().Get("Retry-After") != "") {
					t.Fatalf("%v: %d %q %v, want %d", answer.err, w.Code, w.Body, w.Header(), answer.want)
				}
			}
		})
	}
}

// sqlConnGone is the error of a database that is not there.
func sqlConnGone(t *testing.T) error {
	db := store.OpenTest(t)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	err := db.PingContext(t.Context())
	if err == nil {
		t.Fatal("the closed database answered")
	}
	return err
}

// An app asks with its password at every request. While nobody can look it up, those
// requests are no wrong passwords: counted as such, they lock the app out for 15 minutes.
func TestAppLoginNobodyCouldLookUpIsNoFailedAttempt(t *testing.T) {
	a := setupTestApp(t, true)
	ctx := frontend.WithClientIP(t.Context(), netip.MustParseAddr("192.0.2.10"))
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "owner-token"); err != nil {
		t.Fatal(err)
	}
	owner, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	sealer, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	limiter, err := identity.NewAppLoginLimiter(a.db, time.Minute, 3, 3, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	surface := func(grants *identity.Grants) surfaceIdentity {
		resolver, err := identity.NewResolver(map[string]identity.Authenticator{"plex": a.users}, grants)
		if err != nil {
			t.Fatal(err)
		}
		return surfaceIdentity{surface: "xtream", resolver: resolver, grants: grants, appLogin: limiter}
	}
	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil, sealer)
	if err != nil {
		t.Fatal(err)
	}
	user, password, _, err := grants.IssueXtream(ctx, owner.ID, core.Device{ID: "tv"})
	if err != nil {
		t.Fatal(err)
	}
	gone := store.OpenTest(t)
	unread, err := identity.NewGrants(gone, a.users, time.Hour, nil, sealer)
	if err != nil {
		t.Fatal(err)
	}
	if err := gone.Close(); err != nil {
		t.Fatal(err)
	}
	sum := md5.Sum([]byte(password + "salt"))
	proof := hex.EncodeToString(sum[:])

	away := surface(unread)
	for range 5 {
		if _, err := away.AuthenticateAppPassword(ctx, user, password); !errors.Is(err, frontend.ErrIdentityUnavailable) {
			t.Fatal("password:", err)
		}
		if _, err := away.AuthenticateAppToken(ctx, user, proof, "salt"); !errors.Is(err, frontend.ErrIdentityUnavailable) {
			t.Fatal("proof:", err)
		}
	}
	if _, err := away.GrantScopeCurrent(ctx, "f_"+strings.Repeat("a", 43), core.Device{ID: "tv"}); !errors.Is(err, frontend.ErrIdentityUnavailable) {
		t.Fatal("scope:", err)
	}
	back := surface(grants)
	if v, err := back.AuthenticateAppPassword(ctx, user, password); err != nil || v.ID != owner.ID {
		t.Fatal("password, the database back:", err)
	}
	if v, err := back.AuthenticateAppToken(ctx, user, proof, "salt"); err != nil || v.ID != owner.ID {
		t.Fatal("proof, the database back:", err)
	}
}
