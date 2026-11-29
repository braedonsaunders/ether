package sessions

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type activitySession struct {
	fakeMediaSession
	state string
}

func (s *activitySession) PlaybackState(state string) { s.state = state }

type activityTranscoder struct {
	fakeBrokerTranscoder
	output *activitySession
}

func (t activityTranscoder) Session(id string) (core.HLSSession, bool) {
	return t.output, id == t.output.id
}

func TestTimelineNotifiesTranscodeActivity(t *testing.T) {
	s := &activitySession{fakeMediaSession: fakeMediaSession{id: "session"}}
	tc := activityTranscoder{output: s}
	NotifyTranscodeActivity(tc, "session", "paused")
	if s.state != "paused" {
		t.Fatalf("state %q", s.state)
	}
	NotifyTranscodeActivity(tc, "other", "stopped")
	if s.state != "paused" {
		t.Fatal("unrelated output was notified")
	}
}

func TestRenewActivityNeverCreatesOrRevivesEntries(t *testing.T) {
	b := &Broker{adapterActivities: map[string]*PlaybackActivity{}}
	t0 := time.Unix(1_700_000_000, 0)
	if b.RenewActivity("gone", t0, t0.Add(time.Minute)) || b.HasActivity("gone") {
		t.Fatal("renewing an absent entry created it")
	}
	b.UpsertActivity("live", func(a *PlaybackActivity) { a.State, a.UpdatedAt = "playing", t0 })
	if !b.RenewActivity("live", t0, t0.Add(time.Minute)) {
		t.Fatal("present entry not renewed")
	}
	if b.RenewActivity("live", t0, t0.Add(2*time.Minute)) {
		t.Fatal("entry refreshed after the snapshot was overwritten")
	}
	b.UpsertActivity("live", func(a *PlaybackActivity) { a.State = "stopped" })
	if b.RenewActivity("live", t0.Add(time.Hour), t0.Add(2*time.Hour)) {
		t.Fatal("stopped entry renewed")
	}
}
