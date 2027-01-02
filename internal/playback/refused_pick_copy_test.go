package playback

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A copy that is only prepared is not played: it gets no second NZB copy until it opens.
func TestOnlyAnOpenedCopyCountsAsPlayed(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("A", 10_000, time.Minute)}, []string{"A"}, withPlaybackDB)
	var mu sync.Mutex
	var played []string
	h.m.deps.PlayedNZB = func(_ context.Context, r core.Release) {
		mu.Lock()
		defer mu.Unlock()
		played = append(played, r.ID)
	}
	check := func(want ...string) {
		t.Helper()
		h.m.waitResumeSaves()
		mu.Lock()
		defer mu.Unlock()
		if !slices.Equal(played, want) {
			t.Fatalf("played copies = %v, want %v", played, want)
		}
	}
	ps, err := h.m.PrepareSurface(t.Context(), owner, movieKey, defaultCaps("tv"), "", false)
	if err != nil {
		t.Fatal(err)
	}
	check()
	if !h.m.MarkSurfaceOpened(ps.ID) {
		t.Fatal("the source was not opened")
	}
	check("A")
}
