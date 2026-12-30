package playback

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type uncheckedLeadResolver struct{ *deferredHealthResolver }

func (r uncheckedLeadResolver) Resolve(ctx context.Context, req core.ResolveRequest) (*core.Resolution, error) {
	res, err := r.deferredHealthResolver.Resolve(ctx, req)
	if err == nil && res.Release.ID == "A" {
		res.UnverifiedPlaybackFallback = true
	}
	return res, err
}

// Every check ran out of time and the copy opened instead is broken. The
// next copies open side by side, never more than three at once.
func TestCopiesOpenTogetherAfterUncheckedLeadFails(t *testing.T) {
	a := mkv("A", 20_000, time.Minute)
	a.OpenErr = core.ErrArticleMissing
	releases, ids := []*fakeRelease{a}, []string{"A"}
	for _, id := range []string{"B", "C", "D", "E"} {
		releases, ids = append(releases, mkv(id, 20_000, time.Minute)), append(ids, id)
	}
	h := newHarness(t, releases, ids, func(h *harness, _ *Options) {
		h.testEngine = &contextEngine{h.engine}
		h.testResolver = uncheckedLeadResolver{&deferredHealthResolver{fakeResolver: h.resolver}}
	})
	var mu sync.Mutex
	active, most := 0, 0
	together := make(chan struct{})
	allOpen := sync.OnceFunc(func() { close(together) })
	h.m.deps.FetchNZB = func(ctx context.Context, r core.Release) ([]byte, error) {
		mu.Lock()
		active++
		if most = max(most, active); active == failoverRaceWidth {
			allOpen()
		}
		mu.Unlock()
		defer func() {
			mu.Lock()
			active--
			mu.Unlock()
		}()
		select {
		case <-together:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if r.ID != "E" {
			return nil, core.ErrArticleMissing
		}
		return []byte("nzb-" + r.ID), nil
	}
	caps := defaultCaps("vela-unchecked-lead")
	caps.Protocol = "vela"
	ps, err := h.m.PrepareSurface(core.WithExplicitPlay(t.Context()), owner, movieKey, caps, "", false)
	if err != nil || ps.Resolution.Release.ID != "E" {
		t.Fatalf("Play = %+v, %v; want E", ps, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if most != failoverRaceWidth {
		t.Fatalf("%d copies opened at once, want %d", most, failoverRaceWidth)
	}
}

// unansweredChecks picks a copy after its check got no answer. Any further question gets
// none either.
type unansweredChecks struct {
	*fakeResolver
	asked atomic.Int32
	old   bool // the copy was picked before the other one broke
	now   func() time.Time
}

func (r *unansweredChecks) Resolve(ctx context.Context, req core.ResolveRequest) (*core.Resolution, error) {
	res, err := r.fakeResolver.Resolve(ctx, req)
	if err == nil {
		res.DeferredPlaybackHealth, res.UnverifiedPlaybackFallback, res.ResolvedAt = true, true, r.now()
		if r.old {
			res.ResolvedAt = r.now().Add(-time.Minute)
		}
	}
	return res, err
}

func (r *unansweredChecks) VerifyPlaybackResolution(context.Context, *core.Resolution) error {
	r.asked.Add(1)
	return context.DeadlineExceeded
}

func (*unansweredChecks) CheckDeferredPlaybackHealth(*core.Resolution) {}

// One copy of the film broke and the provider answers no check. The copy that is picked
// next was asked afresh a moment ago: it opens instead of being asked again.
func TestAnUnansweredCopyOpensAfterAnotherBroke(t *testing.T) {
	for _, old := range []bool{false, true} {
		t.Run(fmt.Sprintf("picked before the other one broke %t", old), func(t *testing.T) {
			checks := &unansweredChecks{old: old}
			h := newHarness(t, []*fakeRelease{mkv("broken", 20_000, time.Minute), mkv("B", 20_000, time.Minute)}, []string{"B"}, func(h *harness, _ *Options) {
				checks.fakeResolver = h.resolver
				h.testEngine, h.testResolver = &contextEngine{h.engine}, checks
			})
			checks.now = h.m.now
			ctx := core.WithExplicitPlay(t.Context())
			caps := defaultCaps("viewer")
			title, err := h.m.deps.Catalog.Get(ctx, movieKey)
			if err != nil {
				t.Fatal(err)
			}
			s := newSession("play", identity{key: movieKey, userID: owner.ID, clientID: caps.ClientID}, owner, caps, title, "", h.m.now())
			defer s.stopCancel()
			defer s.sources.seal()
			h.m.rememberOpenFailure(t.Context(), s, core.Release{ID: "broken"}, core.ErrArticleMissing)
			res, err := checks.Resolve(ctx, core.ResolveRequest{Title: title})
			if err != nil {
				t.Fatal(err)
			}
			g, err := h.m.openGeneration(ctx, s, res, func(int64) core.MediaInfo { return core.MediaInfo{} })
			if g != nil {
				defer h.m.dropGeneration(g)
			}
			if plays := err == nil && g != nil && g.releaseID() == "B"; plays == old || (checks.asked.Load() > 0) != old {
				t.Fatalf("Play = %v, asked %d times again", err, checks.asked.Load())
			}
		})
	}
}

// silentCheck is a provider that does not answer the check of a kept copy.
type silentCheck struct {
	*fakeResolver
	after atomic.Int32
}

func (*silentCheck) VerifyPlaybackResolution(context.Context, *core.Resolution) error {
	return core.ErrPlaybackSourceTimeout
}

func (r *silentCheck) CheckDeferredPlaybackHealth(*core.Resolution) { r.after.Add(1) }

// A check without an answer does not fail the copy: it opens, and is checked once it plays.
// The other copy holds nothing to play.
func TestAKeptCopyOpensWhenItsCheckGetsNoAnswer(t *testing.T) {
	empty := mkv("empty", 20_000, time.Minute)
	empty.OpenErr = core.ErrReleaseRejected
	r := &silentCheck{}
	h := newHarness(t, []*fakeRelease{mkv("kept", 20_000, time.Minute), empty}, []string{"kept", "empty"}, func(h *harness, _ *Options) {
		r.fakeResolver = h.resolver
		h.testEngine, h.testResolver = &contextEngine{h.engine}, r
	})
	ps, err := h.m.PrepareSurface(core.WithExplicitPlay(t.Context()), owner, movieKey, defaultCaps("kept"), "", false)
	if err != nil || ps.Resolution.Release.ID != "kept" || r.after.Load() == 0 {
		t.Fatalf("Play = %+v, %v; checked %d times after the start", ps, err, r.after.Load())
	}
}
