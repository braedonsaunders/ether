package identity

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.RegisterAfter("identity_password_resets", "auth")
	store.Register("identity_password_resets", 1, `CREATE TABLE identity_password_resets (
		viewer_id INTEGER PRIMARY KEY REFERENCES auth_users(id) ON DELETE CASCADE,
		hash TEXT NOT NULL UNIQUE,
		expires INTEGER NOT NULL
	);
	CREATE INDEX identity_password_resets_expiry ON identity_password_resets(expires);`)
	// A merge changes which account the link would open, so it ends the link.
	store.RegisterViewerTable("identity", "identity_password_resets", "viewer_id", store.ViewerMergeDrop)
}

// PasswordResetTTL is how long a reset link works.
const PasswordResetTTL = 24 * time.Hour

// ErrNoLocalSignIn means the viewer has no sign-in name whose password could
// be reset. An invite link sets up the first one.
var ErrNoLocalSignIn = errors.New("identity: viewer has no local sign-in")

// resetEligible matches viewers a reset link may be made for and used by. The
// owner is excluded: whoever holds a link takes over the account.
const resetEligible = `id=? AND active=1 AND is_owner=0 AND origin NOT IN ('dlna_guest','sign_in')`

// CreatePasswordReset returns the secret of a one-use link that lets a viewer
// choose a new password without the old one. A viewer has one link at a time,
// so a new one ends the last. The current password keeps working until the
// link is used.
func (l *Local) CreatePasswordReset(ctx context.Context, viewerID int64, now time.Time) (string, error) {
	username, err := l.LocalUsername(ctx, viewerID)
	if err != nil {
		return "", err
	}
	if username == "" {
		return "", ErrNoLocalSignIn
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	secret := base64.RawURLEncoding.EncodeToString(raw[:])
	hash, _ := secretHash(secret)
	res, err := l.db.ExecContext(ctx, `INSERT INTO identity_password_resets(viewer_id,hash,expires)
		SELECT id,?,? FROM auth_users WHERE `+resetEligible+`
		ON CONFLICT(viewer_id) DO UPDATE SET hash=excluded.hash,expires=excluded.expires`,
		hash, now.Add(PasswordResetTTL).UnixMilli(), viewerID)
	if err != nil {
		return "", err
	}
	if n, err := res.RowsAffected(); err != nil {
		return "", err
	} else if n != 1 {
		return "", core.ErrUnauthorized
	}
	return secret, nil
}

// PasswordResetUsername returns the sign-in name a live link resets, without
// using the link up.
func (l *Local) PasswordResetUsername(ctx context.Context, secret string, now time.Time) (string, error) {
	hash, ok := secretHash(secret)
	if !ok {
		return "", core.ErrUnauthorized
	}
	_, username, err := passwordResetTarget(ctx, l.db, hash, now)
	return username, err
}

func passwordResetTarget(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, hash string, now time.Time) (viewerID int64, username string, err error) {
	err = q.QueryRowContext(ctx, `SELECT r.viewer_id,i.subject FROM identity_password_resets r
		JOIN auth_users u ON u.id=r.viewer_id AND u.active=1 AND u.is_owner=0 AND u.origin NOT IN ('dlna_guest','sign_in')
		JOIN identity_links i ON i.viewer_id=r.viewer_id AND i.provider='local'
		WHERE r.hash=? AND r.expires>? ORDER BY i.id LIMIT 1`, hash, now.UnixMilli()).Scan(&viewerID, &username)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", core.ErrUnauthorized
	}
	return viewerID, username, err
}

// ResetPassword uses up a reset link and saves the new password. A password
// that is refused leaves the link usable.
func (l *Local) ResetPassword(ctx context.Context, secret, password string, now time.Time) (viewerID, identityID int64, username string, err error) {
	hash, ok := secretHash(secret)
	if !ok {
		return 0, 0, "", core.ErrUnauthorized
	}
	// Check the link first, so a made-up one never costs a password hash.
	if _, _, err = passwordResetTarget(ctx, l.db, hash, now); err != nil {
		return 0, 0, "", err
	}
	passwordHash, err := passwordHashForChange(ctx, "", "", password)
	if err != nil {
		return 0, 0, "", err
	}
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, "", err
	}
	defer tx.Rollback()
	// Deleting the row first takes the write lock, so only one use wins.
	err = tx.QueryRowContext(ctx, `DELETE FROM identity_password_resets WHERE hash=? AND expires>? RETURNING viewer_id`, hash, now.UnixMilli()).Scan(&viewerID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, "", core.ErrUnauthorized
	}
	if err != nil {
		return 0, 0, "", err
	}
	locked, err := tx.ExecContext(ctx, `UPDATE auth_users SET updated_at=updated_at WHERE `+resetEligible, viewerID)
	if err != nil {
		return 0, 0, "", err
	}
	if n, err := locked.RowsAffected(); err != nil {
		return 0, 0, "", err
	} else if n != 1 {
		return 0, 0, "", core.ErrUnauthorized
	}
	err = tx.QueryRowContext(ctx, `UPDATE identity_links SET password_hash=?
		WHERE id=(SELECT id FROM identity_links WHERE viewer_id=? AND provider='local' ORDER BY id LIMIT 1)
		RETURNING id,subject`, passwordHash, viewerID).Scan(&identityID, &username)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, "", core.ErrUnauthorized
	}
	if err != nil {
		return 0, 0, "", err
	}
	if err = tx.Commit(); err != nil {
		return 0, 0, "", err
	}
	return viewerID, identityID, username, nil
}
