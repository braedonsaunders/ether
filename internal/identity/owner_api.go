package identity

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// An owner API token ends for good when its owner stops being an active
// owner: the database revokes it in the same statement that disables,
// demotes or hands ownership away from the viewer, whichever code path or
// cluster node runs it, so re-enabling the viewer or reclaiming ownership
// later does not bring an old token back. Deleting the viewer still removes
// the rows through the foreign key.
func init() {
	store.Register("identity_grants", 7, `
CREATE TRIGGER identity_owner_api_owner_lost AFTER UPDATE OF active,is_owner ON auth_users
WHEN NEW.active<>1 OR NEW.is_owner<>1 BEGIN
 UPDATE identity_grants SET revoked=1 WHERE viewer_id=NEW.id AND surface='owner-api' AND revoked=0;
END;`)
	store.RegisterDialect("identity_grants", 7, store.Postgres, `
CREATE FUNCTION identity_revoke_owner_api() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 UPDATE identity_grants SET revoked=1 WHERE viewer_id=NEW.id AND surface='owner-api' AND revoked=0;
 RETURN NEW;
END;
$$;
CREATE TRIGGER identity_owner_api_owner_lost AFTER UPDATE OF active,is_owner ON auth_users FOR EACH ROW WHEN (NEW.active<>1 OR NEW.is_owner<>1) EXECUTE FUNCTION identity_revoke_owner_api();`)
}

// Owner API tokens are named grants on SurfaceOwnerAPI that a script uses
// for the owner API. Each carries exactly one scope, read or full, and ends
// only when revoked: it has no idle expiry. Sign-out everywhere and the
// device list never touch one; console sign-ins never depend on one.
const (
	ownerAPIProduct = "Ether Owner API"
	// ownerAPINoExpiry (9999-12-31T23:59:59.999Z) is stored as the expiry
	// of every owner API token, so the sliding TTL and Prune's expiry
	// sweep never end one. It is a fixed value: touches leave it alone.
	ownerAPINoExpiry int64 = 253402300799999
	ownerAPINameMax        = 64
)

// OwnerAPIGrant is one owner API token as the console lists it. It never
// carries the secret. ID is the stored hash RevokeSurface takes; LastUsed
// is 0 until the token is first used.
type OwnerAPIGrant struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Scope    string `json:"scope"`
	Created  int64  `json:"createdAt"`
	LastUsed int64  `json:"lastUsed"`
}

func validOwnerAPIScope(scope string) bool { return scope == ScopeRead || scope == ScopeFull }

func validOwnerAPIName(name string) bool {
	if strings.TrimSpace(name) != name || name == "" || utf8.RuneCountInString(name) > ownerAPINameMax || !utf8.ValidString(name) {
		return false
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// IssueOwnerAPI mints a named owner API token for an active owner with
// exactly one scope, ScopeRead or ScopeFull. The secret is returned once;
// only its hash is stored.
func (g *Grants) IssueOwnerAPI(ctx context.Context, ownerID int64, name, scope string) (string, OwnerAPIGrant, error) {
	if !validOwnerAPIScope(scope) {
		return "", OwnerAPIGrant{}, errors.New("identity: owner API scope must be read or full")
	}
	if !validOwnerAPIName(name) {
		return "", OwnerAPIGrant{}, errors.New("identity: invalid owner API token name")
	}
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", OwnerAPIGrant{}, err
	}
	device := core.Device{ID: SurfaceOwnerAPI + "-" + hex.EncodeToString(raw[:]), Client: name, Product: ownerAPIProduct}
	created := g.now().UnixMilli()
	token, err := g.insertOwnerAPI(ctx, ownerID, device, scope, created)
	if err != nil {
		return "", OwnerAPIGrant{}, err
	}
	hash, _ := grantHash(token)
	return token, OwnerAPIGrant{ID: hash, Name: name, Scope: scope, Created: created}, nil
}

// insertOwnerAPI stores a new owner API grant. Unlike IssueScoped it locks
// the owner row first, so the insert serializes with a concurrent disable,
// demotion or transfer: either that change waits and then revokes this
// grant, or this lock sees the change and mints nothing.
func (g *Grants) insertOwnerAPI(ctx context.Context, ownerID int64, device core.Device, scope string, created int64) (string, error) {
	if ownerID <= 0 {
		return "", errors.New("identity: owner required")
	}
	if _, err := g.viewers.ActiveUser(ctx, ownerID); err != nil {
		return "", err
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	token := grantPrefix + base64.RawURLEncoding.EncodeToString(raw[:])
	hash, _ := grantHash(token)
	tx, err := g.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	locked, err := tx.ExecContext(ctx, `UPDATE auth_users SET updated_at=updated_at WHERE id=? AND active=1 AND is_owner=1 AND origin<>'dlna_guest'`, ownerID)
	if err != nil {
		return "", err
	}
	owners, err := locked.RowsAffected()
	if err != nil {
		return "", err
	}
	if owners != 1 {
		return "", core.ErrUnauthorized
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO identity_grants(hash,viewer_id,surface,device_id,client,product,version,created,last_used,expires,scopes) SELECT ?,?,?,?,?,?,?,?,?,?,? WHERE EXISTS (SELECT 1 FROM auth_users WHERE id=? AND active=1 AND is_owner=1 AND origin<>'dlna_guest')`,
		hash, ownerID, SurfaceOwnerAPI, device.ID, device.Client, device.Product, device.Version, created, 0, ownerAPINoExpiry, scope, ownerID)
	if err != nil {
		return "", err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return "", err
	}
	if n != 1 {
		return "", core.ErrUnauthorized
	}
	if err = tx.Commit(); err != nil {
		return "", err
	}
	return token, nil
}

// ResolveOwnerAPI authenticates an owner API token and returns its owner
// and single scope. It is the only resolve path that accepts these tokens.
func (g *Grants) ResolveOwnerAPI(ctx context.Context, credential string) (*core.Viewer, string, error) {
	return g.resolveOwnerAPI(ctx, credential)
}

// resolveOwnerAPI decides with one final query that binds the hash, the
// surface and the viewer id and requires together a live grant, an active
// owner and a stored scope that is exactly read or full. Nothing read before
// it, including a node's cached viewer, counts as authority. Only after it
// passes does the token's last-used touch get queued; owner API use records
// no viewer activity, so a polling script does not make the owner look active.
func (g *Grants) resolveOwnerAPI(ctx context.Context, credential string) (*core.Viewer, string, error) {
	hash, ok := grantHash(credential)
	if !ok {
		return nil, "", core.ErrUnauthorized
	}
	var viewerID int64
	err := g.db.QueryRowContext(ctx, `SELECT viewer_id FROM identity_grants WHERE hash=? AND surface=? AND revoked=0`, hash, SurfaceOwnerAPI).Scan(&viewerID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", core.ErrUnauthorized
	}
	if err != nil {
		return nil, "", err
	}
	viewer, err := g.viewers.ActiveUser(ctx, viewerID)
	if err != nil {
		return nil, "", err
	}
	touch, pending := g.pendingTouch(grantTouchKey{hash: hash, surface: SurfaceOwnerAPI})
	now := g.now().UnixMilli()
	var stored, scope string
	var lastUsed int64
	err = g.db.QueryRowContext(ctx, `SELECT g.hash,g.scopes,g.last_used FROM identity_grants g JOIN auth_users u ON u.id=g.viewer_id WHERE g.hash=? AND g.surface=? AND g.viewer_id=? AND g.revoked=0 AND g.expires>? AND u.active=1 AND u.is_owner=1 AND u.origin<>'dlna_guest' AND (g.scopes=? OR g.scopes=?)`,
		hash, SurfaceOwnerAPI, viewerID, now, ScopeRead, ScopeFull).Scan(&stored, &scope, &lastUsed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", core.ErrUnauthorized
	}
	if err != nil {
		return nil, "", err
	}
	if subtle.ConstantTimeCompare([]byte(stored), []byte(hash)) != 1 || !validOwnerAPIScope(scope) {
		return nil, "", core.ErrUnauthorized
	}
	copyViewer := *viewer
	copyViewer.IsOwner = true
	if pending && touch.now > lastUsed {
		lastUsed = touch.now
	}
	if now-lastUsed >= (30 * time.Second).Milliseconds() {
		g.enqueueTouch(grantTouchKey{hash: hash, surface: SurfaceOwnerAPI}, grantTouch{viewerID: viewerID, now: now, expires: ownerAPINoExpiry})
	}
	return &copyViewer, scope, nil
}

// ListOwnerAPI lists an owner's live owner API tokens, newest first, with
// last-used times that include touches not yet written. Revoke one with
// RevokeSurface(ctx, ownerID, SurfaceOwnerAPI, id).
func (g *Grants) ListOwnerAPI(ctx context.Context, ownerID int64) ([]OwnerAPIGrant, error) {
	// Read the queue before the rows, as Resolve does: a touch missing
	// from the queue has already reached the row.
	pending, _ := g.snapshotTouches()
	rows, err := g.db.QueryContext(ctx, `SELECT hash,client,scopes,created,last_used FROM identity_grants WHERE viewer_id=? AND surface=? AND revoked=0 AND expires>? ORDER BY created DESC, hash`, ownerID, SurfaceOwnerAPI, g.now().UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []OwnerAPIGrant{}
	for rows.Next() {
		var r OwnerAPIGrant
		if err := rows.Scan(&r.ID, &r.Name, &r.Scope, &r.Created, &r.LastUsed); err != nil {
			return nil, err
		}
		if touch, ok := pending[grantTouchKey{hash: r.ID, surface: SurfaceOwnerAPI}]; ok && touch.now > r.LastUsed {
			r.LastUsed = touch.now
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
