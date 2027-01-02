package cachefill

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// timerPass is the check every 15 minutes, as Run starts it.
func timerPass(t *testing.T, m *Manager) {
	t.Helper()
	if err := m.pass(context.WithValue(t.Context(), scheduledPassKey{}, true)); err != nil {
		t.Fatal(err)
	}
}

func shelved(m *Manager) []core.RatingKey {
	var keys []core.RatingKey
	for _, it := range m.Status().Items {
		keys = append(keys, it.Key)
	}
	slices.Sort(keys)
	return keys
}

// A series kept warm moves on as its episodes are watched, at the timer alone.
// Nothing else is loaded there, and nothing that is already there.
func TestAKeptSeriesMovesOnAtTheTimer(t *testing.T) {
	m, c, cat, w, now := selectionHarness(t)
	show := series(cat, 10, 1, now)
	other := series(cat, 11, 100, now)
	cat.items = append(cat.items, movie(12, 100, now))
	c.PreloadSource, c.PreloadMaxTitles, c.PreloadEpisodesAhead = "popular", 10, 2
	c.KeepWarmTitles = []core.RatingKey{show.Key}
	completed(w, 1, core.EpisodeKey(11, 1, 1), now.Add(-1))
	free, frees := m.deps.FreeBytes, 0
	m.deps.FreeBytes = func() (int64, error) { frees++; return free() }
	resolved := func() int64 { return int64(m.deps.Resolver.(*resolverFake).calls.Load()) }
	want := func(step string, calls int64, keys ...core.RatingKey) {
		t.Helper()
		if got := shelved(m); !slices.Equal(got, keys) || resolved() != calls {
			t.Fatalf("%s: shelf %v after %d searches, want %v after %d (not of %v)", step, got, resolved(), keys, calls, other.Key)
		}
	}
	timerPass(t, m)
	want("the first check", 2, core.EpisodeKey(10, 1, 1), core.EpisodeKey(10, 1, 2))
	completed(w, 1, core.EpisodeKey(10, 1, 1), now)
	timerPass(t, m)
	want("one episode later", 3, core.EpisodeKey(10, 1, 2), core.EpisodeKey(10, 1, 3))
	state, checked := m.Status().State, frees
	m.deps.Owner = func(context.Context) (*core.User, error) {
		t.Error("a check with nothing to load began")
		return nil, nil
	}
	timerPass(t, m)
	want("nothing new", 3, core.EpisodeKey(10, 1, 2), core.EpisodeKey(10, 1, 3))
	if frees != checked || m.Status().State != state {
		t.Fatalf("a check with nothing to load asked the disk %d times and left %q", frees-checked, m.Status().State)
	}
}

// A title kept warm while somebody watches is loaded once nobody does.
func TestATitleKeptWhileSomebodyWatchesIsLoadedAfterwards(t *testing.T) {
	m, c, cat, _, now := selectionHarness(t)
	cat.items = append(cat.items, movie(12, 1, now))
	c.PreloadEnabled = false
	c.KeepWarmTitles = []core.RatingKey{core.MovieKey(12)}
	watching := true
	m.deps.Active = func() bool { return watching }
	if err := m.pass(t.Context()); !errors.Is(err, errPlaybackActive) {
		t.Fatalf("the pass beside a viewer: %v", err)
	}
	watching = false
	if m.PlaybackEnded(core.MovieKey(99)); !woken(m) {
		t.Fatal("the end of the play does not take up the title")
	}
	timerPass(t, m)
	if got := shelved(m); !slices.Equal(got, c.KeepWarmTitles) {
		t.Fatalf("shelf %v", got)
	}
	if m.PlaybackEnded(core.MovieKey(99)); woken(m) {
		t.Fatal("a play that has nothing to do with the kept titles wakes the shelf")
	}
}

func TestAnEpisodeOfAKeptSeriesWakesTheShelfWhenItEnds(t *testing.T) {
	m, c, cat, _, now := selectionHarness(t)
	show := series(cat, 10, 1, now)
	if m.PlaybackEnded(core.EpisodeKey(10, 1, 1)); woken(m) {
		t.Fatal("a series that is not kept wakes the shelf")
	}
	c.KeepWarmTitles = []core.RatingKey{show.Key}
	if m.PlaybackEnded(core.EpisodeKey(10, 1, 1)); !woken(m) {
		t.Fatal("the next episode waits for the timer")
	}
	if m.PlaybackEnded(core.EpisodeKey(11, 1, 1)); woken(m) {
		t.Fatal("another series wakes the shelf")
	}
}

func woken(m *Manager) bool {
	select {
	case <-m.intentsWake:
		return true
	default:
		return false
	}
}
