package cachefill

import (
	"context"
	"errors"
	"path/filepath"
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

// allocatedEpisode replaces an episode's packed key with an allocated one.
func allocatedEpisode(t *testing.T, b *batchCatalog, seq, show int64, season, episode int) core.RatingKey {
	t.Helper()
	k, _ := core.AllocatedKey(core.KindEpisode, seq)
	eps := b.children[core.SeasonKey(show, season)]
	for i := range eps {
		if eps[i].Episode == episode {
			eps[i].Key = k
			b.titles[k] = eps[i]
			return k
		}
	}
	t.Fatal("no such episode")
	return 0
}

// opened lists the episodes on the shelf.
func opened(m *Manager) map[core.RatingKey]bool {
	out := map[core.RatingKey]bool{}
	for k, it := range m.items {
		if it.Complete {
			out[k] = true
		}
	}
	return out
}

func onShelf(t *testing.T, m *Manager, want ...core.RatingKey) {
	t.Helper()
	got := opened(m)
	if len(got) != len(want) {
		t.Fatalf("shelf %v, want %v", got, want)
	}
	for _, k := range want {
		if !got[k] {
			t.Fatalf("shelf %v, want %v", got, want)
		}
	}
}

// turn runs one timer or feed pass, as the manager's loop does.
func turn(t *testing.T, m *Manager) error {
	t.Helper()
	return m.runPass(context.WithValue(t.Context(), scheduledPassKey{}, true))
}

func mustTurn(t *testing.T, m *Manager) {
	t.Helper()
	if err := turn(t, m); err != nil {
		t.Fatal(err)
	}
}

// With preloading off and a title kept, the shelf counts what was watched in
// the last week and nothing older, and new episodes and plays don't touch it.
func TestKeptTitleAloneFollowsNobody(t *testing.T) {
	m, c, cat, w, now := selectionHarness(t)
	for _, show := range []int64{10, 20, 30} {
		series(cat, show, 0.01, now)
	}
	c.PreloadEnabled = false
	c.KeepWarmTitles = []core.RatingKey{core.ShowKey(30)}
	c.PreloadEpisodesAhead = 1
	old, recent := now.Add(-20*24*time.Hour), now.Add(-2*24*time.Hour)
	completed(w, 1, core.EpisodeKey(10, 1, 1), old)
	completed(w, 1, core.EpisodeKey(20, 1, 1), recent)
	m.deps.State = deckWatch{watchFake: w, anchors: map[int64][]core.HistoryEntry{1: {
		{Key: core.EpisodeKey(20, 1, 1), ViewedAt: recent, Completed: true},
		{Key: core.EpisodeKey(10, 1, 1), ViewedAt: old, Completed: true},
	}}}
	plan, err := m.selectCandidates(t.Context(), *c, 10)
	if err != nil {
		t.Fatal(err)
	}
	if !plan.Shows[core.ShowKey(20)] || !plan.Shows[core.ShowKey(30)] || plan.Shows[core.ShowKey(10)] {
		t.Fatalf("planned %v, want this week's show and the kept one", plan.Shows)
	}
	if err := m.pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.NotePlayable([]core.RatingKey{core.EpisodeKey(20, 1, 3), core.EpisodeKey(30, 1, 3)})
	m.NoteWatched(1, core.EpisodeKey(10, 1, 1))
	if m.checkNoted(t.Context()) || len(m.playable)+len(m.watched)+len(m.owed) != 0 {
		t.Fatal("an event reached a shelf that only keeps pinned titles")
	}
	// Something owed from before preloading was turned off is dropped.
	m.owed = map[core.RatingKey]time.Time{core.EpisodeKey(20, 1, 2): now}
	mustTurn(t, m)
	if len(m.owed) != 0 {
		t.Fatal("an owed episode outlived preloading")
	}
	// Turned on, the older show counts too.
	c.PreloadEnabled = true
	if plan, err = m.selectCandidates(t.Context(), *c, 10); err != nil || !plan.Shows[core.ShowKey(10)] {
		t.Fatalf("planned %v %v, want the older show as well", plan.Shows, err)
	}
}

// One new episode costs one episode: no catalogue page, no other show, and no
// other missing episode of its own show.
func TestNewEpisodeFetchesOnlyThatEpisode(t *testing.T) {
	m, c, b, res := followHarness(t)
	c.SpeculativeWarming = ""
	c.PreloadEpisodesAhead = 3
	m.settings = "" // accept the change above without a full pass
	next, later := core.EpisodeKey(10, 1, 2), core.EpisodeKey(10, 1, 3)
	onShelf(t, m, next)
	counted := &countingCatalog{batchCatalog: b, children: map[core.RatingKey]int{}}
	m.deps.Catalog = counted
	calls := res.calls.Load()
	m.NotePlayable([]core.RatingKey{later})
	if !m.checkNoted(t.Context()) {
		t.Fatal("a new episode of a followed show was ignored")
	}
	mustTurn(t, m)
	onShelf(t, m, next, later)
	if n := res.calls.Load() - calls; n != 1 {
		t.Fatalf("resolved %d titles for one new episode", n)
	}
	if counted.browsed != 0 || len(counted.children) != 2 || counted.children[core.ShowKey(20)] != 0 {
		t.Fatalf("browsed %d pages and listed %v", counted.browsed, counted.children)
	}
	if len(m.owed) != 0 {
		t.Fatal("a fetched episode is still owed")
	}
	// An episode further ahead than any viewer needs costs nothing.
	m.NotePlayable([]core.RatingKey{core.EpisodeKey(10, 2, 4)})
	m.checkNoted(t.Context())
	mustTurn(t, m)
	onShelf(t, m, next, later)
	if len(m.owed) != 0 {
		t.Fatal("an episode nobody needs yet is still owed")
	}
}

type countingCatalog struct {
	*batchCatalog
	browsed  int
	children map[core.RatingKey]int
}

func (c *countingCatalog) Browse(ctx context.Context, q core.BrowseQuery) (core.Page, error) {
	c.browsed++
	return c.batchCatalog.Browse(ctx, q)
}

func (c *countingCatalog) Children(ctx context.Context, k core.RatingKey) ([]core.Title, error) {
	c.children[k]++
	return c.batchCatalog.Children(ctx, k)
}

// The episode one node notices is served by whichever node gets the turn, and
// the first node keeps nothing that would wake it again.
func TestNewEpisodeIsServedOnceAcrossNodes(t *testing.T) {
	first, c, _, res := followHarness(t)
	c.PreloadEpisodesAhead = 2
	ctx := t.Context()
	db := store.OpenTest(t)
	cache, err := segcache.OpenShared(t.TempDir(), 1<<30, db, "a", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()
	first.deps.Cache, first.deps.Shared = cache, NewSharedStore(db, "a")
	first.deps.Engine.(*engineFake).cache = cache
	d := first.deps
	d.Shared = NewSharedStore(db, "b")
	second, err := New(t.TempDir(), d)
	if err != nil {
		t.Fatal(err)
	}
	// The second node ran the last full pass, so only it knows who is followed.
	second.Wake()
	if err := second.runPass(ctx); err != nil {
		t.Fatal(err)
	}
	next, later := core.EpisodeKey(10, 1, 2), core.EpisodeKey(10, 1, 3)
	if err := second.deps.Shared.acquire(ctx); err == nil {
		t.Fatal("the pass left the next one due at once")
	}
	first.following = nil
	calls := res.calls.Load()
	second.mu.Lock()
	delete(second.items, later)
	second.mu.Unlock()
	if _, err := db.ExecContext(ctx, `UPDATE cachefill_shared SET next_run=0`); err != nil {
		t.Fatal(err)
	}
	if err := second.deps.Shared.acquire(ctx); err != nil {
		t.Fatal(err)
	}
	if err := second.save(); err != nil { // the later episode isn't on the shelf yet
		t.Fatal(err)
	}
	second.deps.Shared.delayNext()
	second.deps.Shared.release()

	first.NotePlayable([]core.RatingKey{later})
	if !first.checkNoted(ctx) {
		t.Fatal("a show followed by another node's pass was ignored")
	}
	mustTurn(t, second)
	onShelf(t, second, next, later)
	if n := res.calls.Load() - calls; n != 1 {
		t.Fatalf("resolved %d titles for one new episode", n)
	}
	for range 3 {
		if first.checkNoted(ctx) {
			t.Fatal("the first node still has the episode noted")
		}
		if err := turn(t, first); !errors.Is(err, errLease) {
			t.Fatalf("the first node woke the shelf again: %v", err)
		}
	}
	if owed, err := second.deps.Shared.owed(ctx); err != nil || len(owed) != 0 {
		t.Fatalf("still owed %v %v", owed, err)
	}
}

// While something holds the shelf back, an owed episode waits for the regular
// check instead of a turn at every tick.
func TestDeferredEpisodeWaitsForTheSharedSchedule(t *testing.T) {
	m, _, _, _ := followHarness(t)
	ctx := t.Context()
	db := store.OpenTest(t)
	cache, err := segcache.OpenShared(t.TempDir(), 1<<30, db, "a", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()
	m.deps.Cache, m.deps.Shared = cache, NewSharedStore(db, "a")
	m.deps.Active = func() bool { return true }
	episode := core.EpisodeKey(10, 1, 2)
	if err := m.owe(ctx, map[core.RatingKey]time.Time{episode: m.deps.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := turn(t, m); !errors.Is(err, errPlaybackActive) {
		t.Fatalf("not held back: %v", err)
	}
	if err := turn(t, m); !errors.Is(err, errLease) {
		t.Fatalf("the next tick took another turn: %v", err)
	}
	if owed, err := m.deps.Shared.owed(ctx); err != nil || len(owed) != 1 {
		t.Fatalf("the episode was dropped: %v %v", owed, err)
	}
}

// A show somebody starts after the last full pass is followed from then on.
func TestNewlyStartedShowIsFollowed(t *testing.T) {
	m, c, b, res := followHarness(t)
	ctx := t.Context()
	c.PreloadHouseholdScope, c.PreloadHouseholdViewers = "viewers", []int64{1}
	m.settings = ""
	w := m.deps.State.(*watchFake)
	first, second := core.EpisodeKey(10, 1, 2), core.EpisodeKey(20, 1, 2)
	calls := res.calls.Load()
	// A viewer the shelf doesn't learn from changes nothing.
	m.NoteWatched(2, core.EpisodeKey(20, 1, 1))
	if m.checkNoted(ctx) || len(m.watched) != 0 {
		t.Fatal("a viewer outside the household started a show for the shelf")
	}
	completed(w, 1, core.EpisodeKey(20, 1, 1), m.deps.Now().Add(-time.Minute))
	m.NoteWatched(1, core.EpisodeKey(20, 1, 1))
	if !m.checkNoted(ctx) {
		t.Fatal("a newly started show was ignored")
	}
	mustTurn(t, m)
	onShelf(t, m, first, second)
	if n := res.calls.Load() - calls; n != 1 {
		t.Fatalf("resolved %d titles for one started show", n)
	}
	// Watching on is no news, for either kind of key.
	m.NoteWatched(1, core.EpisodeKey(20, 1, 1))
	m.NoteWatched(1, allocatedEpisode(t, b, 7, 20, 1, 4))
	if m.checkNoted(ctx) {
		t.Fatal("a followed show was planned again")
	}
	// Its new episodes are fetched too, also after a restart.
	restarted, err := New(filepath.Dir(m.path), m.deps)
	if err != nil {
		t.Fatal(err)
	}
	c.PreloadEpisodesAhead = 2
	third := core.EpisodeKey(20, 1, 3)
	restarted.NotePlayable([]core.RatingKey{third})
	if !restarted.checkNoted(ctx) {
		t.Fatal("the started show isn't followed")
	}
	mustTurn(t, restarted)
	onShelf(t, restarted, first, second, third)
}

func TestOnlyFollowedShowsAreOwed(t *testing.T) {
	m, _, b, _ := followHarness(t)
	ctx := t.Context()
	m.NotePlayable([]core.RatingKey{core.EpisodeKey(20, 1, 3), core.ShowKey(10), core.MovieKey(5)})
	if m.checkNoted(ctx) {
		t.Fatal("an episode of an unfollowed show is owed")
	}
	// Allocated episodes carry no show: one batch read resolves them all.
	var keys []core.RatingKey
	for i := int64(1); i <= 50; i++ {
		k, _ := core.AllocatedKey(core.KindEpisode, i)
		b.titles[k] = core.Title{Key: k, Type: core.TypeEpisode, ShowKey: core.ShowKey(20)}
		keys = append(keys, k)
	}
	m.NotePlayable(keys)
	if m.checkNoted(ctx) {
		t.Fatal("allocated episodes of an unfollowed show are owed")
	}
	if b.batchReads != 1 || b.singleReads != 0 {
		t.Fatalf("resolved %d episodes with %d batch and %d single reads", len(keys), b.batchReads, b.singleReads)
	}
	followed := allocatedEpisode(t, b, 99, 10, 1, 3)
	m.NotePlayable(append(keys, followed))
	scheduled := false
	if !m.waitForPass(ctx, nil, &scheduled) || !scheduled || len(m.owed) != 1 || m.owed[followed].IsZero() {
		t.Fatalf("owed %v, want only the followed show's episode", m.owed)
	}
	// Past the queue bound, each followed show is planned instead.
	m.owed = nil
	m.NotePlayable([]core.RatingKey{core.EpisodeKey(20, 1, 3)})
	m.playableOverflow = true
	if !m.checkNoted(ctx) || len(m.owed) != 1 || m.owed[core.ShowKey(10)].IsZero() || m.playableOverflow {
		t.Fatalf("owed %v after a burst, want the followed show", m.owed)
	}
}

// A failed catalogue read keeps the episode for the next timer tick.
func TestPlayableEpisodeSurvivesFailedRead(t *testing.T) {
	m, _, b, _ := followHarness(t)
	ctx := t.Context()
	key := allocatedEpisode(t, b, 1, 10, 1, 3)
	m.NotePlayable([]core.RatingKey{key})
	b.fail = true
	if m.checkNoted(ctx) {
		t.Fatal("an unresolved episode is owed")
	}
	<-m.noted // the signal is spent; only the timer is left
	b.fail = false
	tick := make(chan time.Time, 1)
	tick <- time.Time{}
	scheduled := false
	if !m.waitForPass(ctx, tick, &scheduled) || m.owed[key].IsZero() {
		t.Fatal("the episode was lost with the failed read")
	}
	// So does a show whose seasons can't be listed.
	b.failChildren = true
	mustTurn(t, m)
	if m.owed[key].IsZero() || !m.following[core.ShowKey(10)] {
		t.Fatal("the episode was lost with its show's metadata")
	}
}

// Playback defers the fill, whether it was already running or stops the fill
// midway: the episode stays owed until a pass has served it.
func TestPlayableEpisodeSurvivesDeferredFill(t *testing.T) {
	m, _, _, _ := followHarness(t)
	next := core.EpisodeKey(10, 1, 2)
	if err := m.forget(next); err != nil {
		t.Fatal(err)
	}
	playing := true
	m.deps.Active = func() bool { return playing }
	m.NotePlayable([]core.RatingKey{next})
	m.checkNoted(t.Context())
	if err := turn(t, m); !errors.Is(err, errPlaybackActive) {
		t.Fatalf("filled during playback: %v", err)
	}
	playing = false
	eng := m.deps.Engine.(*engineFake)
	eng.opened = func(context.Context) { playing = true }
	if err := turn(t, m); !errors.Is(err, errPlaybackActive) {
		t.Fatalf("fill was not deferred: %v", err)
	}
	if m.owed[next].IsZero() {
		t.Fatal("the episode was lost with the deferred fill")
	}
	playing, eng.opened = false, nil
	mustTurn(t, m)
	onShelf(t, m, next)
	if len(m.owed) != 0 {
		t.Fatal("a served episode is still owed")
	}
}

// An episode that had no source before it became playable is tried at once;
// one that failed for another reason, or since, keeps its backoff.
func TestPlayableEpisodeIgnoresOlderUnavailableResult(t *testing.T) {
	m, _, _, res := followHarness(t)
	next, other := core.EpisodeKey(10, 1, 2), core.EpisodeKey(20, 1, 2)
	if err := m.forget(next); err != nil {
		t.Fatal(err)
	}
	now := m.deps.Now()
	old := failure{count: 1, at: now.Add(-time.Hour), reason: "unavailable"}
	m.failed = map[core.RatingKey]failure{next: old, other: old}
	calls := res.calls.Load()
	if err := m.pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	if res.calls.Load() != calls {
		t.Fatal("the fixture's failure did not hold the episode back")
	}
	m.NotePlayable([]core.RatingKey{next})
	m.checkNoted(t.Context())
	mustTurn(t, m)
	onShelf(t, m, next)
	if _, kept := m.failed[other]; !kept {
		t.Fatal("another episode's backoff was dropped")
	}
	m.failed = map[core.RatingKey]failure{next: {count: 1, at: now.Add(time.Second), reason: "unavailable"}}
	if m.retryOwed([]candidate{{Selection: Selection{Key: next}}}, map[core.RatingKey]time.Time{next: now}) {
		t.Fatal("a failure since the episode became playable was dropped")
	}
}

// A shelf from before followed shows were recorded learns them once, without
// fetching anything.
func TestOlderShelfLearnsFollowedShows(t *testing.T) {
	m, _, _, res := followHarness(t)
	m.following = nil
	if err := m.save(); err != nil {
		t.Fatal(err)
	}
	upgraded, err := New(filepath.Dir(m.path), m.deps)
	if err != nil {
		t.Fatal(err)
	}
	calls := res.calls.Load()
	mustTurn(t, upgraded)
	if res.calls.Load() != calls {
		t.Fatal("learning the followed shows fetched something")
	}
	if upgraded, err = New(filepath.Dir(m.path), m.deps); err != nil {
		t.Fatal(err)
	}
	if !upgraded.follows(core.ShowKey(10)) || upgraded.follows(core.ShowKey(20)) {
		t.Fatalf("follows %v, want show 10", upgraded.following)
	}
}

// One check serves both the titles kept warm and the episodes owed to followed
// shows, and neither moves the other's shelf.
func TestOneCheckServesKeptAndFollowedShows(t *testing.T) {
	m, c, _, res := followHarness(t)
	w := m.deps.State.(*watchFake)
	c.PreloadEpisodesAhead = 2
	c.KeepWarmTitles = []core.RatingKey{core.ShowKey(20)}
	followed := []core.RatingKey{core.EpisodeKey(10, 1, 2), core.EpisodeKey(10, 1, 3)}
	calls := res.calls.Load()
	m.NotePlayable(followed[1:])
	if !m.checkNoted(t.Context()) {
		t.Fatal("a new episode of a followed show was ignored")
	}
	mustTurn(t, m)
	onShelf(t, m, append(followed, core.EpisodeKey(20, 1, 1), core.EpisodeKey(20, 1, 2))...)
	if n := res.calls.Load() - calls; n != 3 || len(m.owed) != 0 {
		t.Fatalf("resolved %d titles with %v still owed, want 3 and nothing", n, m.owed)
	}
	// The kept series moves on, with something owed to the other show and without.
	completed(w, 1, core.EpisodeKey(20, 1, 1), m.deps.Now())
	m.NotePlayable(followed[1:])
	m.checkNoted(t.Context())
	mustTurn(t, m)
	onShelf(t, m, append(followed, core.EpisodeKey(20, 1, 2), core.EpisodeKey(20, 1, 3))...)
	completed(w, 1, core.EpisodeKey(20, 1, 2), m.deps.Now())
	mustTurn(t, m)
	onShelf(t, m, append(followed, core.EpisodeKey(20, 1, 3), core.EpisodeKey(20, 1, 4))...)
}
