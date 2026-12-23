package keep

import (
	"fmt"
	"testing"
)

// A freeze warns while a configured provider uses the account, by the key it
// has now. It outlives the provider's removal, and warns again when the
// account comes back.
func TestAttentionForAccountsInUse(t *testing.T) {
	ctx := t.Context()
	s, db, clock := newTestStore(t)
	use := func(provider, credential, account string) {
		t.Helper()
		check(t, s.RememberAccount(ctx, provider, credential, account, func() bool { return true }))
	}
	use("p", "first", "a")
	for i := 1; i <= 3; i++ {
		trackedCopy(t, s, i, "p", "a", fmt.Sprint(i))
	}
	clock.db = clock.db.Add(accountInterval)
	check(t, s.CompleteRead(ctx, must(s.StartRead(ctx, "p", "a")), observed(nil)))
	for _, step := range []struct {
		name       string
		change     func()
		configured map[string]string
		frozen     bool
	}{
		{"in use", func() {}, map[string]string{"p": "first"}, true},
		{"provider removed", func() {}, map[string]string{"q": "other"}, false},
		{"no provider left", func() {}, map[string]string{}, false},
		{"credentials not known", func() {}, nil, true},
		{"new key, account not read yet", func() {}, map[string]string{"p": "second"}, false},
		{"new key of the same account", func() { use("p", "second", "a") }, map[string]string{"p": "second"}, true},
		{"another account", func() { use("p", "third", "b") }, map[string]string{"p": "third"}, false},
		{"another account, credentials not known", func() {}, nil, false},
		{"a second provider on the account", func() { use("q", "fourth", "a") }, map[string]string{"p": "third", "q": "fourth"}, true},
		{"back on the account", func() { use("p", "first", "a") }, map[string]string{"p": "first"}, true},
	} {
		step.change()
		if _, frozen, err := s.AttentionFor(ctx, step.configured); err != nil || frozen != step.frozen {
			t.Errorf("%s: frozen %t, want %t, %v", step.name, frozen, step.frozen, err)
		}
	}
	var stored int
	check(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_account_freezes`).Scan(&stored))
	if stored != 1 {
		t.Errorf("%d freezes stored, want 1", stored)
	}
}
