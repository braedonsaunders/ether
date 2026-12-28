package identity

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

const householdApprovalTTL = 30 * 24 * time.Hour

// householdEligible is the switcher's rule for a profile u of a household
// whose signed-in viewer is bound twice.
const householdEligible = ` u.active=1 AND u.origin<>'dlna_guest' AND (u.id=? OR (` + profileSwitchable + ` AND EXISTS (
 SELECT 1 FROM vela_profile_group_members a JOIN vela_profile_group_members b ON b.group_id=a.group_id
 WHERE a.viewer_id=? AND b.viewer_id=u.id)))`

// HouseholdMembers lists viewer, then the profiles its groups let it open.
func (g *Grants) HouseholdMembers(ctx context.Context, viewer int64) ([]frontend.HouseholdMember, error) {
	rows, err := g.db.QueryContext(ctx, `SELECT u.id,p.viewer_id IS NOT NULL FROM (
	 SELECT CAST(? AS BIGINT) AS id UNION
	 SELECT b.viewer_id FROM vela_profile_group_members a
	 JOIN vela_profile_group_members b ON b.group_id=a.group_id WHERE a.viewer_id=?
	) member JOIN auth_users u ON u.id=member.id
	LEFT JOIN vela_profile_pins p ON p.viewer_id=u.id WHERE`+householdEligible, viewer, viewer, viewer, viewer)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	pins := map[int64]bool{}
	for rows.Next() {
		var id int64
		var pin bool
		if err := rows.Scan(&id, &pin); err != nil {
			return nil, err
		}
		pins[id] = pin
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	members := make([]frontend.HouseholdMember, 0, len(pins))
	for id, pin := range pins {
		u, err := g.viewers.ActiveUser(ctx, id)
		if errors.Is(err, core.ErrNotFound) || errors.Is(err, core.ErrUnauthorized) {
			continue // disabled or removed since the list was read
		}
		if err != nil {
			return nil, err
		}
		members = append(members, frontend.HouseholdMember{Viewer: u, PINRequired: pin})
	}
	slices.SortFunc(members, func(a, b frontend.HouseholdMember) int {
		if (a.Viewer.ID == viewer) != (b.Viewer.ID == viewer) {
			if a.Viewer.ID == viewer {
				return -1
			}
			return 1
		}
		return cmp.Or(cmp.Compare(strings.ToLower(frontend.ViewerDisplayName(a.Viewer)), strings.ToLower(frontend.ViewerDisplayName(b.Viewer))),
			cmp.Compare(a.Viewer.ID, b.Viewer.ID))
	})
	return members, nil
}

// HouseholdViewer reads membership and the PIN on every call, so leaving the
// group or changing the PIN ends an approval at the next request.
func (g *Grants) HouseholdViewer(ctx context.Context, anchor, target int64, approval string) (*core.User, error) {
	pin, err := g.householdPIN(ctx, anchor, target)
	if err != nil {
		return nil, err
	}
	if pin != "" && !g.householdApproved(approval, anchor, target, pin) {
		return nil, frontend.ErrProfilePINRequired
	}
	if err := g.recheckHousehold(ctx, anchor, target); err != nil {
		return nil, err
	}
	return g.viewers.ActiveUser(ctx, target)
}

// OpenHouseholdProfile checks target's PIN. The PIN's identity is read first:
// a PIN changed during the check yields an approval that no longer matches.
func (g *Grants) OpenHouseholdProfile(ctx context.Context, anchor, target int64, pin, device string) (string, time.Time, error) {
	if g.sealer == nil {
		return "", time.Time{}, config.ErrSealedWithoutKey
	}
	current, err := g.householdPIN(ctx, anchor, target)
	if err != nil {
		return "", time.Time{}, err
	}
	if err := g.recheckHousehold(ctx, anchor, target); err != nil {
		return "", time.Time{}, err
	}
	if err := CheckLivePIN(ctx, g.db, target, core.LivePIN{PIN: pin, Device: device}); err != nil {
		return "", time.Time{}, err
	}
	expires := g.now().Add(householdApprovalTTL)
	approval, err := g.sealer.SealField(strconv.FormatInt(expires.UnixMilli(), 10), householdApprovalContext(anchor, target, current)...)
	if err != nil {
		return "", time.Time{}, err
	}
	if !config.IsSealed(approval) {
		return "", time.Time{}, config.ErrSealedWithoutKey
	}
	return approval, expires, nil
}

// householdPIN identifies target's PIN, or is empty when it has none. The
// stored hash has a new salt each time a PIN is set, so the same digits never
// give the same identity again. A target that anchor may not open is
// ErrNotFound.
func (g *Grants) householdPIN(ctx context.Context, anchor, target int64) (string, error) {
	if anchor <= 0 || target <= 0 {
		return "", core.ErrNotFound
	}
	var hash sql.NullString
	err := g.db.QueryRowContext(ctx, `SELECT p.password_hash FROM auth_users u
	 LEFT JOIN vela_profile_pins p ON p.viewer_id=u.id WHERE u.id=? AND`+householdEligible, target, anchor, anchor).Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) {
		return "", core.ErrNotFound
	}
	if err != nil || !hash.Valid {
		return "", err
	}
	sum := sha256.Sum256([]byte(hash.String))
	return hex.EncodeToString(sum[:]), nil
}

func (g *Grants) recheckHousehold(ctx context.Context, anchor, target int64) error {
	if anchor != target {
		if err := g.RecheckSignIn(ctx, anchor); err != nil {
			return err
		}
	}
	return g.RecheckSignIn(ctx, target)
}

// An approval is sealed with the credential key that the servers of a cluster
// share, and bound to both viewers and the PIN that was entered.
func householdApprovalContext(anchor, target int64, pin string) []string {
	return []string{"household_profile", "approval", config.FieldContext(anchor), config.FieldContext(target), pin}
}

func (g *Grants) householdApproved(approval string, anchor, target int64, pin string) bool {
	if g.sealer == nil || !config.IsSealed(approval) {
		return false
	}
	plain, legacy, err := g.sealer.OpenField(approval, householdApprovalContext(anchor, target, pin)...)
	if err != nil || legacy {
		return false
	}
	expires, err := strconv.ParseInt(plain, 10, 64)
	return err == nil && g.now().UnixMilli() < expires
}
