package auth

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/plextv"
)

func TestPendingShareCacheAfterReload(t *testing.T) {
	for _, mode := range []string{"reload", "shared", "enabled"} {
		t.Run(mode, func(t *testing.T) {
			s, v, _ := setup(t)
			defer s.Close()
			ctx := t.Context()
			u, err := s.Authenticate(ctx, "home-user")
			if err != nil {
				t.Fatal(err)
			}
			v.accounts["second"] = v.accounts["home-user"]
			if _, err := s.Authenticate(ctx, "second"); err == nil {
				t.Fatal("unverified second device admitted")
			}
			before, proofs := v.calls.Load(), v.hasCalls.Load()
			switch mode {
			case "reload":
				err = s.reload(ctx)
			case "shared":
				err = s.SyncObservedFriends(ctx, []plextv.Friend{{PlexID: u.PlexID, Token: "shared-token"}})
			case "enabled":
				if err = s.SetOwnerEnabled(ctx, u.ID, false); err == nil {
					err = s.SetOwnerEnabled(ctx, u.ID, true)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			v.access["second"] = true
			got, err := s.Authenticate(ctx, "second")
			if mode == "reload" {
				if err == nil || v.calls.Load() != before || v.hasCalls.Load() != proofs {
					t.Fatalf("reload discarded denial, account calls=%d resource calls=%d err=%v", v.calls.Load()-before, v.hasCalls.Load()-proofs, err)
				}
			} else if err != nil || got.ID != u.ID {
				t.Fatalf("second device still denied after %s: %v", mode, err)
			}
		})
	}
}
