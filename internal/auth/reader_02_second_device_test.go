package auth

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/plextv"
)

func TestReader02PartialListKeepsSecondDevice(t *testing.T) {
	s, _, _ := setup(t)
	defer s.Close()
	ctx := t.Context()
	fs := []plextv.Friend{{PlexID: 100, Username: "alice", Token: "alice-access"}, {PlexID: 100, Username: "alice", Token: "alice-other"}}
	if err := s.SyncObservedFriends(ctx, fs); err != nil {
		t.Fatal(err)
	}
	_, a, err := s.Accept(ctx, "alice-other")
	if err != nil || s.ReceiptCurrent(ctx, a) != nil {
		t.Fatalf("fixture %v", err)
	}
	if err := s.SyncObservedFriends(ctx, fs[:1]); err != nil {
		t.Fatal(err)
	}
	if s.ActivePlexUserByPlexID(100) == nil {
		t.Fatal("lost whole viewer")
	}
	if err := s.ReceiptCurrent(ctx, a); err != nil {
		t.Errorf("second device lost receipt: %v", err)
	}
	if _, err := s.Authenticate(ctx, "alice-other"); err != nil {
		t.Errorf("same token refused after one omission: %v", err)
	}
}
