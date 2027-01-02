package livetv

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestLiveActivityCurrentDecision(t *testing.T) {
	s := testService(t, Options{})
	ss := &session{view: core.PlaySession{Decision: core.DecisionRemux, DecisionVideoCopy: true, DecisionAudioCopy: true}}
	check := func(path string, kind core.DecisionKind, videoCopy, audioCopy bool, effects core.AudioEffects) {
		t.Helper()
		p := s.sessionSnapshotLockedWithUsage(ss, time.Now(), nil)
		if p.Decision != kind || p.DecisionVideoCopy != videoCopy || p.DecisionAudioCopy != audioCopy || p.AudioEffects != effects {
			t.Errorf("%s got %s videoCopy=%v audioCopy=%v effects=%v, want %s %v %v %v", path, p.Decision, p.DecisionVideoCopy, p.DecisionAudioCopy, p.AudioEffects, kind, videoCopy, audioCopy, effects)
		}
	}

	ss.broadcast = &broadcastLease{audioEffects: core.AudioDialogueBoost}
	check("broadcast", core.DecisionTranscode, false, false, core.AudioDialogueBoost)
	ss.broadcast = nil
	relay := &relayProducer{dec: core.Decision{Kind: core.DecisionTranscode, VideoCopy: true}}
	ss.owned = &ownedLease{relay: relay}
	check("relay converts audio", core.DecisionTranscode, true, false, 0)
	relay.dec = core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true}
	check("relay returns to copy", core.DecisionRemux, true, true, 0)
	// The Steady handoff only updates VideoCopy and Container on the relay.
	relay.steady = &fakeSteadyFeed{}
	relay.dec.VideoCopy = false
	check("relay to Steady", core.DecisionTranscode, false, false, 0)

	pass := &passthroughProducer{}
	ss.owned = &ownedLease{passthrough: &ownedShared{p: pass}}
	check("passthrough", core.DecisionRemux, true, true, 0)
	pass.steady = &fakeSteadyFeed{}
	check("passthrough to Steady", core.DecisionTranscode, false, false, 0)
	pass.steady = nil
	relay.steady = nil
	relay.dec = core.Decision{Kind: core.DecisionTranscode, VideoCopy: true}
	pass.relay.Store(relay)
	check("passthrough to relay", core.DecisionTranscode, true, false, 0)
}
