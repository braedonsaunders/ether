package keep

import (
	"fmt"
	"testing"
)

// A freeze of an account the server no longer uses must not warn for good.
func TestAttentionAfterAccountSwap(t *testing.T) {
	ctx := t.Context()
	s, _, clock := newTestStore(t)
	check(t, s.RememberAccount(ctx, "p", "first", "a", func() bool { return true }))
	for i := 1; i <= 3; i++ {
		trackedCopy(t, s, i, "p", "a", fmt.Sprint(i))
	}
	for range 2 {
		clock.db = clock.db.Add(accountInterval)
		check(t, s.CompleteRead(ctx, must(s.StartRead(ctx, "p", "a")), observed(nil)))
	}
	show := func(when string) bool {
		_, frozen, err := s.Attention(ctx)
		t.Logf("%s: frozen=%v err=%v", when, frozen, err)
		return frozen
	}
	show("all three missing twice")
	check(t, s.RememberAccount(ctx, "p", "second", "b", func() bool { return true }))
	if show("after a swap to another account") {
		t.Error("the old account's freeze still warns, and no reading will ever end it")
	}
}
