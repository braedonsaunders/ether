package playback

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestAheadPreviewWaitsForMediaSeekAndBuffering(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("A", 10000, 2*time.Minute)}, []string{"A"})
	opened := h.prepare(friend, movieKey, "fixture")
	s := h.m.lookup(opened.ID)
	now := h.clock.Now()
	check := func(label string, wantBusy bool) {
		t.Helper()
		ctx, stop := h.m.WatchPreviewAhead(t.Context())
		defer stop()
		if got := errors.Is(ctx.Err(), context.Canceled); got != wantBusy {
			t.Errorf("%s: ahead work blocked = %t, want %t", label, got, wantBusy)
		}
	}

	s.mu.Lock()
	s.preparedOnly = false
	s.startedAt = now.Add(-15 * time.Second)
	s.bytes.Store(4096) // delivery so far is only a header or probe
	s.mu.Unlock()
	check("header delivered, opening still in progress", true)
	s.noteStartupMedia(s.current(), now)
	check("picture delivered", false)

	s.mu.Lock()
	s.beginDirectRangeLocked(10<<20, 2<<20, now)
	s.mu.Unlock()
	check("buffer fill after a direct seek", true)
	s.mu.Lock()
	s.directFillUntil = time.Time{}
	s.setViewerStateLocked("buffering", now)
	s.mu.Unlock()
	check("explicit rebuffering", true)

	s.mu.Lock()
	s.setViewerStateLocked("playing", now)
	s.mu.Unlock()
	check("playback resumed", false)
}
