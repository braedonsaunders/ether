package notify

import (
	"encoding/json"
	"testing"

	"github.com/braedonsaunders/ether/internal/events"
)

// A request that came after its play had stopped kept nobody waiting.
func TestLateStartSendsNoPlaybackFailure(t *testing.T) {
	for code, want := range map[string]bool{"playback_already_stopped": false, "no_release": true} {
		payload, err := json.Marshal(events.PlaybackSessionFailedPayload{TitleName: "Test film", ReasonCode: code, Reason: code})
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := MapEnvelopeToLegacyEvent(events.Envelope{Type: events.EventPlaybackSessionFailed, Payload: payload}); ok != want {
			t.Errorf("%s: notified = %t, want %t", code, ok, want)
		}
	}
}
