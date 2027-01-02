package cluster

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// After a minute without the database every row is a minute old. A node that
// reads them before its peers have written again must not take them for dead.
func TestPeersSurviveDatabaseReturn(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	node := func(id string) *Postgres {
		p, err := NewPostgres(Options{DB: db, Local: Local{Identity: Identity{NodeID: id}}, Logger: discardLogger()})
		if err != nil {
			t.Fatal(err)
		}
		if err := p.beat(ctx); err != nil {
			t.Fatal(err)
		}
		return p
	}
	a, _, _ := node("a"), node("peer"), node("dead")
	live := func(id string) bool {
		t.Helper()
		all, err := a.AllNodes(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range all {
			if n.ID == id {
				return n.Live
			}
		}
		t.Fatalf("no node %s", id)
		return false
	}
	age := func(id string, by time.Duration) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `UPDATE cluster_nodes SET last_seen=last_seen-? WHERE id=?`, by.Milliseconds(), id); err != nil {
			t.Fatal(err)
		}
	}
	// "dead" was gone long before the database.
	age("dead", 2*time.Minute)
	if live("dead") || !live("peer") {
		t.Fatal("before the outage: want only the peer live")
	}
	age("peer", time.Minute)
	age("dead", time.Minute)
	if live("peer") {
		t.Fatal("a silent peer must be dead while this node's own heartbeat works")
	}
	a.mu.Lock()
	a.beatReceipt = a.beatReceipt.Add(-time.Minute)
	a.mu.Unlock()
	if !live("peer") || live("dead") {
		t.Fatal("own heartbeat overdue: the peer's age proves nothing, the dead one's does")
	}
	if err := a.beat(ctx); err != nil {
		t.Fatal(err)
	}
	if !live("peer") || live("dead") {
		t.Fatal("just back: the peer has not had its turn yet")
	}
	a.mu.Lock()
	a.silentUntil = time.Now()
	a.mu.Unlock()
	if live("peer") {
		t.Fatal("a peer that stays silent after its turn is dead")
	}
}
