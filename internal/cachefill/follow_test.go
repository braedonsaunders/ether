package cachefill

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestFollowDaysKeepsQuietShowOnShelf(t *testing.T) {
	m, c, cat, w, now := selectionHarness(t)
	series(cat, 10, 0.01, now)
	c.SpeculativeWarming = "off"
	c.PreloadEpisodesAhead = 1
	// Last watched 20 days ago: past the default week, inside a month.
	completed(w, 1, core.EpisodeKey(10, 1, 1), now.Add(-20*24*time.Hour))
	next := core.EpisodeKey(10, 1, 2)
	plan, err := m.selectCandidates(context.Background(), *c, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, cand := range plan.Candidates {
		if cand.Key == next {
			t.Fatalf("default follow window kept a show last watched 20 days ago: %+v", plan.Candidates)
		}
	}
	c.PreloadFollowDays = 30
	plan, err = m.selectCandidates(context.Background(), *c, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Candidates) != 1 || plan.Candidates[0].Key != next || !plan.Shows[core.ShowKey(10)] {
		t.Fatalf("30-day follow window lost the next episode: %+v", plan.Candidates)
	}
}

func TestWakeForEpisodesOnlyForFollowedShows(t *testing.T) {
	m, c, cat, w, now := selectionHarness(t)
	series(cat, 10, 0.01, now)
	series(cat, 20, 0.01, now)
	c.SpeculativeWarming = "off"
	c.PreloadEpisodesAhead = 1
	c.PreloadMaxTitles = 10
	completed(w, 1, core.EpisodeKey(10, 1, 1), now.Add(-time.Hour))
	if err := m.pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	drain := func() bool {
		select {
		case <-m.wake:
			return true
		default:
			return false
		}
	}
	drain()
	m.WakeForEpisodes(context.Background(), []core.RatingKey{core.EpisodeKey(20, 1, 3), core.ShowKey(10)})
	if drain() {
		t.Fatal("an episode of an unfollowed show woke the shelf")
	}
	m.WakeForEpisodes(context.Background(), []core.RatingKey{core.EpisodeKey(10, 1, 3)})
	if !drain() {
		t.Fatal("a new episode of a followed show did not wake the shelf")
	}
	// A running fill is left alone: the wake waits for the next pass.
	cancelled := false
	m.mu.Lock()
	m.cancel = func() { cancelled = true }
	m.mu.Unlock()
	m.WakeForEpisodes(context.Background(), []core.RatingKey{core.EpisodeKey(10, 2, 1)})
	m.mu.Lock()
	m.cancel = nil
	m.mu.Unlock()
	if cancelled || !drain() {
		t.Fatalf("wake cancelled the running fill (%v) or was lost", cancelled)
	}
	// The followed shows survive a restart, when no household pass has run.
	restarted, err := New(filepath.Dir(m.path), m.deps)
	if err != nil {
		t.Fatal(err)
	}
	restarted.WakeForEpisodes(context.Background(), []core.RatingKey{core.EpisodeKey(10, 1, 4)})
	select {
	case <-restarted.wake:
	default:
		t.Fatal("followed shows were not restored from the manifest")
	}
	c.PreloadEnabled = false
	m.WakeForEpisodes(context.Background(), []core.RatingKey{core.EpisodeKey(10, 1, 3)})
	if drain() {
		t.Fatal("disabled preload was woken")
	}
}
