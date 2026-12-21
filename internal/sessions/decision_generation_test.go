package sessions

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A stale node can still hold the old decision in memory. Both its stop and
// its refresh must preserve the newer generation committed by another node.
func TestDecisionGenerationAcrossNodes(t *testing.T) {
	db := store.OpenTest(t)
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()
	now := time.Now()
	clock := func() time.Time { return now }
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	a := NewDecisionArms(ctx, db, clock, "a", logger, &wg)
	b := NewDecisionArms(ctx, db, clock, "b", logger, &wg)
	old := DecisionOwner{ID: "public-player", UserID: 1, ClientID: "tv", SessionID: "player", Generation: "old-encoder"}
	fresh := old
	fresh.Generation = "new-encoder"
	key := core.MovieKey(1)
	a.Arm(old, key)
	b.Arm(fresh, key)
	if a.Current(old, key) || !a.Current(fresh, key) {
		t.Fatal("stale node failed to read committed generation")
	}
	a.Disarm(old, key)
	a.Refresh(now)
	a.ClearOwn() // A stale refresh must not transfer ownership of the new row.
	if !a.Armed(fresh, key) || !b.Armed(fresh, key) || !a.Current(fresh, key) || a.Stopped(fresh, key) {
		t.Fatal("old stop or refresh revoked new generation")
	}
	b.Disarm(fresh, key)
	a.Refresh(now)
	b.Refresh(now)
	if a.Armed(fresh, key) || b.Armed(fresh, key) {
		t.Fatal("current stop did not revoke its generation")
	}
	if !a.Stopped(fresh, key) || a.Stopped(old, key) {
		t.Fatal("stop not recorded against its own generation only")
	}
	if !a.Armed(fresh, 0) {
		t.Fatal("stop erased the decision-seen latch")
	}
}

func TestDecisionArmPublicationLeavesExpiryCleanupToJanitor(t *testing.T) {
	db := store.OpenTest(t)
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()
	now := time.Now()
	clock := func() time.Time { return now }
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	a := NewDecisionArms(ctx, db, clock, "a", logger, &wg)
	b := NewDecisionArms(ctx, db, clock, "b", logger, &wg)
	owner := DecisionOwner{ID: "public-player", UserID: 1, ClientID: "tv", SessionID: "player", Generation: "encoder"}
	oldOwner := DecisionOwner{ID: "previous-player", UserID: 1, ClientID: "tv", SessionID: "previous", Generation: "previous-encoder"}
	expired, fresh, probe := core.MovieKey(1), core.MovieKey(2), core.MovieKey(3)
	a.Arm(oldOwner, expired)
	now = now.Add(4 * time.Minute)

	a.Arm(owner, fresh)
	probeOwner := owner
	probeOwner.Probe = true
	a.Arm(probeOwner, probe)
	if !b.Armed(owner, fresh) || b.Armed(oldOwner, expired) || b.Armed(probeOwner, probe) {
		t.Fatal("GET publication, expiry, or HEAD visibility was incorrect on the peer")
	}

	count := func(key core.RatingKey) int {
		t.Helper()
		var n int
		if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM plex_decision_arms WHERE title_key=?`, key).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := count(expired); n != 1 {
		t.Fatalf("expired rows after publication = %d, want 1 pending janitor cleanup", n)
	}
	a.Refresh(now)
	if n := count(expired); n != 0 || !b.Armed(owner, fresh) || !b.Armed(probeOwner, probe) {
		t.Fatalf("janitor left %d expired rows or failed to refresh peer authorization", n)
	}
}

func TestPlexNegotiationOnlyPublishesOnStartOrStop(t *testing.T) {
	db := store.OpenTest(t)
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	a := NewDecisionArms(ctx, db, time.Now, "a", logger, &wg)
	b := NewDecisionArms(ctx, db, time.Now, "b", logger, &wg)
	player := DecisionOwner{ID: "public-player", UserID: 1, ClientID: "tv", SessionID: "player", Generation: "encoder", Negotiating: true}
	key := core.MovieKey(1)
	a.Arm(player, key)
	a.Refresh(time.Now())
	if !a.Armed(player, key) || b.Armed(player, key) {
		t.Fatal("undelivered decision should be known only to the serving node")
	}
	a.Promote(player, key)
	if !b.Armed(player, key) {
		t.Fatal("start did not publish authorization to the peer")
	}

	key = core.MovieKey(2)
	a.Arm(player, key)
	a.Disarm(player, key)
	a.Promote(player, key)
	if !b.Stopped(player, key) || b.Armed(player, key) {
		t.Fatal("stop before start did not publish a tombstone to the peer")
	}
}
