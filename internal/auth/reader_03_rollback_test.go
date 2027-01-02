package auth

import (
	"testing"
)

func TestReader03RecheckAfterRollback(t *testing.T) {
	s, v, c := setup(t)
	defer s.Close()
	ctx := t.Context()
	u, err := s.Authenticate(ctx, "home-user")
	if err != nil {
		t.Fatal(err)
	}
	// The beta.1 statement, with the new column left as the new version wrote it.
	r, err := s.db.ExecContext(ctx, "UPDATE auth_users SET active=0, plex_shared=0 WHERE id=? AND origin=? AND is_owner=0 AND active=1", u.ID, originValidated)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := r.RowsAffected(); n != 1 || err != nil {
		t.Fatalf("setup: affected %d err=%v", n, err)
	}
	re, err := New(ctx, s.db, Options{Validator: v, Now: c.now})
	if err != nil {
		t.Fatal(err)
	}
	defer re.Close()
	prev := v.hasCalls.Load()
	if got, err := re.Authenticate(ctx, "home-user"); err != nil || got == nil || got.ID != u.ID {
		t.Errorf("still locked out: %v, HasServer calls=%d, share=%v", err, v.hasCalls.Load()-prev, v.access["home-user"])
	}
}
