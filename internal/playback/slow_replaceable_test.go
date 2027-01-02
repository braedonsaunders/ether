package playback

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestPrepareSpeedAlternateSkipsExplicitPick(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("A", 300_000, time.Minute)}, []string{"A"})
	ps := h.prepare(owner, movieKey, "explicit-no-standby")
	s := h.m.lookup(ps.ID)
	s.mu.Lock()
	s.binding = core.SourceBindingExplicit
	s.exact = true
	s.exp.pictureAt = time.Now()
	s.mu.Unlock()
	g := s.current()
	<-g.indexReady

	h.m.prepareSpeedAlternate(g)

	g.standby.mu.Lock()
	started := g.standby.started
	g.standby.mu.Unlock()
	if started {
		t.Fatal("prepareSpeedAlternate started standby for an explicit non-replaceable pick")
	}
}

func TestDownFailoverNonReplaceableNotesMiss(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("A", 300_000, time.Minute)}, []string{"A"})
	ps := h.prepare(owner, movieKey, "explicit-miss")
	s := h.m.lookup(ps.ID)
	s.mu.Lock()
	s.binding = core.SourceBindingExplicit
	s.exact = true
	s.exp.pictureAt = time.Now()
	s.mu.Unlock()
	g := s.current()
	<-g.indexReady

	_, err := h.m.failoverWith(context.Background(), s, g, 10*time.Second, failoverOpts{
		reason:     "source slower than playback",
		down:       true,
		slowSource: true,
	})
	if !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("failoverWith err = %v, want ErrNotAvailable", err)
	}
	s.mu.Lock()
	misses := s.downMisses
	s.mu.Unlock()
	if misses != 1 {
		t.Fatalf("downMisses = %d, want 1", misses)
	}
}
