package playback

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// #806: a Silo start plans the Auto file through its offer, which opens the
// release exactly. When that release is corrupt near its start, the encoder
// input failure must fail over to the next candidate instead of ending the
// session. The same goes for the viewer's own pick: it ends, with a clear reason, only
// when no other copy plays.
func TestUnreadableStartFailsOver(t *testing.T) {
	corrupt := fmt.Errorf("%w: stream: offset 2150400 not found in part 4: archive: corrupt or truncated header", core.ErrReleaseRejected)
	start := func(t *testing.T, binding core.SourceBinding, cause error, others ...string) (*harness, string, error) {
		copies := []*fakeRelease{mkv("A", 100_000, time.Minute)}
		for _, id := range others {
			copies = append(copies, mkv(id, 100_000, time.Minute))
		}
		h := newHarness(t, copies, append([]string{"A"}, others...))
		caps := defaultCaps("silo-tv")
		caps.Protocol = "silo"
		ps, err := h.m.PrepareSurface(context.Background(), owner, movieKey, caps, "A", true)
		if err != nil || ps.Resolution.Release.ID != "A" {
			t.Fatalf("offer start: %+v %v", ps, err)
		}
		h.m.BindSource(ps.ID, binding)
		h.tr.addHLS(ps.ID)
		h.m.lookup(ps.ID).current().noteReadFailure(cause)
		return h, ps.ID, h.m.FailoverInput(t.Context(), ps.ID, h.m.InputURL(ps.ID), 0)
	}
	for name, binding := range map[string]core.SourceBinding{"auto offer": core.SourceBindingAuto, "explicit pick": core.SourceBindingExplicit} {
		t.Run(name+" fails over", func(t *testing.T) {
			h, id, err := start(t, binding, corrupt, "B")
			if err != nil {
				t.Fatalf("it did not fail over: %v", err)
			}
			current, ok := h.m.Session(id)
			if !ok || current.Resolution.Release.ID != "B" {
				t.Fatalf("playback did not continue on the next candidate: %+v", current)
			}
			if !h.resolver.isBad("A") {
				t.Fatal("corrupt release was not marked bad")
			}
		})
	}
	for name, binding := range map[string]core.SourceBinding{"resumed": core.SourceBindingRemembered, "picked": core.SourceBindingExplicit} {
		t.Run(name+" during outage", func(t *testing.T) {
			h, id, err := start(t, binding, core.WithUnansweredProvider(core.ErrArticleCorrupt), "B")
			if err != nil {
				t.Fatal(err)
			}
			if current, ok := h.m.Session(id); !ok || current.Resolution.Release.ID != "B" || h.resolver.isBad("A") {
				t.Fatalf("expected B without blocking A: %+v, bad=%t", current, h.resolver.isBad("A"))
			}
		})
	}
	t.Run("explicit pick without another copy ends with a clear reason", func(t *testing.T) {
		h, id, err := start(t, core.SourceBindingExplicit, corrupt)
		if !errors.Is(err, core.ErrVersionUnreadable) || !errors.Is(err, core.ErrReleaseRejected) {
			t.Fatalf("explicit pick: %v", err)
		}
		if _, ok := h.m.Session(id); ok {
			t.Fatal("unreadable explicit pick kept a dead session")
		}
		if !h.resolver.isBad("A") {
			t.Fatal("corrupt release was not marked bad")
		}
	})
}

// holedCopies knows of a copy with holes only when it checks it in full.
type holedCopies struct {
	*fakeResolver
	holed         string
	checkedBefore bool
}

func (r holedCopies) Resolve(ctx context.Context, req core.ResolveRequest) (*core.Resolution, error) {
	res, err := r.fakeResolver.Resolve(ctx, req)
	if err == nil {
		res.DeferredPlaybackHealth, res.HealthVerified = !r.checkedBefore, r.checkedBefore
	}
	return res, err
}

func (r holedCopies) VerifyPlaybackResolution(ctx context.Context, res *core.Resolution) error {
	if r.checkedBefore && core.HealthSince(ctx).IsZero() {
		return nil
	}
	if res.Release.ID == r.holed {
		return core.ErrArticleMissing
	}
	return nil
}

func (holedCopies) CheckDeferredPlaybackHealth(*core.Resolution) {}

// The copy that takes over for a broken one is checked in full first. A check that it
// passed before the first one broke does not count.
func TestACopyWithHolesDoesNotTakeOver(t *testing.T) {
	for i := range 4 {
		known, checkedBefore := i&1 != 0, i&2 != 0
		t.Run(fmt.Sprintf("the other copies are known %t, they once passed a check %t", known, checkedBefore), func(t *testing.T) {
			h := newHarness(t, []*fakeRelease{mkv("A", 100_000, time.Minute), mkv("holed", 100_000, time.Minute), mkv("whole", 100_000, time.Minute)},
				[]string{"A", "holed", "whole"}, func(h *harness, _ *Options) {
					h.testEngine, h.testResolver = &contextEngine{h.engine}, holedCopies{h.resolver, "holed", checkedBefore}
				})
			ps, err := h.m.PrepareSurface(core.WithExplicitPlay(t.Context()), owner, movieKey, defaultCaps("holes"), "A", true)
			if err != nil {
				t.Fatal(err)
			}
			h.m.BindSource(ps.ID, core.SourceBindingExplicit)
			h.tr.addHLS(ps.ID)
			s := h.m.lookup(ps.ID)
			if !known {
				s.mu.Lock()
				s.alternates = nil
				s.mu.Unlock()
			}
			s.current().noteReadFailure(core.ErrArticleMissing)
			if err := h.m.FailoverInput(core.WithExplicitPlay(t.Context()), ps.ID, h.m.InputURL(ps.ID), 0); err != nil {
				t.Fatal(err)
			}
			if now, ok := h.m.Session(ps.ID); !ok || now.Resolution.Release.ID != "whole" {
				t.Fatalf("it did not go on with the whole copy: %+v", now)
			}
		})
	}
}

// usedUpVersion has a single copy of the version the viewer picks.
type usedUpVersion struct{ *fakeResolver }

func (r usedUpVersion) Resolve(ctx context.Context, req core.ResolveRequest) (*core.Resolution, error) {
	if core.IsExplicitVersionSlotSelector(req.Prefer) {
		if slices.Contains(req.Exclude, "A") {
			return nil, core.VersionOffer{Label: "4K"}.Unavailable()
		}
		req.Prefer = "A"
	}
	return r.fakeResolver.Resolve(ctx, req)
}

// Another version goes on when the last copy of the picked one breaks.
func TestAnotherVersionTakesOverWhenThePickedOneIsUsedUp(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("A", 100_000, time.Minute), mkv("B", 100_000, time.Minute)}, []string{"A", "B"},
		func(h *harness, _ *Options) { h.testResolver = usedUpVersion{h.resolver} })
	ps, err := h.m.PrepareSurface(core.WithExplicitPlay(t.Context()), owner, movieKey, defaultCaps("used-up"), core.MoreVersionsSelector, false)
	if err != nil {
		t.Fatal(err)
	}
	h.m.BindSource(ps.ID, core.SourceBindingExplicit)
	h.tr.addHLS(ps.ID)
	s := h.m.lookup(ps.ID)
	s.mu.Lock()
	s.alternates = nil
	s.mu.Unlock()
	s.current().noteReadFailure(core.ErrArticleMissing)
	if err := h.m.FailoverInput(core.WithExplicitPlay(t.Context()), ps.ID, h.m.InputURL(ps.ID), 0); err != nil {
		t.Fatal(err)
	}
	if now, ok := h.m.Session(ps.ID); !ok || now.Resolution.Release.ID != "B" {
		t.Fatalf("no other version went on: %+v", now)
	}
}
