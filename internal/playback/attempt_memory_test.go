package playback

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type delayedOpenEngine struct {
	core.Engine
	blockID string
	block   atomic.Bool
}

func (e *delayedOpenEngine) Open(ctx context.Context, releaseID string, nzb []byte) (core.MediaSource, error) {
	if releaseID == e.blockID && e.block.Load() {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return e.Engine.Open(ctx, releaseID, nzb)
}

func TestAttemptDeadlineLeavesTheNextPressAllCandidates(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var delayed *delayedOpenEngine
		h := newBubbleHarness(t,
			[]*fakeRelease{
				mkv("slow", 200_000, time.Minute),
				mkv("mirror", 200_000, time.Minute),
				mkv("repost", 200_000, time.Minute),
				mkv("healthy", 200_000, time.Minute),
			},
			[]string{"slow", "mirror", "repost", "healthy"},
			func(h *harness, o *Options) {
				o.PrepareTimeout = 100 * time.Millisecond
				delayed = &delayedOpenEngine{Engine: h.engine, blockID: "slow"}
				delayed.block.Store(true)
				h.testEngine = delayed
			},
		)

		// Give "slow" and "mirror" the same ContentID (identical NZB article set on
		// another indexer), while "repost" has the same scene release name as "slow"
		// with a distinct NZB article set.
		h.resolver.mu.Lock()
		h.resolver.candidates[0].ContentID = "nzb:1111111111111111111111111111111111111111111111111111111111111111"
		h.resolver.candidates[1].ContentID = "nzb:1111111111111111111111111111111111111111111111111111111111111111"
		h.resolver.candidates[2].Name = h.resolver.candidates[0].Name
		h.resolver.candidates[2].ContentID = "nzb:2222222222222222222222222222222222222222222222222222222222222222"
		h.resolver.mu.Unlock()

		caps := defaultCaps("shield-tv")
		caps.Protocol = "plex"

		// First Play press: "slow" blocks in Open until the attempt deadline expires.
		ps1, err := h.m.Prepare(core.WithExplicitPlay(t.Context()), owner, movieKey, caps)
		if ps1 != nil || !errors.Is(err, core.ErrPlaybackSourceTimeout) {
			t.Fatalf("first press = (%+v, %v), want ErrPlaybackSourceTimeout", ps1, err)
		}
		if h.resolver.isBad("slow") {
			t.Fatal("transient open timeout permanently marked release bad")
		}
		if h.m.titleReleaseRejected(t.Context(), movieKey, core.Release{ID: "slow"}) {
			t.Fatal("transient open timeout recorded permanent title rejection")
		}

		delayed.block.Store(false)
		ps2, err := h.m.Prepare(core.WithExplicitPlay(t.Context()), owner, movieKey, caps)
		if err != nil || ps2.Resolution.Release.ID != "slow" {
			t.Fatalf("second press: %+v, %v", ps2, err)
		}
		h.m.Stop(ps2.ID)
		h.resolver.mu.Lock()
		defer h.resolver.mu.Unlock()
		last := len(h.resolver.excludes) - 1
		if slices.Contains(h.resolver.excludes[last], "slow") || len(h.resolver.excludeReleases[last]) > 0 {
			t.Fatal("the next press excluded the copy or its mirrors")
		}

	})
}

func TestSoleCopyTransientTimeoutStillPlayableOnNextPress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var delayed *delayedOpenEngine
		h := newBubbleHarness(t,
			[]*fakeRelease{mkv("only", 200_000, time.Minute)},
			[]string{"only"},
			func(h *harness, o *Options) {
				o.PrepareTimeout = 100 * time.Millisecond
				delayed = &delayedOpenEngine{Engine: h.engine, blockID: "only"}
				delayed.block.Store(true)
				h.testEngine = delayed
			},
		)

		caps := defaultCaps("shield-sole")
		caps.Protocol = "plex"

		if ps, err := h.m.Prepare(core.WithExplicitPlay(t.Context()), owner, movieKey, caps); ps != nil || !errors.Is(err, core.ErrPlaybackSourceTimeout) {
			t.Fatalf("first press = (%+v, %v), want ErrPlaybackSourceTimeout", ps, err)
		}

		delayed.block.Store(false)
		ps, err := h.m.Prepare(core.WithExplicitPlay(t.Context()), owner, movieKey, caps)
		if err != nil {
			t.Fatalf("second press on sole copy failed: %v", err)
		}
		if ps.Resolution.Release.ID != "only" {
			t.Fatalf("second press selected %q, want only", ps.Resolution.Release.ID)
		}
		h.m.Stop(ps.ID)
	})
}

func TestTransientTimeoutDoesNotLatchExplicitPick(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var delayed *delayedOpenEngine
		h := newBubbleHarness(t,
			[]*fakeRelease{
				mkv("slow", 200_000, time.Minute),
				mkv("healthy", 200_000, time.Minute),
			},
			[]string{"slow", "healthy"},
			func(h *harness, o *Options) {
				o.PrepareTimeout = 100 * time.Millisecond
				delayed = &delayedOpenEngine{Engine: h.engine, blockID: "slow"}
				delayed.block.Store(true)
				h.testEngine = delayed
			},
		)

		caps := defaultCaps("shield-explicit-pick")
		caps.Protocol = "plex"

		if ps, err := h.m.Prepare(core.WithExplicitPlay(t.Context()), owner, movieKey, caps); ps != nil || !errors.Is(err, core.ErrPlaybackSourceTimeout) {
			t.Fatalf("auto press = (%+v, %v), want ErrPlaybackSourceTimeout", ps, err)
		}

		delayed.block.Store(false)
		ps, err := h.m.PrepareVariant(core.WithExplicitPlay(t.Context()), owner, movieKey, caps, "slow")
		if err != nil {
			t.Fatalf("explicit pick after auto timeout failed: %v", err)
		}
		if ps.Resolution.Release.ID != "slow" {
			t.Fatalf("explicit pick selected %q, want slow (transient memory latched the pick to Auto)", ps.Resolution.Release.ID)
		}
		h.m.Stop(ps.ID)

		h.resolver.mu.Lock()
		prefers := slices.Clone(h.resolver.prefers)
		h.resolver.mu.Unlock()
		if !slices.Contains(prefers, "slow") {
			t.Fatalf("Resolve prefers = %v, want the explicit pick slow to reach the resolver", prefers)
		}
	})
}

func TestTimedOutPlexTapLetsPlayAskAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var delayed *delayedOpenEngine
		openEntered := make(chan struct{})
		h := newBubbleHarness(t,
			[]*fakeRelease{
				mkv("slow", 200_000, time.Minute),
				mkv("healthy", 200_000, time.Minute),
			},
			[]string{"slow", "healthy"},
			func(h *harness, o *Options) {
				o.PrepareTimeout = 150 * time.Millisecond
				delayed = &delayedOpenEngine{Engine: h.engine, blockID: "slow"}
				delayed.block.Store(true)
				h.testEngine = openNotifyEngine{Engine: delayed, target: "slow", notify: openEntered}
			},
		)

		caps := defaultCaps("shield-tap")
		caps.Protocol = "plex"
		tapCtx := core.WithPlexTapPreparation(t.Context())
		h.m.Prewarm(tapCtx, owner, movieKey, caps, core.PrewarmOptions{Reason: core.PrewarmDetail, PlayIntent: true})

		select {
		case <-openEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("tap prewarm never entered Open for slow")
		}

		// Joining Prepare times out waiting on the stalled tap open of "slow".
		ps1, err := h.m.Prepare(core.WithExplicitPlay(t.Context()), owner, movieKey, caps)
		if ps1 != nil || !errors.Is(err, core.ErrPlaybackSourceTimeout) {
			t.Fatalf("first press joining stalled tap = (%+v, %v), want ErrPlaybackSourceTimeout", ps1, err)
		}

		delayed.block.Store(false)
		ps2, err := h.m.Prepare(core.WithExplicitPlay(t.Context()), owner, movieKey, caps)
		if err != nil {
			t.Fatalf("second press failed: %v", err)
		}
		if ps2.Resolution.Release.ID != "slow" {
			t.Fatalf("second press selected %q, want slow", ps2.Resolution.Release.ID)
		}
		h.m.Stop(ps2.ID)
	})
}

type openNotifyEngine struct {
	core.Engine
	target string
	notify chan struct{}
}

func (e openNotifyEngine) Open(ctx context.Context, releaseID string, nzb []byte) (core.MediaSource, error) {
	if releaseID == e.target {
		select {
		case <-e.notify:
		default:
			close(e.notify)
		}
	}
	return e.Engine.Open(ctx, releaseID, nzb)
}

func TestTheNextViewerGetsTheVersionTheyPicked(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("auto", 200000, time.Minute), mkv("release", 200000, time.Minute)}, []string{"auto", "release"})
	caps := defaultCaps("viewer")
	h.resolver.mu.Lock()
	all := h.resolver.candidates
	h.resolver.candidates = all[:1]
	h.resolver.mu.Unlock()
	first, err := h.m.PrepareVariant(t.Context(), owner, movieKey, caps, "release")
	if err != nil || first.Resolution.Release.ID != "auto" {
		t.Fatalf("fallback: %+v, %v", first, err)
	}
	h.m.Stop(first.ID)
	h.resolver.mu.Lock()
	h.resolver.candidates = all
	h.resolver.mu.Unlock()
	next, err := h.m.PrepareVariant(t.Context(), friend, movieKey, caps, "release")
	if err != nil || next.Resolution.Release.ID != "release" {
		t.Fatalf("next pick: %+v, %v", next, err)
	}
}

func TestAutoDoesNotOpenTheFailedPickAgainInThisPress(t *testing.T) {
	release := mkv("release", 200000, time.Minute)
	release.OpenErr = core.ErrSourceUnavailable
	h := newHarness(t, []*fakeRelease{release, mkv("other", 200000, time.Minute)}, []string{"release", "other"})
	caps := defaultCaps("viewer")
	if ps, err := h.m.PrepareExactVariant(t.Context(), owner, movieKey, caps, "release"); err == nil || ps != nil {
		t.Fatalf("pick: %+v, %v", ps, err)
	}
	ps, err := h.m.Prepare(core.WithTriedVersion(t.Context(), "release"), owner, movieKey, caps)
	if err != nil || ps.Resolution.Release.ID != "other" {
		t.Fatalf("fallback: %+v, %v", ps, err)
	}
	h.engine.mu.Lock()
	defer h.engine.mu.Unlock()
	opened := false
	for _, id := range h.engine.opens {
		if id == "release" {
			if opened {
				t.Fatal("Auto opened the failed pick again")
			}
			opened = true
		}
	}
	if !opened {
		t.Fatal("the pick never opened")
	}
}

// One press of Play makes several choices. The copy that kept the first one waiting is left out of the next.
func TestASilentCopyIsAskedOncePerPress(t *testing.T) {
	for _, tc := range []struct {
		name  string
		other bool
	}{{"another copy is there", true}, {"it is the only copy", false}} {
		t.Run(tc.name, func(t *testing.T) {
			first := mkv("first", 200000, time.Minute)
			first.OpenErr = core.ErrPlaybackSourceTimeout // it sends nothing for a moment
			ids := []string{"first"}
			releases := []*fakeRelease{first}
			if tc.other {
				ids, releases = append(ids, "other"), append(releases, mkv("other", 200000, time.Minute))
			}
			h := newHarness(t, releases, ids)
			caps := defaultCaps("viewer")
			opened := func() (n int) {
				h.engine.mu.Lock()
				defer h.engine.mu.Unlock()
				for _, id := range h.engine.opens {
					if id == "first" {
						n++
					}
				}
				return n
			}
			press := core.WithPress(core.WithExplicitPlay(t.Context()))
			if ps, err := h.m.PrepareExactVariant(press, owner, movieKey, caps, "first"); err == nil {
				t.Fatalf("pick: %+v", ps)
			}
			picked := opened()
			if picked == 0 || !slices.Contains(core.TriedVersions(press), "first") {
				t.Fatalf("opened %d times, noted %v", picked, core.TriedVersions(press))
			}
			h.engine.mu.Lock()
			first.OpenErr = nil
			h.engine.mu.Unlock()
			want := "first"
			if tc.other {
				want = "other"
			}
			ps, err := h.m.Prepare(press, owner, movieKey, caps)
			if err != nil || ps.Resolution.Release.ID != want {
				t.Fatalf("same press: %+v, %v", ps, err)
			}
			if tc.other && opened() != picked {
				t.Fatal("the same press asked the silent copy again")
			}
			h.m.Stop(ps.ID)

			next, err := h.m.PrepareVariant(core.WithExplicitPlay(t.Context()), owner, movieKey, caps, "first")
			if err != nil || next.Resolution.Release.ID != "first" {
				t.Fatalf("next press: %+v, %v", next, err)
			}
		})
	}
}

type pressResolver struct {
	*fakeResolver
	requests chan core.ResolveRequest
}

func (r pressResolver) Resolve(ctx context.Context, req core.ResolveRequest) (*core.Resolution, error) {
	select {
	case r.requests <- req:
	default:
	}
	return r.fakeResolver.Resolve(ctx, req)
}

func TestOnlyCopyRetryKeepsViewer(t *testing.T) {
	requests := make(chan core.ResolveRequest, 2)
	h := newHarness(t, []*fakeRelease{mkv("only", 200000, time.Minute)}, []string{"only"}, func(h *harness, _ *Options) {
		h.testResolver = pressResolver{h.resolver, requests}
	})
	viewer := &core.User{ID: 27, Username: "viewer"}
	ctx := core.WithTriedVersion(core.WithExplicitPlay(t.Context()), "only")
	ps, err := h.m.Prepare(ctx, viewer, movieKey, defaultCaps("viewer"))
	if err != nil {
		t.Fatal(err)
	}
	defer h.m.Stop(ps.ID)
	if len(requests) != 2 {
		t.Fatalf("got %d resolver calls, want initial choice and retry", len(requests))
	}
	first, retry := <-requests, <-requests
	if !slices.Contains(first.Exclude, "only") || slices.Contains(retry.Exclude, "only") {
		t.Fatalf("exclusions %v -> %v", first.Exclude, retry.Exclude)
	}
	if first.User == nil || first.User.ID != viewer.ID || retry.User == nil || retry.User.ID != viewer.ID {
		t.Fatalf("viewer %v -> %v", first.User, retry.User)
	}
}
