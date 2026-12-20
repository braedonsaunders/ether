package cachefill

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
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
}

func (c *batchCatalog) CachedTitles(_ context.Context, keys []core.RatingKey) ([]core.Title, error) {
	c.batchReads++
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

func TestPlayableEpisodesWakeOnlyForFollowedShows(t *testing.T) {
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
	ctx := context.Background()
	m.NotePlayable([]core.RatingKey{core.EpisodeKey(20, 1, 3), core.ShowKey(10), core.MovieKey(5)})
	if m.followedBecamePlayable(ctx) {
		t.Fatal("an episode of an unfollowed show woke the shelf")
	}
	m.NotePlayable([]core.RatingKey{core.EpisodeKey(20, 1, 3)})
	m.NotePlayable([]core.RatingKey{core.EpisodeKey(10, 1, 3)})
	scheduled := true
	// The queued wake is consumed by the loop's wait without blocking.
	if !m.waitForPass(ctx, nil, &scheduled) || scheduled {
		t.Fatal("a new episode of a followed show did not start a household pass")
	}
	if m.followedBecamePlayable(ctx) {
		t.Fatal("the queue was not drained")
	}

	// Allocated episodes carry no show: one batch read resolves them all.
	b := &batchCatalog{selectionCatalog: cat, titles: map[core.RatingKey]core.Title{}}
	var keys []core.RatingKey
	for i := int64(1); i <= 50; i++ {
		k, _ := core.AllocatedKey(core.KindEpisode, i)
		b.titles[k] = core.Title{Key: k, Type: core.TypeEpisode, ShowKey: core.ShowKey(20)}
		keys = append(keys, k)
	}
	m.deps.Catalog = b
	m.NotePlayable(keys)
	if m.followedBecamePlayable(ctx) {
		t.Fatal("allocated episodes of an unfollowed show woke the shelf")
	}
	if b.batchReads != 1 || b.singleReads != 0 {
		t.Fatalf("resolved %d episodes with %d batch and %d single reads", len(keys), b.batchReads, b.singleReads)
	}
	followed, _ := core.AllocatedKey(core.KindEpisode, 99)
	b.titles[followed] = core.Title{Key: followed, Type: core.TypeEpisode, ShowKey: core.ShowKey(10)}
	m.NotePlayable(append(keys, followed))
	if !m.followedBecamePlayable(ctx) {
		t.Fatal("an allocated episode of a followed show did not wake the shelf")
	}
	m.deps.Catalog = cat

	// A burst beyond the queue bound is treated as a plain wake.
	m.mu.Lock()
	m.playableOverflow = true
	m.mu.Unlock()
	if !m.followedBecamePlayable(ctx) {
		t.Fatal("an overflowing queue did not wake the shelf")
	}

	// The followed shows survive a restart, when no household pass has run.
	restarted, err := New(filepath.Dir(m.path), m.deps)
	if err != nil {
		t.Fatal(err)
	}
	restarted.NotePlayable([]core.RatingKey{core.EpisodeKey(10, 1, 4)})
	if !restarted.followedBecamePlayable(ctx) {
		t.Fatal("followed shows were not restored from the manifest")
	}
	c.PreloadEnabled = false
	m.NotePlayable([]core.RatingKey{core.EpisodeKey(10, 1, 3)})
	if m.followedBecamePlayable(ctx) {
		t.Fatal("disabled preload was woken")
	}
}
