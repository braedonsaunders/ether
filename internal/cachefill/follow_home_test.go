package cachefill

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
)

// homeFixture runs the shelf on a real State and catalogue, so its choice can
// be compared with the episode Home offers.
type homeFixture struct {
	t     *testing.T
	m     *Manager
	c     *config.Cache
	state *state.State
	cat   *catalog.Catalog
	now   time.Time
	// keys maps show 10's S1-S2 E1-E8 to their rating keys.
	keys map[[2]int]core.RatingKey
}

func newHomeFixture(t *testing.T, allocated bool) *homeFixture {
	t.Helper()
	m, c, fake, _, now := selectionHarness(t)
	db := store.OpenTest(t)
	cat, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	cat.SetNow(func() time.Time { return now })
	x := &homeFixture{t: t, m: m, c: c, cat: cat, now: now, keys: map[[2]int]core.RatingKey{}}
	show := core.ShowKey(10)
	add := func(title core.Title) {
		t.Helper()
		title.Released = now.AddDate(-1, 0, 0)
		if err := cat.UpsertTitle(t.Context(), title, title.Type == core.TypeShow); err != nil {
			t.Fatal(err)
		}
	}
	add(core.Title{Key: show, Type: core.TypeShow, Title: "Show"})
	parents := map[core.RatingKey]state.Ancestry{}
	var seq int64
	fake.items = []core.Title{{Key: show, Type: core.TypeShow, Title: "Show", Released: now.AddDate(-1, 0, 0)}}
	for s := 1; s <= 2; s++ {
		season := core.Title{Key: core.SeasonKey(10, s), Type: core.TypeSeason, ShowKey: show, Season: s, Title: "Season", Released: now.AddDate(-1, 0, 0)}
		add(season)
		fake.children[show] = append(fake.children[show], season)
		for e := 1; e <= 8; e++ {
			key := core.EpisodeKey(10, s, e)
			if allocated {
				seq++
				key, _ = core.AllocatedKey(core.KindEpisode, seq)
				parents[key] = state.Ancestry{ShowKey: show}
			}
			x.keys[[2]int{s, e}] = key
			ep := core.Title{Key: key, Type: core.TypeEpisode, ShowKey: show, Season: s, Episode: e, Title: "Episode", Released: now.AddDate(-1, 0, 0)}
			add(ep)
			fake.children[season.Key] = append(fake.children[season.Key], ep)
		}
	}
	x.state = state.New(db, state.Options{Now: func() time.Time { return x.now }, Ancestry: func(_ context.Context, keys []core.RatingKey) (map[core.RatingKey]state.Ancestry, error) {
		out := map[core.RatingKey]state.Ancestry{}
		for _, k := range keys {
			if p, ok := parents[k]; ok {
				out[k] = p
			}
		}
		return out, nil
	}})
	m.deps.Now = func() time.Time { return now }
	m.deps.State = x.state
	m.deps.Catalog = realTitles{fake, cat}
	c.SpeculativeWarming = "off"
	c.PreloadEpisodesAhead = 1
	return x
}

// realTitles reads titles from the real catalogue; only the season listing,
// which refreshes from the metadata provider, is fixed.
type realTitles struct {
	*selectionCatalog
	real *catalog.Catalog
}

func (r realTitles) CachedTitle(ctx context.Context, k core.RatingKey) (*core.Title, error) {
	return r.real.CachedTitle(ctx, k)
}

func (r realTitles) CachedTitles(ctx context.Context, keys []core.RatingKey) ([]core.Title, error) {
	return r.real.CachedTitles(ctx, keys)
}

func (x *homeFixture) watched(viewer int64, season, episode int, ago time.Duration) {
	x.t.Helper()
	err := x.state.ImportTransaction(x.t.Context(), func(*sql.Tx) (state.ImportBatch, error) {
		return state.ImportBatch{Records: []state.ImportRecord{{Views: 1, UserID: viewer, Key: x.keys[[2]int{season, episode}], ViewedAt: x.now.Add(-ago)}}}, nil
	})
	if err != nil {
		x.t.Fatal(err)
	}
}

// paused saves a resume point halfway through an episode.
func (x *homeFixture) paused(viewer int64, season, episode int, ago time.Duration) {
	x.t.Helper()
	now := x.now
	x.now = now.Add(-ago)
	defer func() { x.now = now }()
	if err := x.state.Progress(x.t.Context(), viewer, x.keys[[2]int{season, episode}], 20*time.Minute, 40*time.Minute, "stopped"); err != nil {
		x.t.Fatal(err)
	}
}

func (x *homeFixture) remove(viewer int64) {
	x.t.Helper()
	if err := x.state.HideContinue(x.t.Context(), viewer, core.ShowKey(10)); err != nil {
		x.t.Fatal(err)
	}
}

// homeNext is the episode Home offers after a viewer's last finished one.
func (x *homeFixture) homeNext(viewer int64) core.RatingKey {
	x.t.Helper()
	anchors, err := x.state.ContinueEpisodeAnchors(x.t.Context(), viewer, 200)
	if err != nil || len(anchors) == 0 {
		x.t.Fatalf("anchors %+v %v", anchors, err)
	}
	next, err := x.cat.HomeNextEpisodes(x.t.Context(), viewer, []core.RatingKey{anchors[0].Key})
	if err != nil || next[anchors[0].Key] == nil {
		x.t.Fatalf("Home has no next episode: %+v %v", next, err)
	}
	return next[anchors[0].Key].Key
}

func (x *homeFixture) shelf(want ...core.RatingKey) {
	x.t.Helper()
	plan, err := x.m.selectCandidates(x.t.Context(), *x.c, 10)
	if err != nil {
		x.t.Fatal(err)
	}
	var got []core.RatingKey
	for _, c := range plan.Candidates {
		got = append(got, c.Key)
	}
	if len(got) != len(want) {
		x.t.Fatalf("shelf %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			x.t.Fatalf("shelf %v, want %v", got, want)
		}
	}
	if plan.Shows[core.ShowKey(10)] != (len(want) > 0) {
		x.t.Fatalf("followed shows %v with shelf %v", plan.Shows, got)
	}
}

const day = 24 * time.Hour

func TestShelfMatchesHomeForReturningViewer(t *testing.T) {
	for name, allocated := range map[string]bool{"packed keys": false, "allocated keys": true} {
		t.Run(name, func(t *testing.T) {
			x := newHomeFixture(t, allocated)
			// The viewer's only viewing is older than the learning window.
			x.watched(2, 2, 4, 120*day)
			if next := x.homeNext(2); next != x.keys[[2]int{2, 5}] {
				t.Fatalf("Home offers %v", next)
			}
			x.shelf(x.homeNext(2))
			// Home skips episodes already seen out of order; so does the shelf.
			x.watched(2, 2, 5, 130*day)
			if next := x.homeNext(2); next != x.keys[[2]int{2, 6}] {
				t.Fatalf("Home offers %v", next)
			}
			x.shelf(x.homeNext(2))
		})
	}
}

func TestShelfKeepsOldResume(t *testing.T) {
	x := newHomeFixture(t, false)
	x.watched(1, 1, 3, 121*day)
	x.paused(1, 1, 4, 120*day)
	x.shelf(x.keys[[2]int{1, 4}])
}

// Removing a show leaves its history and resume point in place. Neither may
// return it to the shelf, and another viewer's place in it is unaffected.
func TestShelfDropsShowRemovedMidway(t *testing.T) {
	for name, allocated := range map[string]bool{"packed keys": false, "allocated keys": true} {
		t.Run(name, func(t *testing.T) {
			x := newHomeFixture(t, allocated)
			x.watched(1, 1, 3, 2*day)
			x.paused(1, 1, 4, day)
			x.shelf(x.keys[[2]int{1, 4}])
			x.remove(1)
			x.shelf()
			x.c.SpeculativeWarming = ""
			x.shelf()
			x.watched(2, 2, 1, 3*day)
			x.shelf(x.homeNext(2))
			x.remove(2)
			x.shelf()
		})
	}
}

// Stopping a first episode midway puts its show on Continue Watching, so the
// shelf takes it up with the next pass.
func TestShelfTakesUpShowStartedMidway(t *testing.T) {
	x := newHomeFixture(t, true)
	x.c.PreloadEpisodesAhead = 2
	x.paused(1, 1, 1, time.Minute)
	x.m.NoteWatched(1, x.keys[[2]int{1, 1}])
	if !x.m.checkNoted(t.Context()) {
		t.Fatal("a started show was ignored")
	}
	mustTurn(t, x.m)
	onShelf(t, x.m, x.keys[[2]int{1, 1}], x.keys[[2]int{1, 2}])
	// Removed again, it is no longer followed.
	x.remove(1)
	x.m.NotePlayable([]core.RatingKey{x.keys[[2]int{1, 3}]})
	x.m.checkNoted(t.Context())
	mustTurn(t, x.m)
	if x.m.follows(core.ShowKey(10)) {
		t.Fatal("a removed show is still followed")
	}
}
