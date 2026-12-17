package identity

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// OIDCProvider is the identity_links provider name for single sign-on
// identities. Their subject joins the issuer and the provider's sub claim,
// so the same person at two providers is two identities.
const OIDCProvider = "oidc"

// ErrIdentityLinked means the provider account already signs in as another
// viewer.
var ErrIdentityLinked = errors.New("identity: provider account is linked to another viewer")

// ErrNoMatch means automatic linking found no viewer, or more than one.
var ErrNoMatch = errors.New("identity: no single matching viewer")

func validOIDCSubject(subject string) bool {
	return subject != "" && len(subject) <= 1024 && !strings.ContainsAny(subject, "\x00\r\n")
}

// OIDCLink is a provider account linked to an active viewer.
type OIDCLink struct {
	ViewerID   int64
	IdentityID int64
	// Auto is set when Ether linked the account itself.
	Auto bool
}

// OIDCViewer resolves a verified single sign-on subject to an active viewer.
// Unknown subjects are refused with core.ErrUnauthorized.
func (l *Local) OIDCViewer(ctx context.Context, subject string) (OIDCLink, error) {
	if !validOIDCSubject(subject) {
		return OIDCLink{}, core.ErrUnauthorized
	}
	var link OIDCLink
	err := l.db.QueryRowContext(ctx, `SELECT l.viewer_id,l.id,l.oidc_auto FROM identity_links l JOIN auth_users u ON u.id=l.viewer_id
		WHERE l.provider=? AND l.subject=? AND u.active=1 AND u.origin NOT IN ('dlna_guest','sign_in')`, OIDCProvider, subject).
		Scan(&link.ViewerID, &link.IdentityID, &link.Auto)
	if errors.Is(err, sql.ErrNoRows) {
		return OIDCLink{}, core.ErrUnauthorized
	}
	return link, err
}

// LinkOIDC lets a verified provider account sign in as viewerID. The viewer
// made this link themselves, so it is an explicit link even if Ether had
// linked the same account automatically before. Linking the same account
// again refreshes its display name.
func (l *Local) LinkOIDC(ctx context.Context, viewerID int64, subject, display string) error {
	if viewerID <= 0 || !validOIDCSubject(subject) {
		return errors.New("identity: invalid single sign-on identity")
	}
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = lockRefreshViewer(ctx, tx, viewerID); err != nil {
		return err
	}
	if err = linkOIDC(ctx, tx, viewerID, subject, display, false); err != nil {
		return err
	}
	return tx.Commit()
}

func linkOIDC(ctx context.Context, tx *sql.Tx, viewerID int64, subject, display string, auto bool) error {
	result, err := tx.ExecContext(ctx, `INSERT INTO identity_links (viewer_id,provider,subject,display,verified_at,oidc_auto)
		SELECT id, ?, ?, ?, ?, ? FROM auth_users WHERE id=? AND active=1 AND origin NOT IN ('dlna_guest','sign_in')
		ON CONFLICT(provider, subject) DO UPDATE SET display=excluded.display, verified_at=excluded.verified_at,
			oidc_auto=excluded.oidc_auto
		WHERE identity_links.viewer_id=excluded.viewer_id`,
		OIDCProvider, subject, clipText(display, 128), time.Now().Unix(), store.BoolInt(auto), viewerID)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n == 1 {
		return nil
	}
	var linked int64
	err = tx.QueryRowContext(ctx, `SELECT viewer_id FROM identity_links WHERE provider=? AND subject=?`, OIDCProvider, subject).Scan(&linked)
	if err == nil && linked != viewerID {
		return ErrIdentityLinked
	}
	return core.ErrUnauthorized
}

func clipText(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		s = s[:n]
	}
	return s
}

// HasOIDC reports whether an active viewer can sign in with single sign-on.
func (l *Local) HasOIDC(ctx context.Context, viewerID int64) (bool, error) {
	var found bool
	err := l.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM identity_links WHERE viewer_id=? AND provider=?)`, viewerID, OIDCProvider).Scan(&found)
	return found, err
}

// AutoLinkOIDCEmail links a first-time provider account to the one viewer
// whose stored e-mail matches. The caller passes only an address the
// provider marked verified. The owner, viewers already linked at this issuer
// and ambiguous matches are never linked, and the link is marked automatic,
// so it never opens the console. The match is
// checked again under the viewer lock so two sign-ins cannot both claim the
// same viewer.
func (l *Local) AutoLinkOIDCEmail(ctx context.Context, issuer, email, subject, display string) (int64, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	if !validOIDCSubject(subject) || issuer == "" || !strings.HasPrefix(subject, issuer+"|") || email == "" {
		return 0, ErrNoMatch
	}
	id, err := matchOIDCEmail(ctx, l.db, issuer, email)
	if err != nil {
		return 0, err
	}
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if err = lockRefreshViewer(ctx, tx, id); err != nil {
		return 0, err
	}
	again, err := matchOIDCEmail(ctx, tx, issuer, email)
	if err != nil {
		return 0, err
	}
	if again != id {
		return 0, ErrNoMatch
	}
	if err = linkOIDC(ctx, tx, id, subject, display, true); err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

type queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// matchOIDCEmail finds the single active, non-owner viewer with this e-mail and no link at this issuer yet.
func matchOIDCEmail(ctx context.Context, db queryer, issuer, email string) (int64, error) {
	rows, err := db.QueryContext(ctx, `SELECT u.id FROM auth_users u
		WHERE u.active=1 AND u.is_owner=0 AND u.origin NOT IN ('dlna_guest','sign_in')
		AND LOWER(u.email)=?
		AND NOT EXISTS (SELECT 1 FROM identity_links o WHERE o.viewer_id=u.id AND o.provider=? AND o.subject LIKE ? ESCAPE '\')
		LIMIT 2`, email, OIDCProvider, likePrefix(issuer+"|"))
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return 0, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(ids) != 1 {
		return 0, ErrNoMatch
	}
	return ids[0], nil
}

func likePrefix(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s) + "%"
}

// ProvisionOIDCViewer creates an active viewer (never an owner) for a
// provider account and links it, in one transaction. The viewer also gets a
// local sign-in name without a password (the provider username, made
// unique), so it can later set a password for apps that need one.
func (l *Local) ProvisionOIDCViewer(ctx context.Context, subject, display, username, title, email string) (int64, error) {
	if !validOIDCSubject(subject) {
		return 0, errors.New("identity: invalid single sign-on identity")
	}
	base := provisionName(username, email)
	if strings.TrimSpace(title) == "" {
		title = base
	}
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	name := ""
	for i := 1; i <= 50 && name == ""; i++ {
		candidate := base
		if i > 1 {
			candidate = fmt.Sprintf("%s%d", base, i)
		}
		var taken int
		if err := tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM identity_links WHERE provider='local' AND LOWER(subject)=LOWER(?))
			+ (SELECT count(*) FROM auth_users WHERE LOWER(username)=LOWER(?))`, candidate, candidate).Scan(&taken); err != nil {
			return 0, err
		}
		if taken == 0 {
			name = candidate
		}
	}
	if name == "" {
		return 0, ErrUsernameExists
	}
	now := time.Now().Unix()
	var id int64
	if err = tx.QueryRowContext(ctx, `INSERT INTO auth_users(plex_id,username,title,email,is_owner,active,origin,created_at,updated_at) VALUES(NULL,?,?,?,0,1,'local',?,?) RETURNING id`,
		name, clipText(title, 128), clipText(email, 320), now, now).Scan(&id); err != nil {
		return 0, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO identity_links(viewer_id,provider,subject,display,verified_at,password_hash) VALUES(?,'local',?,?,?,'')`, id, name, name, now); err != nil {
		return 0, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO identity_links(viewer_id,provider,subject,display,verified_at,oidc_auto) VALUES(?,?,?,?,?,1)`, id, OIDCProvider, subject, clipText(display, 128), now); err != nil {
		return 0, err
	}
	if err = tx.Commit(); err != nil {
		return 0, err
	}
	l.emitViewerCreated(id, name, "local", "oidc")
	return id, nil
}

// provisionName derives a sign-in name from the provider username or the
// e-mail's local part: lower case letters, digits, dot, dash and underscore.
func provisionName(username, email string) string {
	src := strings.TrimSpace(username)
	if src == "" {
		src, _, _ = strings.Cut(strings.TrimSpace(email), "@")
	}
	var b strings.Builder
	for _, r := range strings.ToLower(src) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '-' || r == '_' {
			b.WriteRune(r)
		}
		if b.Len() >= 32 {
			break
		}
	}
	if b.Len() == 0 {
		return "viewer"
	}
	return b.String()
}

// UnlinkOIDC removes one of the viewer's single sign-on links and ends the
// sessions it signed in.
func (g *Grants) UnlinkOIDC(ctx context.Context, viewerID, identityID int64) error {
	tx, err := g.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = lockRefreshViewer(ctx, tx, viewerID); err != nil {
		return err
	}
	revoked, err := revokeGrants(ctx, tx, viewerID, "identity_id=?", "access_hash IN (SELECT hash FROM identity_grants WHERE identity_id=?)", identityID)
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM identity_links WHERE id=? AND viewer_id=? AND provider=?`, identityID, viewerID, OIDCProvider)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return core.ErrNotFound
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if revoked > 0 {
		g.gen.Add(1)
		g.emitRevoked(viewerID, "grant", "identity_unlinked")
	}
	return nil
}

// RevokeOIDCSessions ends every session that the provider account subject
// signed in, for back-channel logout. It reports how many it revoked.
func (g *Grants) RevokeOIDCSessions(ctx context.Context, subject string) (int, error) {
	if !validOIDCSubject(subject) {
		return 0, nil
	}
	var viewerID, identityID int64
	err := g.db.QueryRowContext(ctx, `SELECT viewer_id,id FROM identity_links WHERE provider=? AND subject=?`, OIDCProvider, subject).Scan(&viewerID, &identityID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return g.revoke(ctx, viewerID, "grant", "oidc_logout", "identity_id=?", "access_hash IN (SELECT hash FROM identity_grants WHERE identity_id=?)", identityID)
}
