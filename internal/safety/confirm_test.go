package safety

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/mediacheck"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestAdmittedPieceMayFinishAfterBedtime(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	if _, err := db.ExecContext(ctx, `INSERT INTO auth_users(id,username,title,active,created_at,updated_at) VALUES(2,'viewer','Viewer',1,0,0)`); err != nil {
		t.Fatal(err)
	}
	s, err := New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Put(ctx, 2, Policy{KidProfile: true, Timezone: "UTC", AllowedHours: []int{8}}); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)
	u := &core.User{ID: 2}
	if _, err := s.ConfirmAdmission(ctx, u, false, now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ConfirmAdmission(ctx, u, false, now); err == nil {
		t.Fatal("new play admitted after bedtime")
	}
	k := mediacheck.Keeper{Down: func() bool { return false }, Now: func() time.Time { return now }}
	k.Serve(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := s.ConfirmPlayback(r.Context(), u, false, now); err != nil {
			t.Fatal(err)
		}
		w.WriteHeader(200)
	}), httptest.NewRecorder(), httptest.NewRequest("GET", "/piece", nil), new(mediacheck.Play), "grant", false)
}

func TestConfirmPlaybackSeesDurableRestrictionBeforeCacheReload(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	users, err := auth.New(ctx, db, auth.Options{Now: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	if err := users.BootstrapOwner(ctx, config.Plex{OwnerPlexID: 7, OwnerUsername: "owner", Token: "server-token"}); err != nil {
		t.Fatal(err)
	}
	if err := users.SyncFriends(ctx, []plextv.Friend{{PlexID: 9, Username: "friend", Token: "friend-token", Sections: []string{"1"}}}); err != nil {
		t.Fatal(err)
	}
	friend, err := users.Authenticate(ctx, "friend-token")
	if err != nil {
		t.Fatal(err)
	}
	policy, err := New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	cached := *friend
	cached.AllowedLibraries = nil
	fresh, err := policy.ConfirmPlayback(ctx, &cached, false, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(fresh.AllowedLibraries) != 1 || fresh.AllowedLibraries[0] != 1 {
		t.Fatalf("fresh sections = %#v", fresh.AllowedLibraries)
	}
	writer, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()
	if _, err := writer.ExecContext(ctx, `UPDATE auth_users SET active=0 WHERE id=?`, friend.ID); err != nil {
		t.Fatal(err)
	}
	// Bound a regression that waits on the writer, which cannot commit
	// until this call returns. Uncommitted policy must stay invisible.
	playCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if _, err := policy.ConfirmAdmission(playCtx, friend, false, time.Now()); err != nil {
		t.Fatalf("restricted admission while writer holds a pending deactivation: %v", err)
	}
	if err := writer.Commit(); err != nil {
		t.Fatal(err)
	}
	// Keep using the viewer acquired before the update, as an in-flight
	// request would. Authenticating again would reload the auth cache.
	if _, err := policy.ConfirmPlayback(ctx, friend, false, time.Now()); err != core.PlaybackViewerInactive {
		t.Fatalf("deactivated viewer: %v", err)
	}
	if _, err := users.Authenticate(ctx, "friend-token"); !errors.Is(err, core.ErrUnauthorized) {
		t.Fatalf("deactivated viewer credential: %v", err)
	}
}

// Playback reads the viewer's libraries itself, so it must agree with the
// viewer record when the owner opens every library over a plex.tv share.
func TestConfirmPlaybackOpensAllLibrariesOverPlexShare(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	users, err := auth.New(ctx, db, auth.Options{Now: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	if err := users.SyncFriends(ctx, []plextv.Friend{{PlexID: 9, Username: "friend", Token: "friend-token", Sections: []string{"1"}}}); err != nil {
		t.Fatal(err)
	}
	friend, err := users.Authenticate(ctx, "friend-token")
	if err != nil {
		t.Fatal(err)
	}
	policy, err := New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	all := *friend
	all.AllowedLibraries = nil
	if err := users.UpdateUser(ctx, all); err != nil {
		t.Fatal(err)
	}
	fresh, err := policy.ConfirmPlayback(ctx, friend, false, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(fresh.AllowedLibraries) != 0 {
		t.Fatalf("playback still limited to %v", fresh.AllowedLibraries)
	}
}

func TestUnrestrictedConfirmSkipsStartupWrite(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	users, err := auth.New(ctx, db, auth.Options{Now: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	if err := users.BootstrapOwner(ctx, config.Plex{OwnerPlexID: 7, OwnerUsername: "owner", Token: "server-token"}); err != nil {
		t.Fatal(err)
	}
	owner, err := users.Authenticate(ctx, "server-token")
	if err != nil {
		t.Fatal(err)
	}
	policy, err := New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := policy.ConfirmPlayback(ctx, owner, false, time.Now()); err != nil {
		t.Fatal(err)
	}
	hold, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Rollback()
	if _, err := hold.Exec(`UPDATE viewer_policy_epoch SET generation=generation WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	// hold keeps the write lock until the test returns, so a confirm that
	// tried to write would block until this deadline and fail whatever its
	// length. The deadline only bounds that failure; it must leave room for
	// the epoch read, which opens a fresh SQLite connection (hold has the
	// idle one) and takes hundreds of milliseconds under -race on a loaded
	// runner.
	playCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	started := time.Now()
	fresh, err := policy.ConfirmPlayback(playCtx, owner, false, time.Now())
	if err != nil {
		t.Fatalf("confirm while startup holds the database: %v after %s", err, time.Since(started))
	}
	if fresh == nil || fresh.ID != owner.ID {
		t.Fatalf("viewer %#v", fresh)
	}
}
