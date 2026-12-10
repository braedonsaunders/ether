package resolver

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// stagedFakeHealth answers after a pretend first stage and hands the
// background verdict to the test.
type stagedFakeHealth struct {
	mu       sync.Mutex
	requests []*core.StagedHealth
	checks   int
}

func (h *stagedFakeHealth) Check(ctx context.Context, nzb []byte) (bool, error) {
	return h.CheckRelease(ctx, "", nzb)
}

func (h *stagedFakeHealth) CheckRelease(ctx context.Context, _ string, _ []byte) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.checks++
	if staged := core.StagedHealthFrom(ctx); staged != nil {
		staged.MarkStarted()
		h.requests = append(h.requests, staged)
	}
	return true, nil
}

func (h *stagedFakeHealth) last() (*core.StagedHealth, int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.requests) == 0 {
		return nil, h.checks
	}
	return h.requests[len(h.requests)-1], h.checks
}

func stagedService(t *testing.T, on bool, clock *fakeClock) (*Service, *stagedFakeHealth) {
	t.Helper()
	h := &stagedFakeHealth{}
	cfg := testCfg()
	cfg.Usenet.StagedHealth = on
	s := New(&fakeIndexer{}, h, nil, cfg, Options{Now: clock.now})
	t.Cleanup(func() { _ = s.Close() })
	return s, h
}

func playCtx(t *testing.T, allowed bool) context.Context {
	ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
	if allowed {
		ctx = core.AllowStagedHealth(ctx)
	}
	return ctx
}

func TestStagedHealthOffChecksWholeSample(t *testing.T) {
	clock := &fakeClock{t: time.Now()}
	s, h := stagedService(t, false, clock)
	v := s.validateOne(playCtx(t, true), rel("r1", "The.Signal.1999.1080p.WEB-DL.H.264-A", 4000))
	if !v.healthy || v.err != nil {
		t.Fatalf("validateOne = %+v", v)
	}
	if req, checks := h.last(); req != nil || checks != 1 {
		t.Fatalf("setting off: staged request %v after %d checks", req, checks)
	}
}

func TestStagedHealthNeedsReplaceablePlay(t *testing.T) {
	clock := &fakeClock{t: time.Now()}
	s, h := stagedService(t, true, clock)
	s.validateOne(playCtx(t, false), rel("r1", "The.Signal.1999.1080p.WEB-DL.H.264-A", 4000))
	if req, _ := h.last(); req != nil {
		t.Fatal("a Play that cannot replace its release was staged")
	}
	torrent := rel("t1", "The.Signal.1999.1080p.WEB-DL.H.264-T", 4000)
	torrent.Protocol, torrent.InfoHash = core.ProtocolTorrent, hashA
	if s.stagedHealthFor(playCtx(t, true), torrent, false) || s.stagedHealthFor(playCtx(t, true), rel("p", "x", 1), true) {
		t.Fatal("torrent or pinned release staged")
	}
}

func TestStagedHealthBackgroundDamageRecordsFailedCheck(t *testing.T) {
	clock := &fakeClock{t: time.Now()}
	s, h := stagedService(t, true, clock)
	r := rel("r1", "The.Signal.1999.1080p.WEB-DL.H.264-A", 4000)
	r.NZBURL = "https://indexer.test/get/r1" // keys the Usenet verdict cache
	v := s.validateOne(playCtx(t, true), r)
	if !v.healthy || v.err != nil {
		t.Fatalf("first stage = %+v", v)
	}
	req, _ := h.last()
	if req == nil || req.Quick {
		t.Fatalf("staged request = %+v, want a full staged check", req)
	}
	if !s.recentlyVerified(t.Context(), r.ID) {
		t.Fatal("first-stage pass not trusted while the background stage runs")
	}
	req.Done(core.StagedHealthResult{Err: fmt.Errorf("stream: background: %w", core.ErrArticleMissing)})
	if s.recentlyVerified(t.Context(), r.ID) {
		t.Fatal("damaged release still verified")
	}
	if !s.recentlyFailedHealth(r.ID) {
		t.Fatal("damaged release not marked as a failed check")
	}
	urlKey, hash, cid := s.usenetVerdictKeys(v.rel, v.nzb)
	if verdict, ok := s.usenetVerdicts.Lookup(s.now(), urlKey, hash, cid); !ok || verdict.Available {
		t.Fatalf("verdict = %+v %v, want unavailable", verdict, ok)
	}
	// The next Play fails the release without checking it again, as after
	// a failed check.
	_, before := h.last()
	if v := s.validateOne(playCtx(t, true), r); v.healthy && v.err == nil {
		t.Fatalf("damaged release validated again: %+v", v)
	}
	if _, after := h.last(); after != before {
		t.Fatal("damaged release re-checked")
	}
}

func TestStagedHealthTransientBackgroundDropsTrustOnly(t *testing.T) {
	clock := &fakeClock{t: time.Now()}
	s, h := stagedService(t, true, clock)
	r := rel("r1", "The.Signal.1999.1080p.WEB-DL.H.264-A", 4000)
	s.validateOne(playCtx(t, true), r)
	req, _ := h.last()
	req.Done(core.StagedHealthResult{Err: context.DeadlineExceeded})
	if s.recentlyVerified(t.Context(), r.ID) || s.recentlyFailedHealth(r.ID) {
		t.Fatal("an inconclusive background stage must drop the trust and mark nothing")
	}
}

func TestStagedHealthQuickRecheckAfterTrustExpires(t *testing.T) {
	clock := &fakeClock{t: time.Now()}
	s, h := stagedService(t, true, clock)
	ctx := playCtx(t, true)
	r := rel("r1", "The.Signal.1999.1080p.WEB-DL.H.264-A", 4000)
	r.PubDate = clock.now().Add(-2 * 24 * time.Hour) // a young post: 24 h window
	s.validateOne(ctx, r)
	first, checks := h.last()
	first.Done(core.StagedHealthResult{})
	// Within the 6 h trust: no check at all.
	clock.add(5 * time.Hour)
	s.validateOne(ctx, r)
	if _, n := h.last(); n != checks {
		t.Fatal("trusted release re-checked")
	}
	// Trust expired, pass 7 h ago: a quick re-check, never none.
	clock.add(2 * time.Hour)
	s.validateOne(ctx, r)
	req, n := h.last()
	if n != checks+1 || req == first || !req.Quick {
		t.Fatalf("after 7 h: request %+v after %d checks, want a quick re-check", req, n)
	}
	req.Done(core.StagedHealthResult{})
	// A pass older than the young post's window: a full staged check.
	clock.add(30 * time.Hour)
	s.validateOne(ctx, r)
	if req, _ := h.last(); req.Quick {
		t.Fatal("stale pass still got a quick re-check")
	}
	if w := quickRecheckWindowFor(core.Release{PubDate: clock.now().Add(-60 * 24 * time.Hour)}, clock.now()); w != quickRecheckVeteranWin {
		t.Fatalf("old post window = %v", w)
	}
}

func TestStagedHealthPruneRetention(t *testing.T) {
	for _, on := range []bool{false, true} {
		clock := &fakeClock{t: time.Now()}
		s, _ := stagedService(t, on, clock)
		s.markVerified(t.Context(), "r1")
		clock.add(7 * time.Hour)
		if _, err := s.Prune(t.Context()); err != nil {
			t.Fatal(err)
		}
		_, kept := s.lastVerifiedAt(t.Context(), "r1")
		if kept != on {
			t.Fatalf("staged health %v: pass kept after 7 h = %v", on, kept)
		}
		if s.recentlyVerified(t.Context(), "r1") {
			t.Fatalf("staged health %v: 6 h trust extended", on)
		}
	}
}
