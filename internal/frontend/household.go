package frontend

import "context"

// HouseholdIdentity lets one signed-in viewer use the other profiles of its
// viewer groups, as the Vela profile switcher does. Members are the viewers
// that share a group with the signed-in viewer, the viewer included.
type HouseholdIdentity interface {
	// HouseholdMembers lists the viewer's household, or only the viewer when
	// it belongs to no group. PINRequired is true when a profile PIN is set.
	HouseholdMembers(ctx context.Context, viewer int64) ([]Profile, error)
	// HouseholdViewer returns target when it is active and shares a group
	// with anchor; otherwise ErrNotFound. pin identifies target's current PIN
	// without revealing it, and is empty when none is set. It is never the
	// same again once the PIN is changed or removed, even for the same digits.
	HouseholdViewer(ctx context.Context, anchor, target int64) (v *Viewer, pin string, err error)
	// CheckHouseholdPIN checks target's profile PIN with the switcher's
	// attempt budget, and identifies the PIN it accepted as HouseholdViewer
	// does.
	CheckHouseholdPIN(ctx context.Context, target int64, pin, device string) (string, error)
}
