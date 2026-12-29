package resolver

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/vault"
)

// providerHealth is a check that waits for a provider. Every beat it gets an answer;
// without one it hangs until it is cancelled.
type providerHealth struct {
	beat, takes time.Duration
	hidden      string // this copy's files have to be identified first
	checks      atomic.Int32
	ended       atomic.Value
}

func (h *providerHealth) Check(ctx context.Context, nzb []byte) (bool, error) {
	h.checks.Add(1)
	if h.hidden != "" && string(nzb) == "nzb:"+h.hidden {
		ctx, cancel := core.ObfuscatedHealthContext(ctx)
		if cancel == nil {
			return false, errors.New("no time to identify the files")
		}
		defer cancel()
		<-ctx.Done()
		h.ended.Store(ctx.Err())
		return false, fmt.Errorf("%w: %w", core.ErrSourceLayoutUnknown, ctx.Err())
	}
	started := time.Now()
	for h.beat == 0 || time.Since(started) < h.takes {
		var beat <-chan time.Time
		if h.beat > 0 {
			beat = time.After(h.beat)
		}
		select {
		case <-ctx.Done():
			h.ended.Store(ctx.Err())
			return false, ctx.Err()
		case <-beat:
			core.NoteProviderAnswer(ctx)
		}
	}
	return true, nil
}

func (h *providerHealth) VerifyArticles(ctx context.Context, _, _ []string) (bool, error) {
	return h.Check(ctx, nil)
}

// A check in a Play that gets no answer for two seconds is given up: it is cancelled, which
// does not count against the provider, no other copy is checked first, and the copy is
// opened. One that is only slow to finish is waited for.
func TestPlayGivesUpACheckThatGetsNoAnswer(t *testing.T) {
	for _, tc := range []struct {
		name   string
		h      *providerHealth
		silent bool
		took   time.Duration
	}{
		{"no answer", &providerHealth{}, true, silentCheckTime},
		{"slow answers", &providerHealth{beat: 1500 * time.Millisecond, takes: 3 * time.Second}, false, 3 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := New(&fakeIndexer{releases: continuationReleases(1)}, tc.h, nil, testCfg(), Options{HealthTTL: -1})
				defer s.Close()
				ctx := core.WithIndexerPurpose(core.WithExplicitPlay(t.Context()), core.IndexerPurposePlayback)
				pressed := time.Now()
				res, err := s.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: webCaps()})
				took := time.Since(pressed)
				if err != nil || res.Release.ID != "source00" || took < tc.took || took > tc.took+500*time.Millisecond {
					t.Fatalf("Play = %s, %v after %s; want source00 after %s", played(res), err, took, tc.took)
				}
				if res.UnverifiedPlaybackFallback != tc.silent || res.SilentFor > 0 != tc.silent {
					t.Errorf("opened unchecked %t, silent for %s; want silent %t", res.UnverifiedPlaybackFallback, res.SilentFor, tc.silent)
				}
				if ended, _ := tc.h.ended.Load().(error); tc.silent && (!errors.Is(ended, context.Canceled) || errors.Is(ended, context.DeadlineExceeded)) {
					t.Errorf("the check ended with %v, want it cancelled", ended)
				}
				if n := tc.h.checks.Load(); n != 1 {
					t.Errorf("%d checks, want 1", n)
				}
			})
		})
	}
}

// The files of most large copies have to be identified first, which has a longer limit of
// its own. Without an answer that is given up as well. What such a copy holds is not known,
// so the next one is opened.
func TestPlayGivesUpIdentifyingFilesWithoutAnAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &providerHealth{hidden: "source00"}
		s := New(&fakeIndexer{releases: continuationReleases(2)}, h, nil, testCfg(), Options{HealthTTL: -1})
		defer s.Close()
		ctx := core.WithIndexerPurpose(core.WithExplicitPlay(t.Context()), core.IndexerPurposePlayback)
		pressed := time.Now()
		res, err := s.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: webCaps()})
		took := time.Since(pressed)
		if err != nil || res.Release.ID != "source01" || took > silentCheckTime+2*time.Second {
			t.Fatalf("Play = %s, %v after %s; want source01 within %s", played(res), err, took, silentCheckTime+2*time.Second)
		}
		if ended, _ := h.ended.Load().(error); !errors.Is(ended, context.Canceled) {
			t.Errorf("identifying ended with %v, want it cancelled", ended)
		}
	})
}

// A picked copy of Ether's own list has a check of its own. Without an answer it is given
// up the same way: the copy is opened, not searched for or checked a second time, and it
// is not marked as dead.
func TestAPickedKeptCopyIsOpenedWhenItsCheckGetsNoAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &providerHealth{}
		v := &replayVault{entry: vault.Entry{Key: "sample", Kind: vault.KindUsenet, Name: "The.Signal.1999.1080p.WEB-DL.H264-GRP", Size: 8000 << 20, Health: vault.HealthOK}}
		idx := &fakeIndexer{releases: continuationReleases(1)}
		s := New(idx, h, nil, testCfg(), Options{Vault: v, Verifier: h, HealthTTL: -1})
		defer s.Close()
		ctx := core.WithIndexerPurpose(core.WithExplicitPlay(t.Context()), core.IndexerPurposePlayback)
		pressed := time.Now()
		res, err := s.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: webCaps(), Prefer: "vault-sample"})
		took := time.Since(pressed)
		if err != nil || res.Release.ID != "vault-sample" || res.SilentFor == 0 || took > silentCheckTime+500*time.Millisecond {
			t.Fatalf("Play = %s, %v after %s; want the picked copy, opened after %s", played(res), err, took, silentCheckTime)
		}
		if n := h.checks.Load(); n != 1 || idx.searches.Load() != 0 || v.entry.Health != vault.HealthOK {
			t.Errorf("%d checks, %d searches, health %v; want one check and nothing marked", n, idx.searches.Load(), v.entry.Health)
		}
	})
}

// A picked copy that was only saved a moment ago, beside another version, has no result of
// a check yet. It opens as fast as one that is not saved, and is checked once it plays.
func TestAPickedCopySavedWithoutAResultOpensAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &providerHealth{beat: 900 * time.Millisecond, takes: 20 * time.Second}
		v := &replayVault{entry: vault.Entry{Key: "sample", Kind: vault.KindUsenet, Name: "The.Signal.1999.1080p.WEB-DL.H264-GRP", Size: 8000 << 20}}
		idx := &fakeIndexer{releases: continuationReleases(1)}
		s := New(idx, h, nil, testCfg(), Options{Vault: v, Verifier: h, HealthTTL: -1})
		defer s.Close()
		ctx := core.WithIndexerPurpose(core.WithExplicitPlay(t.Context()), core.IndexerPurposePlayback)
		pressed := time.Now()
		res, err := s.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: webCaps(), Prefer: "vault-sample", PreferredOnly: true})
		took := time.Since(pressed)
		if err != nil || res.Release.ID != "vault-sample" || !res.DeferredPlaybackHealth || took > 500*time.Millisecond {
			t.Fatalf("Play = %s, %v after %s; want the picked copy at once", played(res), err, took)
		}
		if n := h.checks.Load(); n != 0 || idx.searches.Load() != 0 || v.entry.Health != vault.HealthUnknown {
			t.Errorf("%d checks, %d searches, health %v; want none and nothing marked", n, idx.searches.Load(), v.entry.Health)
		}
	})
}

// The watch hands on what it sees, and the work nobody waits for has none.
func TestWatchOfACheckHandsOnWhatItReceives(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var got int
		ctx := core.WithSourceProgress(t.Context(), &core.SourceProgress{Received: func(n int) { got += n }})
		ctx, _ = withUnverifiedPool(ctx)
		watched, silent, end := watchSilence(ctx, "x", func() {})
		defer end()
		for range 4 {
			time.Sleep(silentCheckTime - 200*time.Millisecond)
			core.SourceProgressFrom(watched).Received(10)
		}
		if watched.Err() != nil || silent() || got != 40 {
			t.Fatalf("ended %v, silent %t, handed on %d", watched.Err(), silent(), got)
		}
		time.Sleep(silentCheckTime + 200*time.Millisecond)
		if watched.Err() == nil || !silent() || t.Context().Err() != nil {
			t.Fatalf("still waits: %v, silent %t", watched.Err(), silent())
		}
	})
	rel := continuationReleases(1)[0]
	speculative, _ := core.WithSpeculative(t.Context())
	if ctx, _ := withUnverifiedPool(speculative); opensAnyway(ctx, rel) {
		t.Error("speculative work gives up a check early")
	}
}
