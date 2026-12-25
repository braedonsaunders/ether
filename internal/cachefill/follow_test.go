package cachefill

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/segcache"
	"github.com/braedonsaunders/ether/internal/store"
)

// deckWatch adds the Home Continue Watching sources to watchFake.
type deckWatch struct {
	*watchFake
	anchors map[int64][]core.HistoryEntry
	hidden  map[int64]map[core.RatingKey]bool
}

func (w deckWatch) ContinueEpisodeAnchors(_ context.Context, id int64, _ int) ([]core.HistoryEntry, error) {
	return w.anchors[id], nil
}

func (w deckWatch) ContinueHidden(_ context.Context, id int64, keys []core.RatingKey) (map[core.RatingKey]bool, error) {
	out := map[core.RatingKey]bool{}
	for _, k := range keys {
		if w.hidden[id][k] {
			out[k] = true
		}
	}
	return out, nil
}

// batchCatalog resolves allocated episodes and counts the reads.
type batchCatalog struct {
	*selectionCatalog
	titles      map[core.RatingKey]core.Title
	batchReads  int
	singleReads int
	fail        bool
}

func (c *batchCatalog) CachedTitles(_ context.Context, keys []core.RatingKey) ([]core.Title, error) {
	c.batchReads++
	if c.fail {
		return nil, errors.New("database unavailable")
	}
	var out []core.Title
	for _, k := range keys {
		if t, ok := c.titles[k]; ok {
			out = append(out, t)
		}
	}
	return out, nil
}

func (c *batchCatalog) CachedTitle(ctx context.Context, k core.RatingKey) (*core.Title, error) {
	if t, ok := c.titles[k]; ok {
		c.singleReads++
		return &t, nil
	}
	return c.selectionCatalog.CachedTitle(ctx, k)
}

// A show stays on the shelf while it is on a viewer's Continue Watching,
// however long ago it was watched, and leaves when they remove it there.
func TestContinueWatchingKeepsQuietShowOnShelf(t *testing.T) {
	m, c, cat, w, now := selectionHarness(t)
	series(cat, 10, 0.01, now)
	series(cat, 20, 0.01, now)
	c.SpeculativeWarming = "off"
	c.PreloadEpisodesAhead = 1
	old := now.Add(-20 * 24 * time.Hour)
	// Both shows were last watched 20 days ago; only show 10 is on deck.
	completed(w, 1, core.EpisodeKey(10, 1, 1), old)
	completed(w, 1, core.EpisodeKey(20, 1, 1), old)
	deck := deckWatch{watchFake: w, anchors: map[int64][]core.HistoryEntry{
		2: {{Key: core.EpisodeKey(10, 1, 1), ViewedAt: old, Completed: true}},
	}, hidden: map[int64]map[core.RatingKey]bool{}}
	m.deps.State = deck
	plan, err := m.selectCandidates(context.Background(), *c, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Candidates) != 1 || plan.Candidates[0].Key != core.EpisodeKey(10, 1, 2) {
		t.Fatalf("want only the on-deck show's next episode, got %+v", plan.Candidates)
	}
	if !plan.Shows[core.ShowKey(10)] || plan.Shows[core.ShowKey(20)] {
		t.Fatalf("followed shows %v, want only show 10", plan.Shows)
	}
	deck.hidden[2] = map[core.RatingKey]bool{core.ShowKey(10): true}
	plan, err = m.selectCandidates(context.Background(), *c, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Candidates) != 0 || plan.Shows[core.ShowKey(10)] {
		t.Fatalf("a show removed from Continue Watching stayed on the shelf: %+v", plan.Candidates)
	}
}

// followHarness is a filled shelf that follows show 10 but not show 20.
func followHarness(t *testing.T) (*Manager, *config.Cache, *batchCatalog, *resolverFake) {
	t.Helper()
	m, c, cat, w, now := selectionHarness(t)
	series(cat, 10, 0.01, now)
	series(cat, 20, 0.01, now)
	c.SpeculativeWarming = "off"
	c.PreloadEpisodesAhead = 1
	c.PreloadMaxTitles = 10
	completed(w, 1, core.EpisodeKey(10, 1, 1), now.Add(-time.Hour))
	b := &batchCatalog{selectionCatalog: cat, titles: map[core.RatingKey]core.Title{}}
	m.deps.Catalog = b
	if err := m.pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	return m, c, b, m.deps.Resolver.(*resolverFake)
}

func allocatedEpisode(b *batchCatalog, seq, show int64) core.RatingKey {
	k, _ := core.AllocatedKey(core.KindEpisode, seq)
	b.titles[k] = core.Title{Key: k, Type: core.TypeEpisode, ShowKey: core.ShowKey(show)}
	return k
}

func TestPlayableEpisodesWakeOnlyForFollowedShows(t *testing.T) {
	m, c, b, _ := followHarness(t)
	ctx := t.Context()
	m.NotePlayable([]core.RatingKey{core.EpisodeKey(20, 1, 3), core.ShowKey(10), core.MovieKey(5)})
	if m.startOwedPass(ctx) {
		t.Fatal("an episode of an unfollowed show woke the shelf")
	}
	// Allocated episodes carry no show: one batch read resolves them all.
	var keys []core.RatingKey
	for i := int64(1); i <= 50; i++ {
		keys = append(keys, allocatedEpisode(b, i, 20))
	}
	m.NotePlayable(keys)
	if m.startOwedPass(ctx) {
		t.Fatal("allocated episodes of an unfollowed show woke the shelf")
	}
	if b.batchReads != 1 || b.singleReads != 0 {
		t.Fatalf("resolved %d episodes with %d batch and %d single reads", len(keys), b.batchReads, b.singleReads)
	}
	for _, wake := range [][]core.RatingKey{{core.EpisodeKey(10, 1, 3)}, append(keys, allocatedEpisode(b, 99, 10))} {
		m.NotePlayable(wake)
		scheduled := true
		if !m.waitForPass(ctx, nil, &scheduled) || scheduled {
			t.Fatal("a new episode of a followed show did not start a household pass")
		}
		if err := m.pass(ctx); err != nil {
			t.Fatal(err)
		}
		if m.startOwedPass(ctx) {
			t.Fatal("a finished pass left the wake behind")
		}
	}
	// A burst beyond the queue bound is treated as a plain wake.
	m.NotePlayable([]core.RatingKey{core.EpisodeKey(20, 1, 3)})
	m.playableOverflow = true
	if !m.startOwedPass(ctx) {
		t.Fatal("an overflowing queue did not wake the shelf")
	}
	// The followed shows survive a restart, when no household pass has run.
	restarted, err := New(filepath.Dir(m.path), m.deps)
	if err != nil {
		t.Fatal(err)
	}
	restarted.NotePlayable([]core.RatingKey{core.EpisodeKey(10, 1, 4)})
	if !restarted.startOwedPass(ctx) {
		t.Fatal("followed shows were not restored from the manifest")
	}
	c.PreloadEnabled = false
	m.NotePlayable([]core.RatingKey{core.EpisodeKey(10, 1, 3)})
	if m.startOwedPass(ctx) {
		t.Fatal("disabled preload was woken")
	}
}

// A failed catalogue read keeps the wake for the next timer tick.
func TestPlayableWakeSurvivesFailedRead(t *testing.T) {
	m, _, b, _ := followHarness(t)
	ctx := t.Context()
	tick := make(chan time.Time, 1)
	m.NotePlayable([]core.RatingKey{allocatedEpisode(b, 1, 10)})
	b.fail = true
	if m.startOwedPass(ctx) {
		t.Fatal("an unresolved episode started a pass")
	}
	<-m.playableWake // the signal is spent; only the timer is left
	b.fail = false
	tick <- time.Time{}
	scheduled := true
	if !m.waitForPass(ctx, tick, &scheduled) || scheduled {
		t.Fatal("the wake was lost with the failed read")
	}
}

// Playback defers the fill, not the wake: it stays owed whether playback was
// already running or stops the fill midway, until a household pass finishes.
func TestPlayableWakeSurvivesDeferredFill(t *testing.T) {
	m, _, b, _ := followHarness(t)
	ctx := t.Context()
	next := core.EpisodeKey(10, 1, 2)
	if err := m.forget(next); err != nil {
		t.Fatal(err)
	}
	playing := true
	m.deps.Active = func() bool { return playing }
	tick := make(chan time.Time, 1)
	wait := func() (household bool) {
		t.Helper()
		tick <- time.Time{}
		scheduled := false
		if !m.waitForPass(ctx, tick, &scheduled) {
			t.Fatal("manager stopped")
		}
		return !scheduled
	}
	m.NotePlayable([]core.RatingKey{allocatedEpisode(b, 1, 10)})
	if m.startOwedPass(ctx) {
		t.Fatal("a pass started during playback")
	}
	<-m.playableWake
	if wait() {
		t.Fatal("a household pass started during playback")
	}
	playing = false
	if !wait() {
		t.Fatal("the wake was lost while playback ran")
	}
	eng := m.deps.Engine.(*engineFake)
	eng.opened = func(context.Context) { playing = true }
	if err := m.pass(ctx); !errors.Is(err, errPlaybackActive) {
		t.Fatalf("fill was not deferred: %v", err)
	}
	playing, eng.opened = false, nil
	if !wait() {
		t.Fatal("the wake was lost with the deferred fill")
	}
	if err := m.pass(ctx); err != nil {
		t.Fatal(err)
	}
	if !m.items[next].Complete {
		t.Fatal("the deferred episode was not filled")
	}
	if wait() {
		t.Fatal("a finished pass left the wake behind")
	}
}

// An episode that had no source before it became playable is tried at once;
// one that failed for another reason, or since, keeps its backoff.
func TestPlayableEpisodeIgnoresOlderUnavailableResult(t *testing.T) {
	m, _, _, res := followHarness(t)
	ctx := t.Context()
	next, other := core.EpisodeKey(10, 1, 2), core.EpisodeKey(20, 1, 2)
	if err := m.forget(next); err != nil {
		t.Fatal(err)
	}
	now := m.deps.Now()
	old := failure{count: 1, at: now.Add(-time.Hour), reason: "unavailable"}
	m.failed = map[core.RatingKey]failure{next: old, other: old}
	calls := res.calls.Load()
	if err := m.pass(ctx); err != nil {
		t.Fatal(err)
	}
	if res.calls.Load() != calls {
		t.Fatal("the fixture's failure did not hold the episode back")
	}
	m.NotePlayable([]core.RatingKey{next})
	if !m.startOwedPass(ctx) {
		t.Fatal("no pass")
	}
	if err := m.pass(ctx); err != nil {
		t.Fatal(err)
	}
	if !m.items[next].Complete {
		t.Fatal("an old unavailable result suppressed a playable episode")
	}
	if _, kept := m.failed[other]; !kept {
		t.Fatal("another episode's backoff was dropped")
	}
	m.failed = map[core.RatingKey]failure{next: {count: 1, at: now.Add(time.Second), reason: "unavailable"}}
	m.owed = map[core.RatingKey]time.Time{next: now}
	if m.retryOwed() {
		t.Fatal("a failure since the episode became playable was dropped")
	}
}

// On a shared shelf the last household pass may have run on another node.
func TestSharedShelfWakesForShowsAnotherNodeFollows(t *testing.T) {
	m, _, _, _ := followHarness(t)
	ctx := t.Context()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cache, err := segcache.OpenShared(t.TempDir(), 1<<30, db, "b", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()
	other := NewSharedStore(db, "a")
	if err := other.acquire(ctx); err != nil {
		t.Fatal(err)
	}
	if err := other.save(ctx, []byte(`{"items":[],"following":[`+strconv.FormatInt(int64(core.ShowKey(20)), 10)+`]}`), Status{}); err != nil {
		t.Fatal(err)
	}
	other.release()
	m.deps.Shared, m.deps.Cache = NewSharedStore(db, "b"), cache
	m.NotePlayable([]core.RatingKey{core.EpisodeKey(20, 1, 3)})
	if !m.startOwedPass(ctx) {
		t.Fatal("a show followed by another node's pass did not wake the shelf")
	}
	if err := m.deps.Shared.acquire(ctx); err != nil || !m.deps.Shared.explicitWake.Load() {
		t.Fatalf("the shared shelf was not asked for a household pass: %v", err)
	}
}
