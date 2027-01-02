package app

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/problems"
	"github.com/braedonsaunders/ether/internal/store"
)

// Every server that is left sees a dead one stop checking in, and they share
// one database: that is one loss, and the next one is another.
func TestALostServerIsCountedOnce(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	report := func(observer string, lastSeen time.Time) {
		a, rec := newSystemEventsTestApp(t)
		self := cluster.Node{ID: observer, Live: true}
		gone := cluster.Node{ID: "gone", Name: "Third", Live: true, Incarnation: "first", LastSeen: lastSeen}
		fake := &fakeCluster{self: self, nodes: []cluster.Node{self, gone}, all: []cluster.Node{self, gone}}
		a.cluster = fake
		a.observeClusterMembership(ctx)
		fake.nodes = []cluster.Node{self}
		a.observeClusterMembership(ctx)
		problems.New(problems.Options{DB: db}).HandleEvent(ctx, rec.WaitFor(t, events.EventClusterNodeLost, 5*time.Second))
	}
	count := func() int {
		page, err := problems.New(problems.Options{DB: db}).List(ctx, problems.Query{Type: problems.TypeNodeLost})
		if err != nil || len(page.Items) != 1 {
			t.Fatalf("server losses: %d, %v; want one problem", len(page.Items), err)
		}
		return page.Items[0].Occurrences
	}

	died := time.Now().Add(-time.Hour)
	report("a", died)
	report("b", died)
	if got := count(); got != 1 {
		t.Fatalf("one loss seen by two servers counted %d times", got)
	}
	report("a", died.Add(30*time.Minute))
	report("b", died.Add(30*time.Minute))
	if got := count(); got != 2 {
		t.Fatalf("a second loss: counted %d, want 2", got)
	}
}
