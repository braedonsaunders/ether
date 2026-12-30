package playback

import (
	"bytes"
	"context"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestSourcePreferenceInvalidatesRememberedRelease(t *testing.T) {
	for _, tc := range []struct{ name, mode, oldProtocol, newProtocol string }{
		{"debrid", "debrid", "", core.ProtocolTorrent},
		{"usenet", "usenet", core.ProtocolTorrent, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, []*fakeRelease{mkv("old", 10000, time.Minute), mkv("new", 10000, time.Minute)}, []string{"new"})
			ctx := context.Background()
			caps := defaultCaps("client")
			old := core.Release{ID: "old", Protocol: tc.oldProtocol}
			fresh := core.Release{ID: "new", Protocol: tc.newProtocol}
			if err := h.m.Remember(ctx, owner, movieKey, caps, &core.Resolution{Release: old, NZB: []byte("nzb-old")}); err != nil {
				t.Fatal(err)
			}
			h.cfg.Resolver.SourcePreference = tc.mode
			h.m.SetConfig(h.cfg)
			if rp, err := h.m.ResumeFor(ctx, owner, movieKey, caps); err != nil || rp != nil {
				t.Fatalf("stale source still reusable: %+v %v", rp, err)
			}
			ps := h.prepare(owner, movieKey, "client")
			if ps.Resolution.Release.ID != "new" || h.resolver.callCount() != 1 {
				t.Fatalf("Prepare bypassed resolver: %+v", ps.Resolution.Release)
			}
			h.m.Stop(ps.ID)
			if err := h.m.Remember(ctx, owner, movieKey, caps, &core.Resolution{Release: fresh, NZB: []byte("nzb-new")}); err != nil {
				t.Fatal(err)
			}
			rp, err := h.m.ResumeFor(ctx, owner, movieKey, caps)
			if err != nil || rp == nil || rp.ReleaseID() != "new" {
				t.Fatalf("preferred source not remembered: %+v %v", rp, err)
			}
		})
	}
}

func TestAutoSourceKeepsRememberedRelease(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("old", 10000, 136*time.Minute)}, nil)
	ctx := context.Background()
	caps := defaultCaps("client")
	if err := h.m.Remember(ctx, owner, movieKey, caps, &core.Resolution{Release: core.Release{ID: "old"}, NZB: []byte("nzb-old")}); err != nil {
		t.Fatal(err)
	}
	h.cfg.Resolver.SourcePreference = "auto"
	h.m.SetConfig(h.cfg)
	ps := h.prepare(owner, movieKey, "client")
	if ps.Resolution.Release.ID != "old" || h.resolver.callCount() != 0 {
		t.Fatal("auto must reuse the remembered source")
	}
}

func TestRememberedRebootCannotBypassSeriesIdentity(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("old", 10000, 58*time.Minute), mkv("correct", 10000, 58*time.Minute)}, []string{"correct"})
	h.catalog.titles[epKey].ShowYear = 2005
	caps := defaultCaps("series-client")
	old := core.Release{ID: "old", Info: core.ReleaseInfo{Year: 2023}}
	if err := h.m.Remember(t.Context(), owner, epKey, caps, &core.Resolution{Release: old, NZB: []byte("nzb-old")}); err != nil {
		t.Fatal(err)
	}
	ps := h.prepare(owner, epKey, "series-client")
	if ps.Resolution.Release.ID != "correct" || h.resolver.callCount() != 1 {
		t.Fatalf("stored reboot bypassed identity: %+v", ps.Resolution.Release)
	}
}

type accountResolver struct {
	*fakeResolver
	refused atomic.Bool
}

func (r *accountResolver) PlaybackAccountAvailable(rel core.Release) bool {
	return !r.refused.Load() || rel.Protocol != core.ProtocolTorrent
}

func TestResumeRechecksPlaybackAccount(t *testing.T) {
	r := &accountResolver{}
	h := newHarness(t, []*fakeRelease{mkv("old", 10000, time.Minute)}, nil, func(h *harness, _ *Options) {
		r.fakeResolver = h.resolver
		h.testResolver = r
	})
	caps := defaultCaps("client")
	old := core.Release{ID: "old", Protocol: core.ProtocolTorrent}
	if err := h.m.Remember(t.Context(), owner, movieKey, caps, &core.Resolution{Release: old, NZB: []byte("nzb-old")}); err != nil {
		t.Fatal(err)
	}
	for _, enabled := range []bool{false, true} {
		r.refused.Store(!enabled)
		rp, err := h.m.ResumeFor(t.Context(), owner, movieKey, caps)
		if err != nil || (rp != nil) != enabled || h.m.cachedSourceAllowed(old) != enabled {
			t.Errorf("account enabled %t: resume %v, %v", enabled, rp, err)
		}
	}
}

func TestOpenLinkSurvivesAccountRefusal(t *testing.T) {
	r := &accountResolver{}
	h := newHarness(t, []*fakeRelease{mkv("open", 100000, time.Minute), mkv("next", 100000, time.Minute)}, []string{"open", "next"}, func(h *harness, _ *Options) {
		r.fakeResolver = h.resolver
		r.candidates[0].Protocol = core.ProtocolTorrent
		h.testResolver = r
	})
	caps := defaultCaps("client")
	caps.Protocol = "plex"
	prepare := func() *core.PlaySession {
		t.Helper()
		ps, err := h.m.Prepare(t.Context(), owner, movieKey, caps)
		if err != nil {
			t.Fatal(err)
		}
		return ps
	}
	ps := prepare()
	read := func(header string, offset int64) {
		t.Helper()
		w := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/", nil)
		req.Header.Set("Range", header)
		h.m.ServeRange(w, req, ps.ID)
		if w.Code != 206 || !bytes.Equal(w.Body.Bytes(), expected("open", offset, 1000)) {
			t.Fatalf("range %s gave status %d and %d bytes", header, w.Code, w.Body.Len())
		}
	}
	read("bytes=0-999", 0)
	r.refused.Store(true)
	r.mu.Lock()
	r.candidates = r.candidates[1:]
	r.mu.Unlock()
	for _, state := range []string{"playing", "paused"} {
		h.m.Timeline(owner.ID, movieKey, state)
		if again := prepare(); again.ID != ps.ID {
			t.Fatalf("%s link replaced by %s", state, again.Resolution.Release.ID)
		}
		read("bytes=50000-50999", 50000)
	}
	h.m.Timeline(owner.ID, movieKey, "stopped")
	if next := prepare(); next.Resolution.Release.ID != "next" {
		t.Fatal("new play reused the refused account")
	}
}

// The pin applied throughout resolution. Its account disappears at the
// playback manager's final check, before the media source opens.
type disappearingPin struct{ accountResolver }

func (r *disappearingPin) PinnedReleaseID(core.ResolveRequest) string {
	if r.refused.Load() {
		return ""
	}
	return "pinned"
}

func (r *disappearingPin) PlaybackAccountAvailable(rel core.Release) bool {
	if rel.ID == "pinned" {
		r.refused.Store(true)
		r.mu.Lock()
		r.candidates = []core.Release{{ID: "other", Name: "Release.other"}}
		r.mu.Unlock()
	}
	return r.accountResolver.PlaybackAccountAvailable(rel)
}

func TestPinLosesAccountAtOpen(t *testing.T) {
	r := &disappearingPin{}
	h := newHarness(t, []*fakeRelease{mkv("pinned", 10000, time.Minute), mkv("other", 10000, time.Minute)}, []string{"pinned"}, func(h *harness, _ *Options) {
		r.fakeResolver = h.resolver
		r.candidates[0].Protocol = core.ProtocolTorrent
		h.testResolver = r
	})
	ps := h.prepare(owner, movieKey, "client")
	if !r.refused.Load() || ps.Resolution.Release.ID != "other" || r.isBad("pinned") {
		t.Fatal("account loss during open must skip the pin for this play without marking the copy bad")
	}
}
