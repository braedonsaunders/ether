package livetv

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/mediacheck"
)

// Another server passes on requests for the pieces of this server's sessions. Only
// those of the session's own viewer go on with its last answers.
func TestRelayedPiecesBelongToTheirViewer(t *testing.T) {
	s := testService(t, Options{})
	ss := &session{ready: true, info: SessionInfo{ID: "abc", UserID: 7}}
	s.mu.Lock()
	s.sessions["abc"] = ss
	s.mu.Unlock()
	t.Cleanup(func() { s.mu.Lock(); delete(s.sessions, "abc"); s.mu.Unlock() })

	const path = "/livetv/sessions/abc/client/index.m3u8"
	for _, tc := range []struct {
		name, id string
		viewer   int64
		grant    bool
		want     *mediacheck.Play
	}{
		{"its viewer", "abc", 7, false, &ss.piece},
		{"another viewer", "abc", 8, false, nil},
		{"an unknown session", "abd", 7, false, nil},
		{"the question about a stream grant", "", 0, true, &ss.grantPiece},
	} {
		if got, _ := s.RelayedPiece(path, tc.id, tc.viewer, tc.grant); got != tc.want {
			t.Errorf("%s: kept answers %p, want %p", tc.name, got, tc.want)
		}
	}
	ss.mu.Lock()
	ss.closed = true
	ss.mu.Unlock()
	if got, _ := s.RelayedPiece(path, "abc", 7, false); got != nil {
		t.Error("an ended session keeps answers")
	}
}
