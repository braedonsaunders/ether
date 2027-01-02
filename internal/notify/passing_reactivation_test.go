package notify

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPassingDelayedMembershipReloadKeepsPushDevice(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	testPushGrants(t, db)
	exec := func(q string) {
		t.Helper()
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	exec("UPDATE auth_users SET plex_id=100,origin='friend',active=1,owner_enabled=1,plex_shared=1 WHERE id=1")
	exec("INSERT INTO viewer_push_subscriptions(endpoint_hash,viewer_id,subscription,created_at,grant_hash) VALUES('device',1,'fixture',0,'fixture')")
	exec("UPDATE auth_users SET active=0,plex_shared=0 WHERE id=1")
	check := func(want int) {
		t.Helper()
		var n int
		if err := db.QueryRow("SELECT COUNT(*) FROM viewer_push_subscriptions WHERE viewer_id=1").Scan(&n); err != nil || n != want {
			t.Fatalf("got %d devices, want %d: %v", n, want, err)
		}
	}
	check(1)
	follower, err := auth.New(ctx, db, auth.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer follower.Close()
	leader, err := auth.New(ctx, db, auth.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer leader.Close()
	if err := leader.SyncFriends(ctx, []plextv.Friend{{PlexID: 100, Username: "alice", AllLibs: true}}); err != nil {
		t.Fatal(err)
	}
	if _, err := leader.ActiveUser(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := follower.ActiveUser(ctx, 1); err == nil {
		t.Fatal("expected follower to await reload")
	}
	p := &ViewerPush{Notifications: New(db, Options{}), Preferences: &ViewerAlerts{DB: db, Active: follower.ActiveUser}, Allowed: func(context.Context, *core.User, core.RatingKey) (bool, error) { return false, nil }}
	if err := p.Drain(ctx); err != nil {
		t.Fatal(err)
	}
	check(1)
	if err := p.DeliverLiveEventAlert(ctx, 1, core.LiveEventAlert{ID: "live"}); err != nil {
		t.Fatal(err)
	}
	check(1)

	// The follower still refuses. Only a stored owner decision or a
	// missing account should remove a remaining subscription.
	exec("UPDATE auth_users SET origin='validated',active=0,plex_shared=0,plex_recheck=NULL WHERE id=1")
	if err := p.Drain(ctx); err != nil {
		t.Fatal(err)
	}
	check(1)
	exec("UPDATE auth_users SET plex_id=NULL,origin='sign_in',active=1 WHERE id=1")
	if err := p.Deliver(ctx, 1, "local", Event{At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	check(1)
	// Pause a viewer whose share was already absent. No new active
	// transition fires the deactivation trigger in this case.
	exec("UPDATE auth_users SET plex_id=100,origin='validated',active=0,plex_shared=0 WHERE id=1")
	check(1)
	exec("UPDATE auth_users SET owner_enabled=0 WHERE id=1")
	if err := p.Drain(ctx); err != nil {
		t.Fatal(err)
	}
	check(0)
	exec("DELETE FROM auth_users WHERE id=1")
	exec("INSERT INTO viewer_push_subscriptions(endpoint_hash,viewer_id,subscription,created_at,grant_hash) VALUES('orphan',1,'fixture',0,'fixture')")
	if err := p.Deliver(ctx, 1, "removed", Event{At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	check(0)
}
