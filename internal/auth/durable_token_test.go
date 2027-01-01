package auth

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestNamedPlexTokensFollowTheLastRead(t *testing.T) {
	ctx := t.Context()
	s, err := New(ctx, store.OpenTest(t), Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	if err := s.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "server key"); err != nil {
		t.Fatal(err)
	}
	tv, phone, other := HashToken("tv key"), HashToken("phone key"), HashToken("account key")
	check := func(tvNamed, phoneNamed bool) {
		t.Helper()
		named, err := s.NamedPlexTokens(ctx, []string{tv, phone, other, ""})
		if err != nil {
			t.Fatal(err)
		}
		if named[tv] != tvNamed || named[phone] != phoneNamed || named[other] || named[""] {
			t.Fatalf("named = %v", named)
		}
	}
	// Each device of the owner has a credential of its own.
	tvKey, phoneKey := plextv.Friend{Owned: true, Token: "tv key"}, plextv.Friend{Owned: true, Token: "phone key"}
	if err := s.SyncObservedFriends(ctx, []plextv.Friend{tvKey, phoneKey}); err != nil {
		t.Fatal(err)
	}
	check(true, true)
	if err := s.SyncObservedFriends(ctx, []plextv.Friend{phoneKey}); err != nil {
		t.Fatal(err)
	}
	check(false, true)
}
