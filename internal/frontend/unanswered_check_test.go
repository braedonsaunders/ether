package frontend

import (
	"errors"
	"fmt"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// A check nobody answered refuses nothing: every protocol has the app ask again.
// What was checked and refused stays refused.
func TestUnansweredCheckIsAskedAgainNotRefused(t *testing.T) {
	err := fmt.Errorf("piece: %w", core.PlaybackPolicyUnavailable)
	if _, _, seconds := PlaybackPending(err); seconds == 0 || errors.Is(err, ErrUnauthorized) || !errors.Is(err, PlaybackPolicyUnavailable) {
		t.Errorf("unanswered: %v, %d s", err, seconds)
	}
	for _, refusal := range []core.PlaybackRefusal{core.PlaybackViewerMissing, core.PlaybackViewerInactive, core.PlaybackRemoteDisabled, core.PlaybackPolicyDenied} {
		if _, _, seconds := PlaybackPending(refusal); seconds != 0 || !errors.Is(refusal, ErrUnauthorized) {
			t.Errorf("%s: %d s", string(refusal), seconds)
		}
	}
}
