package identity

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

const householdShared = `EXISTS (
 SELECT 1 FROM vela_profile_group_members a
 JOIN vela_profile_group_members b ON b.group_id=a.group_id
 WHERE a.viewer_id=? AND b.viewer_id=?)`

// HouseholdMembers lists the active viewers sharing a profile group with viewer.
func (g *Grants) HouseholdMembers(ctx context.Context, viewer int64) ([]frontend.Profile, error) {
	rows, err := g.db.QueryContext(ctx, `SELECT DISTINCT u.id FROM auth_users u
	 JOIN vela_profile_group_members b ON b.viewer_id=u.id
	 JOIN vela_profile_group_members a ON a.group_id=b.group_id AND a.viewer_id=?
	 WHERE u.active=1 AND u.origin<>'dlna_guest'`, viewer)
	if err != nil {
		return nil, err
	}
	ids := []int64{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		ids = []int64{viewer}
	}
	out := make([]frontend.Profile, 0, len(ids))
	for _, id := range ids {
		u, err := g.viewers.ActiveUser(ctx, id)
		if err != nil {
			continue
		}
		pin, err := g.ProfilePINSet(ctx, id)
		if err != nil {
			return nil, err
		}
		out = append(out, frontend.Profile{ID: id, Name: frontend.ViewerDisplayName(u), PINRequired: pin})
	}
	return out, nil
}

// HouseholdViewer returns target and its current PIN's identity when it
// shares a profile group with anchor.
func (g *Grants) HouseholdViewer(ctx context.Context, anchor, target int64) (*core.User, string, error) {
	if anchor <= 0 || target <= 0 {
		return nil, "", core.ErrNotFound
	}
	if anchor != target {
		var shared bool
		if err := g.db.QueryRowContext(ctx, `SELECT `+householdShared, anchor, target).Scan(&shared); err != nil {
			return nil, "", err
		}
		if !shared {
			return nil, "", core.ErrNotFound
		}
	}
	pin, err := g.profilePINIdentity(ctx, target)
	if err != nil {
		return nil, "", err
	}
	v, err := g.viewers.ActiveUser(ctx, target)
	return v, pin, err
}

// CheckHouseholdPIN checks target's existing profile PIN. The identity is
// read first: a PIN changed during the check yields one that no longer matches.
func (g *Grants) CheckHouseholdPIN(ctx context.Context, target int64, pin, device string) (string, error) {
	identity, err := g.profilePINIdentity(ctx, target)
	if err != nil {
		return "", err
	}
	return identity, CheckLivePIN(ctx, g.db, target, core.LivePIN{PIN: pin, Device: device})
}

// profilePINIdentity digests the stored hash, whose salt is new each time a
// PIN is set. The row's revision restarts when a PIN is removed and set again.
func (g *Grants) profilePINIdentity(ctx context.Context, viewer int64) (string, error) {
	var hash string
	err := g.db.QueryRowContext(ctx, `SELECT password_hash FROM vela_profile_pins WHERE viewer_id=?`, viewer).Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(hash))
	return hex.EncodeToString(sum[:]), nil
}
