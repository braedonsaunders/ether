package auth

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestFriendTokenConfirmation(t *testing.T) {
	ctx, db, c := t.Context(), store.OpenTest(t), newClock()
	start := func() *Service {
		s, err := New(ctx, db, Options{Now: c.now})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.Close)
		return s
	}
	s := start()
	if err := s.BootstrapOwner(ctx, config.Plex{OwnerPlexID: 42, Token: "server"}); err != nil {
		t.Fatal(err)
	}
	peer := start()
	all := []plextv.Friend{{PlexID: 100, Token: "first", Sections: []string{"2"}}, {PlexID: 100, Token: "second", AllLibs: true}}
	observe := func(node *Service, list []plextv.Friend, pending bool) {
		t.Helper()
		if err := node.SyncObservedFriends(ctx, list); err != nil {
			t.Fatal(err)
		}
		due, err := node.FriendConfirmation(ctx)
		if err != nil || pending == due.IsZero() {
			t.Fatalf("pending=%v, due=%v err=%v", pending, due, err)
		}
	}
	check := func(node *Service, want bool) {
		t.Helper()
		u, err := node.Authenticate(ctx, "second")
		if (err == nil) != want || want && (len(u.AllowedLibraries) != 1 || u.AllowedLibraries[0] != 2) {
			t.Fatalf("second device access want %v, got %+v %v", want, u, err)
		}
	}
	observe(s, all, false)
	observe(s, all[:1], true)
	check(s, true)
	c.add(5 * time.Minute)
	observe(peer, all, false)
	observe(s, all[:1], true)
	check(s, true)
	uid := s.ActivePlexUserByPlexID(100).ID
	// beta.1 can see the token again without updating the pending mark.
	for _, token := range []string{"second", "temporary"} {
		if _, err := db.ExecContext(ctx, `INSERT INTO auth_tokens (token_hash, user_id, source, created_at) VALUES (?, ?, ?, ?)
			ON CONFLICT(token_hash) DO UPDATE SET user_id=excluded.user_id, source=excluded.source, created_at=excluded.created_at
			WHERE auth_tokens.source<>? AND (auth_tokens.user_id<>excluded.user_id OR auth_tokens.source<>excluded.source)`,
			HashToken(token), uid, sourceFriend, c.now().Unix(), sourceServer); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM auth_tokens WHERE source=? AND token_hash=?`, sourceFriend, HashToken("temporary")); err != nil {
		t.Fatal(err)
	}
	c.add(5 * time.Minute)
	s = start()
	observe(s, all[:1], true)
	check(s, true)
	c.add(5 * time.Minute)
	if _, err := db.ExecContext(ctx, "UPDATE auth_users SET plex_id=43 WHERE is_owner=1"); err != nil {
		t.Fatal(err)
	}
	observe(peer, all[:1], true)
	check(peer, true)
	c.add(299 * time.Second)
	observe(peer, all[:1], true)
	check(peer, true)
	c.add(time.Second)
	observe(s, all[:1], false)
	check(s, false)

	observe(s, all, false)
	observe(s, all[:1], true)
	if err := s.SyncFriends(ctx, all[:1]); err != nil {
		t.Fatal(err)
	}
	observe(s, all[:1], false)
	check(s, false)
	observe(s, all, false)
	observe(s, all[:1], true)
	if err := s.SetOwnerEnabled(ctx, uid, false); err != nil {
		t.Fatal(err)
	}
	check(s, false)
	if err := s.SetOwnerEnabled(ctx, uid, true); err != nil {
		t.Fatal(err)
	}
	observe(s, []plextv.Friend{}, true)
	c.add(5 * time.Minute)
	observe(s, []plextv.Friend{}, false)
	observe(s, all[:1], false)
	check(s, false)
}

func TestTokenMarkCleanupFailureAllowsStartup(t *testing.T) {
	s, _, _ := setup(t)
	defer s.Close()
	if _, err := s.db.Exec(`UPDATE auth_tokens SET plex_missing_owner=42, plex_missing_since=1 WHERE source='friend'`); err != nil {
		t.Fatal(err)
	}
	trigger := `CREATE TRIGGER fail_cleanup BEFORE UPDATE OF plex_missing_since ON auth_tokens `
	if store.DialectOf(s.db) == store.Postgres {
		if _, err := s.db.Exec(`CREATE FUNCTION fail_cleanup() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN RAISE EXCEPTION 'cleanup unavailable'; END; $$`); err != nil {
			t.Fatal(err)
		}
		trigger += `FOR EACH ROW EXECUTE FUNCTION fail_cleanup()`
	} else {
		trigger += `BEGIN SELECT RAISE(ABORT, 'cleanup unavailable'); END`
	}
	if _, err := s.db.Exec(trigger); err != nil {
		t.Fatal(err)
	}
	restarted, err := New(t.Context(), s.db, Options{})
	if err != nil {
		t.Fatal(err)
	}
	restarted.Close()
	var marked int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM auth_tokens WHERE plex_missing_since=1`).Scan(&marked); err != nil || marked == 0 {
		t.Fatalf("expected marks to survive failed cleanup, got %d, err %v", marked, err)
	}
}
