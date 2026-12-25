package identity

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// OwnerViewClient names a viewer page session the server owner opened from
// the console. Use never extends it.
const OwnerViewClient = "Ether console (server owner)"

// OwnerViewTTL is how long a viewer page session the owner opened lasts.
const OwnerViewTTL = 30 * time.Minute

// IssueOwnerView issues a viewer page ("viewer-portal") session for viewerID
// that the server owner opened. It ends OwnerViewTTL after issue, however
// often it is used, and shows in the viewer's devices as OwnerViewClient.
func (g *Grants) IssueOwnerView(ctx context.Context, viewerID int64) (string, error) {
	token, err := g.issue(ctx, viewerID, nil, "viewer-portal", core.Device{Client: OwnerViewClient}, false, false, "", "", "")
	if err != nil {
		return "", err
	}
	hash, _ := grantHash(token)
	expires := g.now().Add(OwnerViewTTL).UnixMilli()
	if _, err = g.db.ExecContext(ctx, `UPDATE identity_grants SET expires=? WHERE hash=? AND expires>?`, expires, hash, expires); err != nil {
		_ = g.RevokeGrant(ctx, viewerID, hash)
		return "", err
	}
	return token, nil
}

// RevokeOwnerView ends a viewer page session the owner opened for viewerID.
// Other credentials are left alone.
func (g *Grants) RevokeOwnerView(ctx context.Context, viewerID int64, token string) error {
	hash, ok := grantHash(token)
	if !ok {
		return core.ErrUnauthorized
	}
	row, err := g.readGrant(ctx, "viewer-portal", hash)
	if err != nil {
		return err
	}
	if row.viewerID != viewerID || row.device.Client != OwnerViewClient {
		return core.ErrUnauthorized
	}
	return g.RevokeGrant(ctx, viewerID, hash)
}
