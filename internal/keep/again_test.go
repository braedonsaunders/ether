package keep

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// deadlocks has every transaction of s end once as PostgreSQL ends one that waits for
// another in a circle, at its commit, and says how many ended so. meanwhile is what happens
// before the second attempt.
func deadlocks(s *Store, meanwhile func()) (ended *int) {
	ended = new(int)
	again := false
	s.commit = func(tx *sql.Tx) error {
		if again = !again; again {
			*ended++
			_ = tx.Rollback()
			if meanwhile != nil {
				meanwhile()
			}
			return &pgconn.PgError{Code: "40P01"}
		}
		return tx.Commit()
	}
	return ended
}

// What a person starts says the same whether it ran once or twice: nothing that the first
// attempt collected is in it.
func TestSecondAttemptBeginsAnew(t *testing.T) {
	films := []core.RatingKey{core.MovieKey(1), core.MovieKey(2)}
	for _, tc := range []struct {
		name string
		want string
		do   func(*testing.T) (*Store, func(), func(context.Context) (string, error))
	}{
		{"what left a list is let go of", "2 titles", func(t *testing.T) (*Store, func(), func(context.Context) (string, error)) {
			w := newListsWorld(t, ListChoice{}, films...)
			w.feed()
			for _, key := range films {
				w.hold(key)
			}
			check(t, w.svc.SwitchOffList(t.Context(), keeper, w.list.ID))
			w.feed()
			return w.s, nil, func(ctx context.Context) (string, error) {
				n, err := w.svc.LetGoOfLeft(ctx, keeper, w.list.ID, 2)
				return fmt.Sprint(n, " titles"), err
			}
		}},
		{"a show is pressed", "kept by [1]", func(t *testing.T) (*Store, func(), func(context.Context) (string, error)) {
			w := newShowWorld(t, Policy{Seasons: []int{1}}, 2)
			svc := Service{Store: w.s, Episodes: w.episodes, ProfileFor: func(context.Context, int64, core.RatingKey) (string, error) { return "HD", nil }}
			return w.s, nil, func(ctx context.Context) (string, error) {
				out, err := svc.PressShow(ctx, keeper, w.show.TitleKey, w.now(Policy{All: true}))
				var by []int64
				for _, one := range out.By {
					by = append(by, one.Person)
				}
				return fmt.Sprint("kept by ", by), err
			}
		}},
		{"a season is searched", "2 episodes, true", func(t *testing.T) (*Store, func(), func(context.Context) (string, error)) {
			w := newShowWorld(t, Policy{}, 2)
			for n := 1; n <= 2; n++ {
				must(w.s.Add(t.Context(), Keep{TitleKey: sxe(1, n), Profile: "HD"}, owner))
			}
			return w.s, nil, func(ctx context.Context) (string, error) {
				kept, reserved, err := w.s.startSeason(ctx, seasonKey{w.show.TitleKey, 1}, "search",
					&core.Title{Key: sxe(1, 1), Type: core.TypeEpisode, ShowKey: w.show.TitleKey, Season: 1, Episode: 1}, nil, nil)
				return fmt.Sprintf("%d episodes, %t", len(kept), reserved), err
			}
		}},
		{"a show is kept for what is new", "since 1h0m0s", func(t *testing.T) (*Store, func(), func(context.Context) (string, error)) {
			w := newShowWorld(t, Policy{}, 1)
			from := w.clock.db
			return w.s, func() { w.clock.db = from.Add(time.Hour) }, func(ctx context.Context) (string, error) {
				k, err := w.s.keepShow(ctx, Keep{TitleKey: core.ShowKey(7), Profile: "HD"}, ShowPolicy{Policy: Policy{Future: true}}, owner, nil)
				if err != nil {
					return "", err
				}
				sh, err := w.s.readShow(ctx, k.ID)
				return fmt.Sprint("since ", sh.policy.Since.Sub(from)), err
			}
		}},
		{"what somebody else ended meanwhile", "ended false, deleted false", func(t *testing.T) (*Store, func(), func(context.Context) (string, error)) {
			w := newShowWorld(t, Policy{}, 1)
			k := must(w.s.Add(t.Context(), Keep{TitleKey: films[0], Profile: "HD"}, owner))
			return w.s, func() { w.exec(`DELETE FROM keep_titles WHERE id=?`, k.ID) }, func(ctx context.Context) (string, error) {
				ended, deleted, err := w.s.removeReason(ctx, k.ID, owner)
				return fmt.Sprintf("ended %t, deleted %t", ended, deleted), err
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, meanwhile, do := tc.do(t)
			ended := deadlocks(s, meanwhile)
			got, err := do(t.Context())
			if got != tc.want || err != nil || *ended == 0 {
				t.Errorf("%s, %v, %d ended; want %s", got, err, *ended, tc.want)
			}
		})
	}
}

// In a caller's transaction nothing runs twice: that one is the caller's to run again.
func TestCallersTransactionRunsOnce(t *testing.T) {
	s, db, _ := newTestStore(t)
	tx := must(db.BeginTx(t.Context(), nil))
	defer tx.Rollback()
	n := 0
	err := s.WithTx(tx).personTx(t.Context(), func(*sql.Tx) error { n++; return &pgconn.PgError{Code: "40P01"} })
	if n != 1 || err == nil {
		t.Errorf("%d times, %v", n, err)
	}
}

// A press on an episode in two versions has the season's row before the second version's
// list. Beside a writer that has that list and goes on to the season it gets through, whichever
// of the two PostgreSQL ends, and each version has one search.
func TestPressBesideAnotherWriter(t *testing.T) {
	shows := newShowWorld(t, Policy{All: true}, 1)
	keptIn(t, shows.s, shows.show.TitleKey, []Version{{AutoSlot, "HD"}, {"uhd", "4K"}})
	shows.pass(50)
	w, episode := newRaceWorld(t, shows), sxe(1, 1)
	for _, version := range []string{AutoSlot, "uhd"} {
		k := versionRow(t, w.s, episode, version)
		w.exec(`INSERT INTO keep_season_candidates(keep_id,title_key,show_key,season,keep_revision,binding_revision,profile) VALUES(?,?,?,1,1,1,?)`, k.ID, episode, w.show.TitleKey, k.Profile)
	}
	last := must(w.s.readIDs(w.ctx, `SELECT COALESCE(MAX(id),0) FROM keep_jobs`))[0]
	other := w.begin(func(ctx context.Context, tx *sql.Tx) error {
		return w.s.WithTx(tx).lockSeasonEpisodes(ctx, `keep_id=?`, versionRow(t, w.s, episode, "uhd").ID)
	})
	batch := ""
	pressed := w.start(func(ctx context.Context) (err error) {
		batch, err = Service{Store: w.s}.Act(ctx, keeper, episode, ActionSearch)
		return err
	})
	w.circle(other, func() error { return w.s.WithTx(other).lockSeasons(w.ctx, `show_key=?`, w.show.TitleKey) })
	check(t, <-pressed)
	if got := began(t, w.s, episode, last); got != "auto retry, uhd retry" {
		t.Errorf("began %q", got)
	}
	if j := activeJobs(t, w.s, versionRow(t, w.s, episode, AutoSlot))[0]; j.Batch != batch {
		t.Errorf("the batch %q, and the press said %q", j.Batch, batch)
	}
}

// Titles that get another profile, beside a writer that takes them the other way round:
// whichever of the two PostgreSQL ends, all have it.
func TestMovedProfileRunsAgain(t *testing.T) {
	shows := newShowWorld(t, Policy{}, 1)
	w := newRaceWorld(t, shows)
	films := []core.RatingKey{core.MovieKey(1), core.MovieKey(2)}
	for _, film := range films {
		must(w.s.Add(w.ctx, Keep{TitleKey: film, Profile: "Old"}, owner))
	}
	lock := func(ctx context.Context, tx *sql.Tx, film core.RatingKey) error {
		_, err := tx.ExecContext(ctx, `SELECT 1 FROM keep_titles WHERE title_key=?`+store.ForUpdate(store.Postgres), film)
		return err
	}
	other := w.begin(func(ctx context.Context, tx *sql.Tx) error { return lock(ctx, tx, films[1]) })
	moved := w.start(func(ctx context.Context) error { return w.s.MoveProfiles(ctx, []ProfileMove{{From: "Old", To: "New"}}) })
	w.circle(other, func() error { return lock(w.ctx, other, films[0]) })
	check(t, <-moved)
	var got []string
	for _, film := range films {
		got = append(got, versionRow(t, w.s, film, AutoSlot).Profile)
	}
	if !slices.Equal(got, []string{"New", "New"}) {
		t.Errorf("they have %v", got)
	}
}
