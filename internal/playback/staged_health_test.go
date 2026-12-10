package playback

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// stagedWaitEngine is a fake engine whose staged health verdicts the test
// controls (core.StagedHealthWaiter).
type stagedWaitEngine struct {
	*fakeEngine
	mu       sync.Mutex
	verdicts map[string]*stagedVerdict
}

type stagedVerdict struct {
	done chan struct{}
	err  error
}

func (e *stagedWaitEngine) pending(id string) *stagedVerdict {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.verdicts == nil {
		e.verdicts = map[string]*stagedVerdict{}
	}
	v := &stagedVerdict{done: make(chan struct{})}
	e.verdicts[id] = v
	return v
}

func (v *stagedVerdict) finish(err error) {
	v.err = err
	close(v.done)
}

func (e *stagedWaitEngine) AwaitStagedHealth(ctx context.Context, id string) error {
	e.mu.Lock()
	v := e.verdicts[id]
	e.mu.Unlock()
	if v == nil {
		return nil
	}
	select {
	case <-v.done:
		return v.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// transcodeDecider makes every probed file need a video transcode, so a
// session can never play it directly.
type transcodeDecider struct{ *fakeTranscoder }

func (transcodeDecider) Decide(core.MediaInfo, core.ClientCaps, core.DecideOptions) core.Decision {
	return core.Decision{Kind: core.DecisionTranscode}
}

func stagedHarness(t *testing.T, transcode bool) (*harness, *stagedWaitEngine) {
	t.Helper()
	var engine *stagedWaitEngine
	h := newHarness(t, []*fakeRelease{mkv("a", 1<<20, time.Minute), mkv("b", 1<<20, time.Minute)}, []string{"a", "b"},
		func(h *harness, _ *Options) {
			engine = &stagedWaitEngine{fakeEngine: h.engine}
			h.testEngine = engine
			if transcode {
				h.testTranscode = transcodeDecider{h.tr}
			}
		})
	return h, engine
}

func damage() error { return fmt.Errorf("background stage: %w", core.ErrArticleMissing) }

func TestStagedHealthGateWaitsForVerdictBeforePlay(t *testing.T) {
	h, engine := stagedHarness(t, false)
	verdict := engine.pending("a")
	done := make(chan *core.PlaySession, 1)
	go func() { done <- h.prepare(owner, movieKey, "tv") }()
	select {
	case <-done:
		t.Fatal("a direct-play capable Play started before the background health verdict")
	case <-time.After(100 * time.Millisecond):
	}
	verdict.finish(nil)
	ps := <-done
	if got := h.m.lookup(ps.ID).current().releaseID(); got != "a" {
		t.Fatalf("playing %q, want a", got)
	}
}

func TestStagedHealthGateDamageTriesNextRelease(t *testing.T) {
	h, engine := stagedHarness(t, false)
	engine.pending("a").finish(damage())
	ps := h.prepare(owner, movieKey, "tv")
	if got := h.m.lookup(ps.ID).current().releaseID(); got != "b" {
		t.Fatalf("playing %q, want the next release after background damage", got)
	}
}

func TestStagedHealthTranscodedSessionFailsOverMidPlay(t *testing.T) {
	h, engine := stagedHarness(t, true)
	verdict := engine.pending("a")
	// A session that must be transcoded starts before the verdict.
	ps := h.prepare(owner, movieKey, "tv")
	s := h.m.lookup(ps.ID)
	if got := s.current().releaseID(); got != "a" {
		t.Fatalf("playing %q, want a", got)
	}
	verdict.finish(damage())
	eventually(t, "failover after background damage", func() bool {
		g := s.current()
		return g != nil && g.releaseID() == "b"
	})
	if !h.resolver.isBad("a") {
		t.Fatal("damaged release not marked bad after mid-play failover")
	}
}

func TestStagedHealthPassedVerdictKeepsRelease(t *testing.T) {
	h, engine := stagedHarness(t, true)
	verdict := engine.pending("a")
	ps := h.prepare(owner, movieKey, "tv")
	verdict.finish(nil)
	s := h.m.lookup(ps.ID)
	time.Sleep(50 * time.Millisecond)
	if got := s.current().releaseID(); got != "a" {
		t.Fatalf("playing %q after a passed verdict, want a", got)
	}
}

func TestAllowStagedHealthOnlyForReplaceableSessions(t *testing.T) {
	ctx := context.Background()
	s := &session{}
	if !core.StagedHealthAllowed(allowStagedHealth(ctx, s)) {
		t.Fatal("automatic session not allowed a staged check")
	}
	s.exact = true
	if core.StagedHealthAllowed(allowStagedHealth(ctx, s)) {
		t.Fatal("exact pick allowed a staged check")
	}
	s = &session{caps: core.ClientCaps{Download: true}}
	if core.StagedHealthAllowed(allowStagedHealth(ctx, s)) {
		t.Fatal("download allowed a staged check")
	}
}
