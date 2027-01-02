package playback

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type lockedLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

// drain returns what was logged since the last call.
func (l *lockedLog) drain() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := l.buf.String()
	l.buf.Reset()
	return out
}

const checkingAgain = `msg="Vela Play is checking for sources again"`

// The first start joins a running warm-up, which wins, so the source is
// selected in two passes. A later start of the same title by the same device
// must still find what the first one selected: it gets the open session, or
// after a stop the remembered selection, at the same quality limit or another.
// Only a title that had a selection is ever "checking for sources again".
func TestASecondStartOfTheSameTitleKnowsTheFirstOnesSelection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newBubbleHarness(t, []*fakeRelease{mkv("r1", 2<<30, 90*time.Minute)}, []string{"r1"})
		logs := &lockedLog{}
		h.m.log = slog.New(slog.NewTextHandler(logs, nil))
		caps := defaultCaps("device")
		caps.Protocol, caps.Product = "vela", "Vela"
		caps.VideoCodecs = []string{"h264", "hevc"}
		caps.MaxBitrateKbps = 80_000
		ctx := core.WithExplicitPlay(t.Context())
		ctx = core.WithSourceDecision(ctx, core.SourceDecision{
			Options: core.DecideOptions{MaxBitrateKbps: 80_000, AudioStream: -1, SubtitleStream: -1},
		})

		// The detail page's warm-up is still searching when Play arrives.
		h.resolver.mu.Lock()
		h.resolver.delay = time.Second
		h.resolver.mu.Unlock()
		if !h.m.Prewarm(context.WithoutCancel(t.Context()), owner, movieKey, caps, core.PrewarmOptions{Reason: core.PrewarmDetail}) {
			t.Fatal("detail warm-up skipped")
		}
		synctest.Wait()
		h.resolver.mu.Lock()
		h.resolver.delay = time.Hour // Play's own search never answers
		h.resolver.mu.Unlock()

		first, err := h.m.PrepareSurface(ctx, owner, movieKey, caps, "", false)
		if err != nil {
			t.Fatal(err)
		}
		// Play's own search was started and never answered: the warm-up won.
		h.resolver.mu.Lock()
		calls := h.resolver.calls
		h.resolver.mu.Unlock()
		if got := logs.drain(); calls != 2 || strings.Contains(got, checkingAgain) {
			t.Fatalf("first start: %d searches\n%s", calls, got)
		}
		if !h.m.MarkSurfaceOpened(first.ID) {
			t.Fatal("first session not opened")
		}
		h.resolver.mu.Lock()
		h.resolver.delay = 0
		searches := h.resolver.calls
		h.resolver.mu.Unlock()

		open, err := h.m.PrepareSurface(ctx, owner, movieKey, caps, "", false)
		if err != nil {
			t.Fatal(err)
		}
		if got := logs.drain(); open.ID != first.ID || strings.Contains(got, checkingAgain) {
			t.Fatalf("second start while open: session %s, first %s\n%s", open.ID, first.ID, got)
		}

		// After a stop, at the same limit and then at another one.
		h.m.Stop(first.ID)
		logs.drain()
		again, err := h.m.PrepareSurface(ctx, owner, movieKey, caps, "", false)
		if err != nil {
			t.Fatal(err)
		}
		if got := logs.drain(); strings.Contains(got, checkingAgain) || !h.m.MarkSurfaceOpened(again.ID) {
			t.Fatalf("start after a stop forgot the first:\n%s", got)
		}
		h.m.Stop(again.ID)
		lower := caps
		lower.MaxBitrateKbps = 20_000
		lowerCtx := core.WithSourceDecision(ctx, core.SourceDecision{
			Options: core.DecideOptions{MaxBitrateKbps: 20_000, AudioStream: -1, SubtitleStream: -1},
		})
		logs.drain()
		limited, err := h.m.PrepareSurface(lowerCtx, owner, movieKey, lower, "", false)
		if err != nil || !h.m.MarkSurfaceOpened(limited.ID) {
			t.Fatal(limited, err)
		}
		// (This resolver can't rank a replay, so it says that; finding nothing
		// to rank would say "no recent source selection".)
		if got := logs.drain(); !strings.Contains(got, `reason="source ranking is unavailable"`) {
			t.Fatalf("start at another limit didn't find the first selection:\n%s", got)
		}
		h.resolver.mu.Lock()
		after := h.resolver.calls
		h.resolver.mu.Unlock()
		if after != searches {
			t.Fatalf("later starts of the same title searched %d times", after-searches)
		}

		// The same title once the selection has aged out: that one is checked again.
		h.m.Stop(limited.ID)
		h.clock.Advance(velaReplayWindow + time.Second)
		logs.drain()
		if _, err := h.m.PrepareSurface(lowerCtx, owner, movieKey, lower, "", false); err != nil {
			t.Fatal(err)
		}
		if got := logs.drain(); !strings.Contains(got, checkingAgain) || !strings.Contains(got, `reason="no recent source selection"`) {
			t.Fatalf("an aged selection wasn't said to be checked again:\n%s", got)
		}

		// Another title, never played: nothing to check again.
		if _, err := h.m.PrepareSurface(ctx, owner, movie2, caps, "", false); err != nil {
			t.Fatal(err)
		}
		if got := logs.drain(); strings.Contains(got, checkingAgain) {
			t.Fatalf("a first play read like a repeat:\n%s", got)
		}
	})
}
