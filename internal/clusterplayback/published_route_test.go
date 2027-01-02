package clusterplayback

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/nodewire"
)

// After this server publishes a new generation, a database that goes silent
// leaves it with the new route and no record of the old one. A renewal of the
// same generation drops nothing.
func TestPublishedGenerationReplacesWhatWasKept(t *testing.T) {
	ctx := t.Context()
	db := openFixtureDB(t)
	ledger := retentionLedger(t, db)
	self := nodewire.Identity{Cluster: "c", NodeID: "n", Boot: "b"}
	silent := false
	r := &Runtime{o: Options{DB: db, Placement: ledger, Self: self, DatabaseSilent: func() bool { return silent }}}
	rec := reserveFor(t, ledger, "s")
	first := Route{Fence: rec.Fence, Source: self, Viewer: 1, PlayID: "play", Revision: "r"}
	publish := func(route Route) {
		t.Helper()
		if err := r.putRoute(ctx, route); err != nil {
			t.Fatal(err)
		}
	}
	publish(first)
	if _, err := r.heldRoute(ctx, "s"); err != nil {
		t.Fatal(err)
	}
	r.kept.Store("record/s", keptAnswer{value: rec, read: time.Now()})

	publish(first)
	for _, key := range []string{"route/s", "record/s"} {
		if _, ok := r.kept.Load(key); !ok {
			t.Fatalf("a renewal dropped %s", key)
		}
	}

	next := first
	next.Fence.Generation++
	publish(next)
	silent = true
	if got, err := r.heldRoute(ctx, "s"); err != nil || got.Fence != next.Fence {
		t.Fatalf("the old route stands after the new one was published: %+v %v", got.Fence, err)
	}
	if _, ok := r.kept.Load("record/s"); ok {
		t.Fatal("the old execution's record is still kept")
	}
}
