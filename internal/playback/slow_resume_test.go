package playback

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestResumeTriesSavedSourceFirst(t *testing.T) {
	savedRel := mkv("SAVED", 80_000_000, 100*time.Second)
	altRel := mkv("ALT", 40_000_000, 100*time.Second)
	h := newHarness(t, []*fakeRelease{savedRel, altRel}, []string{"SAVED", "ALT"})
	ctx := context.Background()
	title, err := h.catalog.Get(ctx, movieKey)
	if err != nil {
		t.Fatal(err)
	}

	caps := defaultCaps("resume-client")
	h.state.set(owner.ID, movieKey, 20*time.Minute)
	// Persist SAVED the way a played session does (Manager.Remember writes
	// the profile identity resumeResolution requires). The bare h.saveResume
	// helper leaves the profile blank, which resume loading deliberately
	// never matches, so it cannot set up a real saved resume source.
	if err := h.m.Remember(ctx, owner, movieKey, caps, &core.Resolution{Release: core.Release{ID: "SAVED"}, NZB: []byte("nzb-SAVED")}); err != nil {
		t.Fatal(err)
	}
	if !h.m.AutomaticSourceMatchesPin(ctx, title, owner, caps, "SAVED") {
		t.Fatal("AutomaticSourceMatchesPin rejected viewer's saved resume source")
	}
	ps := h.prepare(owner, movieKey, "resume-client")
	if ps.Resolution.Release.ID != "SAVED" {
		t.Fatalf("resume picked %s, want SAVED", ps.Resolution.Release.ID)
	}
	if calls := h.resolver.callCount(); calls != 0 {
		t.Fatalf("resume made %d resolver calls when saved source opened cleanly", calls)
	}
	h.m.Stop(ps.ID)

	// If SAVED genuinely fails on open during resume, failover moves to ALT.
	savedRel.OpenErr = errors.New("upstream 503")
	psFailover := h.prepare(owner, movieKey, "resume-failover")
	if psFailover.Resolution.Release.ID != "ALT" {
		t.Fatalf("resume failover picked %s, want ALT", psFailover.Resolution.Release.ID)
	}
	h.m.Stop(psFailover.ID)
}

func TestDiscPrewarmDoesNotOverwriteSavedResumeOrEmitLifecycle(t *testing.T) {
	savedRel := mkv("SAVED", 80_000_000, 100*time.Second)
	discRel := mkv("DISC", 40_000_000, 100*time.Second)
	h := newHarness(t, []*fakeRelease{savedRel, discRel}, []string{"SAVED", "DISC"})
	ctx := context.Background()

	h.state.set(owner.ID, movieKey, 25*time.Minute)
	h.saveResume(owner.ID, movieKey, "SAVED", savedRel.Size, h.clock.Now())

	var mu sync.Mutex
	var events []string
	unsub := h.m.Subscribe(func(e Event) {
		mu.Lock()
		events = append(events, e.Kind)
		mu.Unlock()
	})
	defer unsub()

	velaCaps := defaultCaps("vela-appletv")
	velaCaps.Protocol = "vela"
	ps, err := h.m.PrepareSurface(core.WithDiscPrewarm(ctx), owner, movieKey, velaCaps, "DISC", true)
	if err != nil {
		t.Fatal(err)
	}
	h.m.Stop(ps.ID)
	h.m.waitResumeSaves()

	rp, err := h.m.ResumePoint(ctx, owner.ID, movieKey)
	if err != nil {
		t.Fatal(err)
	}
	if rp == nil || rp.Release.ID != "SAVED" {
		t.Fatalf("disc prewarm overwrote saved resume point: got %+v, want SAVED", rp)
	}
	if h.cache.hasCause("DISC", core.CacheCausePlaying) {
		t.Fatal("disc prewarm recorded CacheCausePlaying provenance")
	}
	mu.Lock()
	gotEvents := slices.Clone(events)
	mu.Unlock()
	if slices.Contains(gotEvents, "start") || slices.Contains(gotEvents, "stop") {
		t.Fatalf("disc prewarm emitted playback lifecycle events: %v", gotEvents)
	}
}
