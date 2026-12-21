package debrid

import (
	"context"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

// Scheduling targets a single listing entry. Its reading must carry the
// same authority, identity and lane as that entry in the full walk.
func TestKeepTargetAccount(t *testing.T) {
	kinds := append([]string{"plugin:fixture"}, config.DebridKinds...)
	for _, kind := range kinds {
		t.Run(kind, func(t *testing.T) {
			s, calls := obsService(t, kinds, nil)
			o := s.ObserveKeepAccount(t.Context(), "id-"+kind, obsClock)
			for name, n := range calls {
				if (n.Load() > 0) != (name == kind && slices.Contains(obsListingKinds, kind)) {
					t.Errorf("unexpected target %s (%d calls)", name, n.Load())
				}
			}
			if o.CanShowPresence() != slices.Contains(obsListingKinds, kind) || o.CanProveAbsence() != slices.Contains(obsAbsenceKinds, kind) {
				t.Fatalf("wrong authority, coverage %v", o.Coverage)
			}
		})
	}
}

func TestKeepInventoryReadingHook(t *testing.T) {
	s, _ := obsService(t, []string{"realdebrid"}, nil)
	var seen []Observation
	ctx := WithKeepReadings(t.Context(), obsClock, func(_ context.Context, o Observation) error { seen = append(seen, o); return nil })
	inv := s.KeepInventories(ctx)[0]
	inv.Refresh(ctx)
	s.ObserveKeepAccounts(ctx, obsClock)
	if len(seen) != 3 {
		t.Fatal("missing listing or refresh")
	}
	for _, o := range seen {
		if !o.CanShowPresence() || o.AccountFP != inv.Fingerprint || o.CredentialFP != inv.CredentialFP {
			t.Fatal("missing account identity")
		}
	}
}
