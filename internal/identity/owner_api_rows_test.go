package identity

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"testing"
	"time"

	_ "github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// ownerAPIRow writes an owner API grant the way IssueOwnerAPI stores one
// (owner-api surface, one scope, never used, no idle expiry), so the
// independence tests below exercise the existing grant paths directly.
func ownerAPIRow(t *testing.T, db *sql.DB, viewerID int64, name, scope string, created int64) (token, hash string) {
	t.Helper()
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		t.Fatal(err)
	}
	token = core.GrantCredentialPrefix + base64.RawURLEncoding.EncodeToString(raw[:])
	sum := sha256.Sum256([]byte(token))
	hash = hex.EncodeToString(sum[:])
	if _, err := db.ExecContext(context.Background(), `INSERT INTO identity_grants(hash,viewer_id,surface,device_id,client,product,version,created,last_used,expires,scopes) VALUES(?,?,'owner-api',?,?,'Ether Owner API','',?,0,253402300799999,?)`,
		hash, viewerID, "owner-api-"+hash[:32], name, created, scope); err != nil {
		t.Fatal(err)
	}
	return token, hash
}

func ownerAPIFixture(t *testing.T) (*sql.DB, *Grants, *time.Time) {
	t.Helper()
	db := store.OpenTest(t)
	if _, err := db.ExecContext(context.Background(), `INSERT INTO auth_users(id,plex_id,is_owner,active,created_at,updated_at) VALUES(1,100,1,1,0,0)`); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(50000, 0)
	g, err := NewGrants(db, touchViewer{db}, time.Hour, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	return db, g, &now
}

func grantRevoked(t *testing.T, db *sql.DB, hash string) bool {
	t.Helper()
	var revoked int
	if err := db.QueryRowContext(context.Background(), `SELECT revoked FROM identity_grants WHERE hash=?`, hash).Scan(&revoked); err != nil {
		t.Fatal(err)
	}
	return revoked == 1
}

// Signing out everywhere, revoking a listed device or grant, and revoking a
// viewer end console sign-ins; none of them may end an owner API token.
func TestOwnerAPIGrantSurvivesSessionRevocation(t *testing.T) {
	ctx := context.Background()
	db, g, _ := ownerAPIFixture(t)
	_, apiHash := ownerAPIRow(t, db, 1, "monitor", "read", 1)
	deviceID := "owner-api-" + apiHash[:32]

	console, err := g.IssueOwnerLogin(ctx, 1, nil, "owner", core.Device{Client: "Ether browser"})
	if err != nil {
		t.Fatal(err)
	}
	consoleHash, _ := grantHash(console)
	if n, err := g.SignOutViewer(ctx, 1); err != nil || n == 0 {
		t.Fatalf("SignOutViewer: n=%d err=%v", n, err)
	}
	if !grantRevoked(t, db, consoleHash) {
		t.Fatal("sign-out everywhere left the console grant live")
	}
	if grantRevoked(t, db, apiHash) {
		t.Fatal("sign-out everywhere revoked the owner API token")
	}

	if err := g.RevokeGrant(ctx, 1, apiHash); err != nil {
		t.Fatal(err)
	}
	if grantRevoked(t, db, apiHash) {
		t.Fatal("generic grant revoke revoked the owner API token")
	}
	if err := g.RevokeDevice(ctx, 1, deviceID); err != nil {
		t.Fatal(err)
	}
	if grantRevoked(t, db, apiHash) {
		t.Fatal("generic device revoke revoked the owner API token")
	}
	if err := g.RevokeViewer(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if grantRevoked(t, db, apiHash) {
		t.Fatal("viewer revoke revoked the owner API token")
	}
}

// The generic device list is the console's sign-in list; owner API tokens
// have their own list and must not appear (or be revocable) there.
func TestOwnerAPIGrantHiddenFromDeviceList(t *testing.T) {
	ctx := context.Background()
	db, g, _ := ownerAPIFixture(t)
	ownerAPIRow(t, db, 1, "monitor", "read", 1)
	console, err := g.IssueOwnerLogin(ctx, 1, nil, "owner", core.Device{Client: "Ether browser"})
	if err != nil {
		t.Fatal(err)
	}
	consoleHash, _ := grantHash(console)
	list, err := g.List(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Hash != consoleHash {
		t.Fatalf("device list = %+v, want only the console grant", list)
	}
}

// Last-used advances through the coalesced touch even though the grant's
// stored expiry never moves.
func TestOwnerAPILastUsedAdvances(t *testing.T) {
	ctx := context.Background()
	db, g, now := ownerAPIFixture(t)
	token, hash := ownerAPIRow(t, db, 1, "monitor", "read", 1)
	read := func() (lastUsed, expires int64) {
		t.Helper()
		if err := db.QueryRowContext(ctx, `SELECT last_used,expires FROM identity_grants WHERE hash=?`, hash).Scan(&lastUsed, &expires); err != nil {
			t.Fatal(err)
		}
		return lastUsed, expires
	}
	if _, _, err := g.ResolveScoped(ctx, "owner-api", token); err != nil {
		t.Fatal(err)
	}
	g.flushTouches(ctx)
	if lastUsed, expires := read(); lastUsed != now.UnixMilli() || expires != 253402300799999 {
		t.Fatalf("after first use: last_used=%d expires=%d, want %d and no expiry", lastUsed, expires, now.UnixMilli())
	}
	*now = now.Add(31 * time.Second)
	if _, _, err := g.ResolveScoped(ctx, "owner-api", token); err != nil {
		t.Fatal(err)
	}
	g.flushTouches(ctx)
	if lastUsed, expires := read(); lastUsed != now.UnixMilli() || expires != 253402300799999 {
		t.Fatalf("after second use: last_used=%d expires=%d, want %d and no expiry", lastUsed, expires, now.UnixMilli())
	}
}

// An owner API token authenticates nowhere except through the owner API
// resolve path: not as a console session, MCP or plugin grant, not through
// the generic surface resolvers, and not by its listed id.
func TestExistingSurfacesRefuseOwnerAPIToken(t *testing.T) {
	ctx := context.Background()
	db, g, _ := ownerAPIFixture(t)
	token, hash := ownerAPIRow(t, db, 1, "deploy", "full", 1)
	for _, surface := range []string{"owner", SurfaceMCP, SurfacePlugin, "viewer-portal", "jellyfin", "emby", "plex", "xtream", "stremio", "webdav", "vela"} {
		if v, err := g.Resolve(ctx, surface, token); err == nil {
			t.Fatalf("Resolve(%q) accepted an owner API token: %+v", surface, v)
		}
		if _, _, err := g.ResolveScoped(ctx, surface, token); err == nil {
			t.Fatalf("ResolveScoped(%q) accepted an owner API token", surface)
		}
	}
	if _, err := g.Resolve(ctx, "owner-api", token); err == nil {
		t.Fatal("generic Resolve accepted an owner API token without its scope check")
	}
	if _, _, _, err := g.ResolveGrantDevice(ctx, "owner-api", token, ""); err == nil {
		t.Fatal("ResolveGrantDevice accepted an owner API token")
	}
	if _, _, err := g.ResolveDevice(ctx, "owner-api", token, core.Device{ID: "owner-api-" + hash[:32]}); err == nil {
		t.Fatal("ResolveDevice accepted an owner API token")
	}
	if _, _, err := g.GrantReference(ctx, "owner-api", token); err == nil {
		t.Fatal("GrantReference accepted an owner API token")
	}
	if err := g.ValidateGrantReference(ctx, "owner-api", hash, 1); err == nil {
		t.Fatal("the listed id of an owner API token validated as a grant reference")
	}
	if _, err := g.SignInWithGrant(ctx, "owner-api", "1", token, core.Device{}); err == nil {
		t.Fatal("SignInWithGrant accepted an owner API token")
	}
	if _, err := g.IssueRefresh(ctx, "owner-api", token, core.Device{ID: "owner-api-" + hash[:32]}); err == nil {
		t.Fatal("IssueRefresh bound a refresh family to an owner API token")
	}
	if err := g.SetScopes(ctx, "owner-api", token, []string{ScopeRead}); err == nil {
		t.Fatal("SetScopes changed an owner API token's scope")
	}
}
