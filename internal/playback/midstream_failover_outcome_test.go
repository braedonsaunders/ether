package playback

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestMidStreamErrorDoesNotEmitEmptyNoRelease(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("A", 300_000, time.Minute)}, []string{"A"})
	ps := h.prepare(owner, movieKey, "midstream-outcome")
	s := h.m.lookup(ps.ID)
	s.mu.Lock()
	s.exp.pictureAt = time.Now()
	s.viewing.watched = 15 * time.Minute
	s.mu.Unlock()

	var got Event
	unsub := h.m.Subscribe(func(ev Event) {
		if ev.Kind == "error" && ev.Session != nil && ev.Session.ID == s.id {
			got = ev
		}
	})
	defer unsub()

	h.m.emitEvent("error", s, core.ErrNotAvailable)

	if got.Session == nil {
		t.Fatal("expected error event to be published")
	}
	if got.Session.AttemptOutcome.State != core.AttemptFailed {
		t.Fatalf("AttemptOutcome.State = %q, want %q", got.Session.AttemptOutcome.State, core.AttemptFailed)
	}
	if got.Session.AttemptOutcome.Code != "source_unavailable" {
		t.Fatalf("AttemptOutcome.Code = %q, want source_unavailable", got.Session.AttemptOutcome.Code)
	}
	if got.Session.AttemptOutcome.Detail == "no release found yet" {
		t.Fatalf("AttemptOutcome.Detail = %q, must not report startup no-release text", got.Session.AttemptOutcome.Detail)
	}
}

func TestMidStreamFailoverExhaustionUsesSourceUnavailable(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("A", 300_000, time.Minute)}, []string{"A"})
	ps := h.prepare(owner, movieKey, "midstream-failover-exhaust")
	s := h.m.lookup(ps.ID)
	s.mu.Lock()
	s.exp.pictureAt = time.Now()
	s.viewing.watched = 10 * time.Minute
	s.mu.Unlock()
	g := s.current()
	<-g.indexReady

	var got Event
	unsub := h.m.Subscribe(func(ev Event) {
		if ev.Kind == "error" && ev.Session != nil && ev.Session.ID == s.id {
			got = ev
		}
	})
	defer unsub()

	_, err := h.m.failoverWith(context.Background(), s, g, 30*time.Second, failoverOpts{
		reason: "source read failed during direct play",
	})
	if err == nil {
		t.Fatal("expected failoverWith error when no alternates exist")
	}
	if got.Session == nil {
		t.Fatal("expected error event from failoverWith exhaustion")
	}
	if got.Session.AttemptOutcome.State == core.AttemptEmpty || got.Session.AttemptOutcome.Code == "no_release" {
		t.Fatalf("AttemptOutcome = %+v, must not be empty/no_release after playback started", got.Session.AttemptOutcome)
	}
}

// What the source itself said is kept, over the search that found no other copy.
func TestFailureOfAFilmThatPlayedNamesItsSource(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("A", 300_000, time.Minute)}, []string{"A"})
	ps := h.prepare(owner, movieKey, "played-and-lost")
	s := h.m.lookup(ps.ID)
	broken := errors.New("the disk is gone")
	g := s.current()
	g.mu.Lock()
	g.readFailure = broken
	g.mu.Unlock()
	shown := func() error {
		return s.shownFailure(s.snapshot(time.Now()), core.ErrNotAvailable)
	}
	if err := shown(); !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("before the first picture: %v", err)
	}
	s.mu.Lock()
	s.viewing.watched = 15 * time.Minute
	s.mu.Unlock()
	if err := shown(); !errors.Is(err, broken) {
		t.Fatalf("after 15 minutes: %v, want what the source said", err)
	}
	if err := s.shownFailure(s.snapshot(time.Now()), core.ErrUnauthorized); !errors.Is(err, core.ErrUnauthorized) {
		t.Fatalf("another reason is replaced: %v", err)
	}
}
