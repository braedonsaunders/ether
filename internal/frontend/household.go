package frontend

import (
	"context"
	"time"
)

// HouseholdMember is one profile of a signed-in viewer's household.
type HouseholdMember struct {
	Viewer      *Viewer
	PINRequired bool
}

// HouseholdIdentity lets one signed-in viewer use the other profiles of its
// viewer groups under the rules of the Vela profile switcher. A profile that
// must have a PIN and has none is not offered to the group.
type HouseholdIdentity interface {
	// HouseholdMembers lists the viewer first, then the profiles it may open.
	// It is empty when this server does not switch profiles.
	HouseholdMembers(ctx context.Context, viewer int64) ([]HouseholdMember, error)
	// HouseholdViewer returns target when anchor may open it now, otherwise
	// ErrNotFound. A target with a PIN needs the approval OpenHouseholdProfile
	// gave for that PIN, otherwise ErrProfilePINRequired. Both viewers must
	// still have access at their sign-in provider.
	HouseholdViewer(ctx context.Context, anchor, target int64, approval string) (*Viewer, error)
	// OpenHouseholdProfile checks target's PIN with the switcher's attempt
	// budget and returns an approval that every server of a cluster accepts
	// until expires, the PIN changes or anchor may no longer open target.
	OpenHouseholdProfile(ctx context.Context, anchor, target int64, pin, device string) (approval string, expires time.Time, err error)
}
