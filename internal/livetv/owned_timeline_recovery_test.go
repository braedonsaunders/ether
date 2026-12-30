package livetv

import (
	"log/slog"
	"testing"
	"time"
)

// A picture takes a full cut to reach the list. The last input snapshot
// must count even if those bytes have not produced a whole segment yet.
func TestProviderBackJustBeforeSilentEnd(t *testing.T) {
	now := time.Unix(1000000, 0)
	tl := newOwnedTimeline("back", slog.New(slog.DiscardHandler), func() time.Time { return now }, 0, nil)
	stopped := false
	tl.stopRecovery = func() { stopped = true }
	health := UpstreamHealth{Kind: "ts", Stalled: true, DataAge: silentChannelEnd}
	tl.inputHealth = func() (UpstreamHealth, bool) { return health, true }
	const piece = 2 * time.Second
	tl.ingest(&ownedSegment{dur: piece, ext: "ts"})
	now = now.Add(piece)
	tl.tickLocked(now)
	now = now.Add(silentChannelEnd - 1400*time.Millisecond)
	health = UpstreamHealth{Kind: "ts", Connected: true, LiveSocket: true, Reconnects: 1}
	tl.tickLocked(now)
	now = now.Add(1400 * time.Millisecond)
	tl.tickLocked(now)
	if stopped {
		t.Fatal("provider has been sending for 1.4s and the viewer lost the channel before the 2s piece was ready")
	}
	now = now.Add(600 * time.Millisecond)
	tl.ingest(&ownedSegment{dur: piece, ext: "ts"})
	if tl.nextSeq != 2 || !tl.recoverySince.IsZero() {
		t.Fatal("returned picture did not air")
	}
}

func TestLastReopenBeforeSilentEnd(t *testing.T) {
	now := time.Unix(1000000, 0)
	tl := newOwnedTimeline("retry", slog.New(slog.DiscardHandler), func() time.Time { return now }, 0, nil)
	stopped := false
	tl.stopRecovery = func() { stopped = true }
	tl.ingest(&ownedSegment{dur: relaySegment, ext: "ts"})
	now = now.Add(relaySegment)
	tl.tickLocked(now)
	now = now.Add(silentChannelEnd)
	tl.lastRetry = now.Add(-refusedInputPause)
	tl.tickLocked(now)
	if stopped || !tl.lastRetryDue() {
		t.Fatal("no last attempt")
	}
	tl.lastRetry = now
	if tl.lastRetryDue() {
		t.Fatal("repeated last attempt")
	}
	now = now.Add(iptvStartMax)
	tl.tickLocked(now)
	if !stopped {
		t.Fatal("a dead channel stayed open")
	}
}
