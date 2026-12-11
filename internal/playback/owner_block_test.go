package playback

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A stream on a release the owner blocks moves to the next ready release
// at the viewer's position.
func TestSwitchOffReleaseMovesStreamAtSamePosition(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("A", 100_000, 100*time.Second), mkv("B", 100_000, 100*time.Second)}, []string{"A", "B"})
	ps := h.prepare(owner, movieKey, "c1")
	hls := h.tr.addHLS(ps.ID)
	h.m.PlaybackSessionProgress(ps.ID, 44*time.Second, "playing")
	_ = h.resolver.MarkBad(context.Background(), "A", "Fake")

	got := h.m.SwitchOffRelease(context.Background(), "A", "Fake")
	if len(got) != 1 || got[0].Outcome != ReleaseSwitched || got[0].SessionID != ps.ID {
		t.Fatalf("results = %+v, want one switched stream", got)
	}
	if sw := awaitSwap(t, hls); sw.At != 44*time.Second {
		t.Fatalf("switched at %v, want the viewer's 44s", sw.At)
	}
	st, ok := h.m.Session(ps.ID)
	if !ok || st.Resolution.Release.ID != "B" {
		t.Fatalf("session = %+v, want it playing B", st)
	}
}

// With no ready alternate the switch searches afresh, and the blocked
// release is excluded from that search.
func TestSwitchOffReleaseSearchesAfreshWithoutBlockedRelease(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("A", 100_000, 100*time.Second), mkv("B", 100_000, 100*time.Second)}, []string{"A", "B"})
	ps := h.prepare(owner, movieKey, "c1")
	h.tr.addHLS(ps.ID)
	s := h.m.lookup(ps.ID)
	s.mu.Lock()
	s.alternates = nil
	s.mu.Unlock()
	_ = h.resolver.MarkBad(context.Background(), "A", "Wrong audio")
	before := h.resolver.callCount()

	got := h.m.SwitchOffRelease(context.Background(), "A", "Wrong audio")
	if len(got) != 1 || got[0].Outcome != ReleaseSwitched {
		t.Fatalf("results = %+v, want a switch after a fresh search", got)
	}
	if h.resolver.callCount() <= before {
		t.Fatal("no fresh search ran")
	}
	h.resolver.mu.Lock()
	last := h.resolver.excludes[len(h.resolver.excludes)-1]
	h.resolver.mu.Unlock()
	if !slices.Contains(last, "A") {
		t.Fatalf("fresh search exclude = %v, want the blocked release", last)
	}
	if st, _ := h.m.Session(ps.ID); st.Resolution.Release.ID != "B" {
		t.Fatalf("playing %s, want B", st.Resolution.Release.ID)
	}
}

// When nothing else is playable the stream keeps playing the blocked
// release instead of stopping.
func TestSwitchOffReleaseKeepsPlayingWithoutAlternate(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("A", 100_000, 100*time.Second)}, []string{"A"})
	ps := h.prepare(owner, movieKey, "c1")
	h.tr.addHLS(ps.ID)
	_ = h.resolver.MarkBad(context.Background(), "A", "Out of sync")

	got := h.m.SwitchOffRelease(context.Background(), "A", "Out of sync")
	if len(got) != 1 || got[0].Outcome != ReleaseKeptNoAlternate {
		t.Fatalf("results = %+v, want the stream kept", got)
	}
	st, ok := h.m.Session(ps.ID)
	if !ok || st.Resolution == nil || st.Resolution.Release.ID != "A" {
		t.Fatalf("session = %+v (live %t), want it still playing A", st, ok)
	}
}

// A direct-play byte-range client that cannot restart onto a remux keeps
// its release; the block applies from its next Play.
func TestSwitchOffReleaseKeepsNonRestartableDirectPlay(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("A", 100_000, 100*time.Second), mkv("B", 100_000, 100*time.Second)}, []string{"A", "B"})
	caps := defaultCaps("8:jellyfinappletv")
	caps.Protocol = "jellyfin"
	ps, err := h.m.PrepareSurface(context.Background(), owner, movieKey, caps, "", false)
	if err != nil {
		t.Fatalf("PrepareSurface: %v", err)
	}
	h.m.MarkSurfaceOpened(ps.ID)
	h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionDirectPlay, VideoCopy: true, AudioCopy: true})
	h.m.PlaybackSessionProgress(ps.ID, 44*time.Second, "playing")
	_ = h.resolver.MarkBad(context.Background(), "A", "Broken")
	opens := h.engine.openCount()

	got := h.m.SwitchOffRelease(context.Background(), "A", "Broken")
	if len(got) != 1 || got[0].Outcome != ReleaseKeptCannotSwitch {
		t.Fatalf("results = %+v, want the stream kept (cannot switch)", got)
	}
	st, ok := h.m.Session(ps.ID)
	if !ok || st.Resolution.Release.ID != "A" || st.RequiresRemux || h.m.RequiresRemux(ps.ID) {
		t.Fatalf("non-restartable session changed: ok=%t state=%+v", ok, st)
	}
	if n := h.engine.openCount(); n != opens {
		t.Fatalf("opened %d replacements, want none", n-opens)
	}
}

// A version the viewer picked is still moved off when the owner blocks it.
func TestSwitchOffReleaseMovesPickedVersion(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("A", 100_000, 100*time.Second), mkv("B", 100_000, 100*time.Second)}, []string{"A", "B"})
	ps := h.prepare(owner, movieKey, "c1")
	h.tr.addHLS(ps.ID)
	s := h.m.lookup(ps.ID)
	s.mu.Lock()
	s.prefer, s.exact, s.binding = "A", true, core.SourceBindingExplicit
	s.mu.Unlock()
	_ = h.resolver.MarkBad(context.Background(), "A", "Fake")

	got := h.m.SwitchOffRelease(context.Background(), "A", "Fake")
	if len(got) != 1 || got[0].Outcome != ReleaseSwitched {
		t.Fatalf("results = %+v, want the picked stream switched", got)
	}
	if st, _ := h.m.Session(ps.ID); st.Resolution.Release.ID != "B" {
		t.Fatalf("playing %s, want B", st.Resolution.Release.ID)
	}
}
