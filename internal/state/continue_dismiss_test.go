package state

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A card drawn on one device must not remove what another device has watched
// since. The other viewer's activity never counts.
func TestDismissContinueKeepsNewerProgress(t *testing.T) {
	const viewer, other = 1, 2
	movie := core.MovieKey(11)
	allocatedShow, _ := core.AllocatedKey(core.KindShow, 1)
	allocated := func(n int64) core.RatingKey { k, _ := core.AllocatedKey(core.KindEpisode, n); return k }
	packed := func(n int64) core.RatingKey { return core.EpisodeKey(9, 1, int(n)) }

	type step func(*testing.T, *State, int64)
	watch := func(key core.RatingKey, minutes int) step {
		return func(t *testing.T, s *State, uid int64) {
			t.Helper()
			state := "paused"
			if minutes == 60 {
				state = "stopped"
			}
			if err := s.Progress(ctx, uid, key, time.Duration(minutes)*time.Minute, time.Hour, state); err != nil {
				t.Fatal(err)
			}
		}
	}
	rate := func(t *testing.T, s *State, uid int64) {
		t.Helper()
		if err := s.Rate(ctx, uid, movie, 8); err != nil {
			t.Fatal(err)
		}
	}
	type scenario struct {
		name    string
		before  []step
		card    core.RatingKey
		resume  bool
		since   []step
		by      int64
		removed bool
	}
	scenarios := []scenario{
		{name: "movie unchanged", before: []step{watch(movie, 10)}, card: movie, resume: true, removed: true},
		{name: "movie only rated elsewhere", before: []step{watch(movie, 10)}, card: movie, resume: true, since: []step{rate}, removed: true},
		{name: "movie advanced elsewhere", before: []step{watch(movie, 10)}, card: movie, resume: true, since: []step{watch(movie, 30)}},
		{name: "movie advanced by another viewer", before: []step{watch(movie, 10)}, card: movie, resume: true, since: []step{watch(movie, 30)}, by: other, removed: true},
	}
	for name, ep := range map[string]func(int64) core.RatingKey{"packed": packed, "allocated": allocated} {
		scenarios = append(scenarios,
			scenario{name: name + " episode unchanged", before: []step{watch(ep(1), 10)}, card: ep(1), resume: true, removed: true},
			scenario{name: name + " episode finished elsewhere", before: []step{watch(ep(1), 10)}, card: ep(1), resume: true, since: []step{watch(ep(1), 60)}},
			scenario{name: name + " later episode started elsewhere", before: []step{watch(ep(1), 10)}, card: ep(1), resume: true, since: []step{watch(ep(2), 10)}},
			scenario{name: name + " next up unchanged", before: []step{watch(ep(1), 60)}, card: ep(2), removed: true},
			scenario{name: name + " next up started elsewhere", before: []step{watch(ep(1), 60)}, card: ep(2), since: []step{watch(ep(2), 10)}},
			scenario{name: name + " next up finished elsewhere", before: []step{watch(ep(1), 60)}, card: ep(2), since: []step{watch(ep(2), 60)}},
			scenario{name: name + " next up skipped elsewhere", before: []step{watch(ep(1), 60)}, card: ep(2), since: []step{watch(ep(3), 60)}},
			scenario{name: name + " next up on a rewatch", before: []step{watch(ep(2), 60), watch(ep(1), 60)}, card: ep(2), removed: true},
		)
	}
	for _, c := range scenarios {
		t.Run(c.name, func(t *testing.T) {
			s, now := newTestState(t)
			for n := int64(1); n <= 3; n++ {
				if _, err := s.db.ExecContext(ctx, `INSERT INTO catalog_allocated_child(key,show_key,parent_key,kind,season,episode) VALUES(?,?,?,4,1,?)`,
					allocated(n), allocatedShow, allocatedShow, n); err != nil {
					t.Fatal(err)
				}
			}
			run := func(uid int64, steps []step) {
				for _, step := range steps {
					*now = now.Add(time.Minute + 1234567*time.Nanosecond)
					step(t, s, uid)
				}
			}
			run(viewer, c.before)
			var card core.ContinueCard
			if c.resume {
				ws, err := s.Get(ctx, viewer, c.card)
				if err != nil {
					t.Fatal(err)
				}
				card.ProgressAt = ws.UpdatedAt.Truncate(time.Millisecond)
			}
			by := c.by
			if by == 0 {
				by = viewer
			}
			run(by, c.since)
			*now = now.Add(time.Minute)
			removed, err := s.DismissContinue(ctx, viewer, c.card, card)
			if err != nil || removed != c.removed {
				t.Fatalf("removed=%v want=%v err=%v", removed, c.removed, err)
			}
			if _, hidden, err := s.ContinueHiddenAt(ctx, viewer, c.card); err != nil || hidden != c.removed {
				t.Fatalf("hidden=%v want=%v err=%v", hidden, c.removed, err)
			}
		})
	}
}

// Progress another device has sent but the server has not written yet counts.
func TestDismissContinueSeesAcceptedProgress(t *testing.T) {
	const viewer = 7
	ctx, s, run := pendingWatchManagementFixture(t)
	if store.DialectOf(s.db) != store.SQLite {
		t.Skip("standalone SQLite pending watch writes")
	}
	key := core.MovieKey(11)
	card := core.ContinueCard{ProgressAt: time.Now().Add(-time.Minute)}
	if err := s.Progress(ctx, viewer, key, 10*time.Minute, time.Hour, "paused"); err != nil {
		t.Fatal(err)
	}
	removed := true
	run(viewer, func() (err error) { removed, err = s.DismissContinue(ctx, viewer, key, card); return err })
	if _, hidden, err := s.ContinueHiddenAt(ctx, viewer, key); err != nil || removed || hidden {
		t.Fatalf("a stale card removed accepted progress: removed=%v hidden=%v err=%v", removed, hidden, err)
	}
}
