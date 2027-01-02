package playback

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestDownfailoverPreparationAndMemory(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("A", 300_000, time.Minute)}, []string{"A"})
	ps := h.prepare(owner, movieKey, "parallel")
	s := h.m.lookup(ps.ID)
	entered := make(chan string, 3)
	release := make(chan struct{})
	h.m.deps.FetchNZB = func(ctx context.Context, r core.Release) ([]byte, error) {
		entered <- r.ID
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return nil, core.ErrNotAvailable
	}
	done := make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	go func() {
		defer close(done)
		h.m.raceAlternates(ctx, s, nil, []core.Release{{ID: "B"}, {ID: "C"}, {ID: "D"}}, nil, 3, nil, nil)
	}()
	for range 3 {
		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatal("preparation waited for an earlier candidate")
		}
	}
	close(release)
	<-done
	bad := core.Release{ID: "incomplete"}
	h.m.rememberOpenFailure(t.Context(), s, bad, fmt.Errorf("release is incomplete: %w", core.ErrArticleMissing))
	other := &session{ident: s.ident}
	if !h.m.releaseRejected(t.Context(), s, bad) || h.m.releaseRejected(t.Context(), other, bad) {
		t.Fatal("the failed open must stay with its play")
	}
	h.m.rememberOpenFailure(t.Context(), s, core.Release{ID: "timeout"}, context.DeadlineExceeded)
	if h.m.releaseRejected(t.Context(), s, core.Release{ID: "timeout"}) {
		t.Fatal("transient failure remembered as permanent")
	}
}

func TestAnotherViewerCanOpenTheCopyThatFailed(t *testing.T) {
	release := mkv("release", 200000, time.Minute)
	release.OpenErr = core.ErrArticleMissing
	h := newHarness(t, []*fakeRelease{release, mkv("other", 200000, time.Minute)}, []string{"release", "other"})
	first := h.prepare(owner, movieKey, "viewer")
	s := h.m.lookup(first.ID)
	if first.Resolution.Release.ID != "other" || !s.openFailed("release") {
		t.Fatal("the failed open did not give way")
	}
	// The resolver has its own verdict. Once it allows the copy again,
	// only the first play should still skip it.
	h.resolver.mu.Lock()
	delete(h.resolver.bad, "release")
	h.resolver.mu.Unlock()
	h.engine.mu.Lock()
	release.OpenErr = nil
	h.engine.mu.Unlock()
	next := h.prepare(friend, movieKey, "viewer")
	if next.Resolution.Release.ID != "release" {
		t.Fatal("the other viewer inherited the failed open")
	}
	if !h.m.releaseRejected(t.Context(), s, core.Release{ID: "release"}) {
		t.Fatal("the first play would open the same copy twice")
	}
}

func TestAnEncoderFileFailureEndsWithItsPlay(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("release", 200000, time.Minute), mkv("other", 200000, time.Minute)}, []string{"release", "other"})
	first := h.prepare(owner, movieKey, "viewer")
	input := h.m.InputURL(first.ID)
	h.m.NoteEncoderInputFailure(first.ID, input, &core.PlaybackFileError{Cause: fmt.Errorf("damaged file")})
	if err := h.m.FailoverInput(t.Context(), first.ID, input, 0); err != nil {
		t.Fatal(err)
	}
	if ps, ok := h.m.Session(first.ID); !ok || ps.Resolution.Release.ID != "other" {
		t.Fatal("encoder did not move to the other copy")
	}
	h.m.Stop(first.ID)
	next := h.prepare(friend, movieKey, "viewer")
	if next.Resolution.Release.ID != "release" {
		t.Fatal("the next play inherited the encoder failure")
	}
}
