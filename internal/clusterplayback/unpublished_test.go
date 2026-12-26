package clusterplayback

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/nodewire"
	"github.com/braedonsaunders/ether/internal/placement"
	"github.com/braedonsaunders/ether/internal/store"
)

// A server that died between its reservation and the start of the encoder left a claim
// that no worker ever acted on. Its silence frees nothing; a new boot of it does, and so
// does the owner who retires the old one.
func TestReservationOfARetiredServerIsFreed(t *testing.T) {
	for _, tc := range []struct {
		name string
		gone func(t *testing.T, s *placement.Service) error
	}{
		{"the owner retired it", func(t *testing.T, s *placement.Service) error {
			return s.RemoveTarget(t.Context(), placement.Target{NodeID: "c", Boot: "cb"}, "gone for good")
		}},
		{"another boot of it", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db := store.OpenTest(t)
			ledger := retentionLedger(t, db)
			r := &Runtime{o: Options{DB: db, Placement: ledger, HistoryCapacity: 8, Self: nodewire.Identity{Cluster: "cluster-a", NodeID: "alive", Boot: "1"}, Roles: config.NodeRoles{config.RoleServer},
				MemberRole: func(context.Context, nodewire.Identity, config.NodeRole) error { return nil }}}
			reserveFor(t, ledger, "s1")
			retired := func() bool {
				t.Helper()
				if err := r.reconcileOrdinaryBootRetirements(ctx); err != nil {
					t.Fatal(err)
				}
				record, err := ledger.Lookup(ctx, "s1")
				if err != nil {
					t.Fatal(err)
				}
				var claims int
				if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM placement_claims`).Scan(&claims); err != nil || (claims == 0) != record.Retired {
					t.Fatalf("%d claims, retired %t: %v", claims, record.Retired, err)
				}
				return record.Retired
			}
			if _, err := db.ExecContext(ctx, `UPDATE placement_sessions SET deadline=1`); err != nil {
				t.Fatal(err)
			}
			if retired() {
				t.Fatal("an expired lease freed the claim")
			}
			// Another node or boot that is retired says nothing about this one.
			if err := ledger.RemoveTarget(ctx, placement.Target{NodeID: "c", Boot: "earlier"}, "an earlier boot"); err != nil {
				t.Fatal(err)
			}
			if retired() {
				t.Fatal("an earlier boot freed the claim")
			}
			if tc.gone != nil {
				if err := tc.gone(t, ledger); err != nil {
					t.Fatal(err)
				}
			} else if _, err := db.ExecContext(ctx, `INSERT INTO cluster_nodes(id,incarnation,started_at,last_seen) VALUES('c','next',1,1)`); err != nil {
				t.Fatal(err)
			}
			if !retired() {
				t.Fatal("the claim is still held")
			}
		})
	}
}
