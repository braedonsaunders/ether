package clusterplayback

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/placement"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPutRouteSkipsNoOpWritesWhenUnchanged(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)

	ledger, err := placement.New(db, placement.Options{MaxSessions: 16, MaxLease: time.Minute, LockTimeout: time.Second}, outputRetirementVerifier{})
	if err != nil {
		t.Fatal(err)
	}
	target := placement.Target{NodeID: "encoder", Boot: "boot"}
	if err := ledger.SetPool(ctx, "cpu", config.RoleTranscode, 2); err != nil {
		t.Fatal(err)
	}
	if err := ledger.SetTarget(ctx, target, config.NodeRoles{config.RoleTranscode}, map[config.NodeRole][]string{config.RoleTranscode: {"cpu"}}); err != nil {
		t.Fatal(err)
	}
	rec, err := ledger.Reserve(ctx, placement.Request{
		Session:    "steady-route",
		Operation:  "op-1",
		Controller: placement.Controller{ID: "controller", Boot: "boot"},
		Target:     target,
		Role:       config.RoleTranscode,
		Claims:     []placement.Claim{{Scope: "cpu", Units: 1}},
		Lease:      time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}

	r := &Runtime{o: Options{DB: db, Placement: ledger, ClockBoundKnown: true}}
	route := Route{Fence: rec.Fence, Viewer: 7, PlayID: "play-1"}
	if err := r.putRoute(ctx, route); err != nil {
		t.Fatal(err)
	}

	if _, err := db.ExecContext(ctx, `DELETE FROM clusterplayback_coordinators WHERE session=?`, route.Fence.Session); err != nil {
		t.Fatal(err)
	}
	if err := r.putRoute(ctx, route); err != nil {
		t.Fatalf("repair missing coordinator: %v", err)
	}
	if _, err := r.CurrentCoordinator(ctx, route.Fence.Session); err != nil {
		t.Fatalf("coordinator was not restored: %v", err)
	}

	// Fail deterministically if the steady-state path attempts either upsert.
	if store.DialectOf(db) == store.SQLite {
		for _, table := range []string{"clusterplayback_routes", "clusterplayback_coordinators"} {
			if _, err := db.ExecContext(ctx, "CREATE TRIGGER reject_"+table+" BEFORE INSERT ON "+table+" BEGIN SELECT RAISE(ABORT, 'unexpected upsert'); END"); err != nil {
				t.Fatal(err)
			}
		}
	}

	t.Run("ready", func(t *testing.T) {
		if err := r.putRoute(ctx, route); err != nil {
			t.Fatalf("unchanged putRoute: %v", err)
		}
	})
	t.Run("clock not ready", func(t *testing.T) {
		r.o.ClockReady = func() bool { return false }
		defer func() { r.o.ClockReady = nil }()
		if err := r.putRoute(ctx, route); err != ErrDenied {
			t.Fatalf("unchanged putRoute without a ready clock: got %v, want ErrDenied", err)
		}
	})
	t.Run("conflicting route", func(t *testing.T) {
		stale := route
		stale.Viewer = 99
		if err := r.putRoute(ctx, stale); err != ErrDenied {
			t.Fatalf("conflicting same-generation putRoute got %v, want ErrDenied", err)
		}
	})
}
