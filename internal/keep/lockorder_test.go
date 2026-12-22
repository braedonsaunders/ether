package keep

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// parkFixture is four kept episodes, all bound to one provisional Usenet
// hold and parked permanently. The jobs' IDs run against both the index
// order (keep, title) and the heap order: the lowest ID is of the last keep
// and its row was rewritten last.
type parkFixture struct {
	hold Hold
	jobs []Job // ascending ID
}

func newParkFixture(t *testing.T, s *Store, db *sql.DB) parkFixture {
	t.Helper()
	ctx := t.Context()
	f := parkFixture{hold: must(s.PutHold(ctx, Hold{Protocol: "usenet", ContentKey: "pre:pack"}))}
	for e := 1; e <= 4; e++ {
		k := keptEpisode(t, s, 1, e)
		check(t, s.Bind(ctx, Binding{KeepID: k.ID, KeepRevision: k.Revision, TitleKey: k.TitleKey, Revision: 1, HoldID: f.hold.ID, BoundBy: BoundByMatch}))
	}
	for e := 4; e > 0; e-- {
		f.jobs = append(f.jobs, episodeJob(t, s, 1, e, Job{Status: JobParked, WaitUntil: Passive, Park: ParkPermanent}))
	}
	must(db.ExecContext(ctx, `UPDATE keep_jobs SET updated_at=updated_at+1 WHERE id=?`, f.jobs[0].ID))
	return f
}

// Every writer that locks several jobs takes them in ascending ID order
// (lockIDs, the order in locks.go): stopped at the lowest job it needs, it
// holds none of the others yet. Each writer's outcome is the same on SQLite,
// where writers serialize at BEGIN and the probe does not apply.
func TestJobLocksAscend(t *testing.T) {
	for _, tc := range []struct {
		name string
		jobs func(parkFixture) []Job // the jobs the writer locks
		run  func(context.Context, *Store, parkFixture) (int, error)
		want func(parkFixture) map[int64]string // each job's park after it
	}{
		{"leadership start", func(f parkFixture) []Job { return f.jobs }, func(ctx context.Context, s *Store, _ parkFixture) (int, error) {
			return s.RequeueParked(ctx)
		}, nil},
		{"settings", func(f parkFixture) []Job { return f.jobs[2:3] }, func(ctx context.Context, s *Store, f parkFixture) (int, error) {
			_, err := s.Update(ctx, must(s.Get(ctx, f.jobs[2].KeepID)))
			return 1, err
		}, nil},
		{"rekey", func(f parkFixture) []Job { return f.jobs }, func(ctx context.Context, s *Store, f parkFixture) (int, error) {
			_, err := s.RekeyUsenet(ctx, f.hold.ID, "nzb:pack")
			return 4, err
		}, nil},
		{"unkeep", func(f parkFixture) []Job { return f.jobs[2:3] }, func(ctx context.Context, s *Store, f parkFixture) (int, error) {
			_, err := s.RemoveReason(ctx, f.jobs[2].KeepID, owner)
			return 0, err
		}, func(f parkFixture) map[int64]string {
			return map[int64]string{f.jobs[0].ID: ParkPermanent, f.jobs[1].ID: ParkPermanent, f.jobs[3].ID: ParkPermanent}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, db, _ := newTestStore(t)
			ctx := t.Context()
			f := newParkFixture(t, s, db)
			locked := tc.jobs(f)
			want := map[int64]string{}
			for _, j := range f.jobs {
				want[j.ID] = ParkPermanent
			}
			for _, j := range locked {
				want[j.ID] = ""
			}
			if tc.want != nil {
				want = tc.want(f)
			}
			var n int
			run := func(ctx context.Context, tx *sql.Tx) (err error) {
				n, err = tc.run(ctx, s.WithTx(tx), f)
				return err
			}
			if store.DialectOf(db) == store.Postgres {
				blocker, done := blockedWriter(t, db, `SELECT id FROM keep_jobs WHERE id=? FOR UPDATE`, locked[0].ID, run)
				for _, j := range locked[1:] {
					if !free(t, blocker, j.ID) {
						t.Errorf("job %d was locked before job %d", j.ID, locked[0].ID)
					}
				}
				check(t, blocker.Rollback())
				check(t, <-done)
			} else {
				tx := must(db.BeginTx(ctx, nil))
				check(t, run(ctx, tx))
				check(t, tx.Commit())
			}
			if tc.want == nil && n != len(locked) {
				t.Errorf("changed %d jobs, want %d", n, len(locked))
			}
			got := map[int64]string{}
			rows := must(db.QueryContext(ctx, `SELECT id,park FROM keep_jobs`))
			defer rows.Close()
			for rows.Next() {
				var id int64
				var park string
				check(t, rows.Scan(&id, &park))
				got[id] = park
			}
			check(t, rows.Err())
			if !maps.Equal(got, want) {
				t.Errorf("jobs after: %v, want %v", got, want)
			}
		})
	}
}

// free locks job id in tx unless another transaction holds it.
func free(t *testing.T, tx *sql.Tx, id int64) bool {
	t.Helper()
	var got int64
	err := tx.QueryRowContext(t.Context(), `SELECT id FROM keep_jobs WHERE id=? FOR UPDATE SKIP LOCKED`, id).Scan(&got)
	if errors.Is(err, sql.ErrNoRows) {
		return false
	}
	check(t, err)
	return true
}

// A page of keeps that end waits for a job of its last one before it holds
// anything of the first: a hold, or a binding.
func TestEndKeepsLocksByTable(t *testing.T) {
	s, db, _ := newTestStore(t)
	if store.DialectOf(db) != store.Postgres {
		t.Skip("row lock probe")
	}
	ctx := t.Context()
	var ids []int64
	var last Job
	for n := 1; n <= 2; n++ {
		k := keptEpisode(t, s, 1, n)
		h := must(s.PutHold(ctx, Hold{Protocol: "torrent", ContentKey: hashOf(n)}))
		check(t, s.Bind(ctx, Binding{KeepID: k.ID, KeepRevision: k.Revision, TitleKey: k.TitleKey, Revision: 1, HoldID: h.ID, BoundBy: BoundByMatch}))
		last = episodeJob(t, s, 1, n, Job{})
		ids = append(ids, k.ID)
	}
	blocker, done := blockedWriter(t, db, `SELECT id FROM keep_jobs WHERE id=? FOR UPDATE`, last.ID, func(ctx context.Context, tx *sql.Tx) error {
		return s.WithTx(tx).endKeeps(ctx, ids, owner)
	})
	for table, want := range map[string]int{"keep_holds": 2, "keep_bindings": 2} {
		rows := 0
		check(t, s.WithTx(blocker).each(ctx, `SELECT 1 FROM `+table+` FOR UPDATE SKIP LOCKED`, func(*sql.Rows) error { rows++; return nil }))
		if rows != want {
			t.Errorf("%d rows of %s are free, want %d", rows, table, want)
		}
	}
	check(t, blocker.Rollback())
	check(t, <-done)
	if left := must(s.List(ctx)); len(left) != 0 {
		t.Fatalf("%d keeps left", len(left))
	}
}

// The maintainer's case: a rekey of a hold several keeps bind races the
// leadership start's release of every permanent park. Both queue at the
// lowest job holding no other, and both finish once it is free.
func TestRekeyRacesStartupRelease(t *testing.T) {
	s, db, _ := newTestStore(t)
	if store.DialectOf(db) != store.Postgres {
		t.Skip("row lock probe")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	f := newParkFixture(t, s, db)
	blocker, start := blockedWriter(t, db, `SELECT id FROM keep_jobs WHERE id=? FOR UPDATE`, f.jobs[0].ID, func(ctx context.Context, tx *sql.Tx) error {
		_, err := s.WithTx(tx).RequeueParked(ctx)
		return err
	})
	tx := must(db.BeginTx(ctx, nil))
	defer tx.Rollback()
	var pid int
	check(t, tx.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&pid))
	rekey := make(chan error, 1)
	go func() {
		_, err := s.WithTx(tx).RekeyUsenet(ctx, f.hold.ID, "nzb:pack")
		if err == nil {
			err = tx.Commit()
		}
		rekey <- err
	}()
	for {
		var waiting bool
		check(t, blocker.QueryRowContext(ctx, "SELECT cardinality(pg_blocking_pids(CAST(? AS INTEGER)))>0", pid).Scan(&waiting))
		if waiting {
			break
		}
	}
	for _, j := range f.jobs[1:] {
		if !free(t, blocker, j.ID) {
			t.Errorf("job %d held while both wait", j.ID)
		}
	}
	check(t, blocker.Rollback())
	check(t, <-start)
	check(t, <-rekey)
	for _, j := range f.jobs {
		if got := must(s.Job(ctx, j.ID)); got.Park != "" || !got.WaitUntil.IsZero() {
			t.Errorf("job %d still parked: %+v", j.ID, got)
		}
	}
}
