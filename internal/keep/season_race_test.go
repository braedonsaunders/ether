package keep

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// raceWorld is for two writers at one lock, which only PostgreSQL has: on SQLite
// they take turns from their beginning.
type raceWorld struct {
	*showWorld
	ctx context.Context
}

func newRaceWorld(t *testing.T, w *showWorld) raceWorld {
	t.Helper()
	if store.DialectOf(w.db) != store.Postgres {
		t.Skip("on SQLite writers take turns from their beginning")
	}
	ctx, stop := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(stop)
	return raceWorld{w, ctx}
}

// begin is do in a transaction of its own, which ends when the test says so.
func (w raceWorld) begin(do func(ctx context.Context, tx *sql.Tx) error) *sql.Tx {
	w.t.Helper()
	tx := must(w.db.BeginTx(w.ctx, nil))
	w.t.Cleanup(func() { _ = tx.Rollback() })
	check(w.t, do(w.ctx, tx))
	return tx
}

// start runs do on another connection and returns once it waits for a lock.
func (w raceWorld) start(do func(ctx context.Context) error) chan error {
	w.t.Helper()
	done := make(chan error, 1)
	go func() { done <- do(w.ctx) }()
	for waiting := 0; waiting == 0; time.Sleep(time.Millisecond) {
		select {
		case err := <-done:
			w.t.Fatalf("it did not wait: %v", err)
		default:
		}
		check(w.t, w.db.QueryRowContext(w.ctx, `SELECT COUNT(*) FROM pg_stat_activity WHERE datname=current_database() AND cardinality(pg_blocking_pids(pid))>0`).Scan(&waiting))
	}
	return done
}

func (w raceWorld) lead(node string, epoch int64) {
	w.t.Helper()
	w.exec(`INSERT INTO cluster_leader(id,epoch,node_id,acquired_at) VALUES(1,?,?,0) ON CONFLICT(id) DO UPDATE SET epoch=excluded.epoch,node_id=excluded.node_id`, epoch, node)
}

func (w raceWorld) dispatches(keep Keep) []Dispatch {
	w.t.Helper()
	return must(w.s.TitleDispatches(w.ctx, keep.ID, keep.TitleKey))
}

// A page of bindings beside "does nothing by itself": whichever has the show
// first, nothing is bound after the edit was made, and none of the two fails.
func TestSeasonPageBesideAutoOff(t *testing.T) {
	off := false
	setup := func(t *testing.T) (raceWorld, []Fill, func(context.Context) error) {
		w, fills := heldShow(t, 5)
		r := newRaceWorld(t, w)
		revision := w.read().revision
		return r, fills, func(ctx context.Context) error {
			_, err := Service{Store: w.s}.EditShow(ctx, actor(2, "sources.manage"), w.show.ID, revision, ShowEdit{Auto: &off})
			return err
		}
	}
	t.Run("the edit first", func(t *testing.T) {
		w, fills, _ := setup(t)
		revision := w.read().revision
		edit := w.begin(func(ctx context.Context, tx *sql.Tx) error {
			_, err := Service{Store: w.s.WithTx(tx)}.EditShow(ctx, actor(2, "sources.manage"), w.show.ID, revision, ShowEdit{Auto: &off})
			return err
		})
		var bound []int64
		page := w.start(func(ctx context.Context) (err error) {
			bound, err = w.s.BindHeld(ctx, w.show.ID, hashOf(1), fills, fine)
			return err
		})
		check(t, edit.Commit())
		if err := <-page; err != nil || len(bound) != 0 {
			t.Errorf("bound %v after the edit, %v", bound, err)
		}
	})
	t.Run("the page first", func(t *testing.T) {
		w, fills, edit := setup(t)
		// check runs under all locks of the page: the edit starts there and waits.
		var edited chan error
		bound, err := w.s.BindHeld(w.ctx, w.show.ID, hashOf(1), fills, func() error {
			edited = w.start(edit)
			return nil
		})
		if err != nil || len(bound) != len(fills) {
			t.Errorf("bound %v, %v", bound, err)
		}
		if err := <-edited; err != nil || w.read().policy.Auto {
			t.Errorf("the edit: %v", err)
		}
	})
}

// A person's press beside the send of the season's job: the add is made once and
// becomes the person's, or it is not made and the person's search starts.
func TestSeasonTakeOverBesideSend(t *testing.T) {
	setup := func(t *testing.T) (raceWorld, Job, func(context.Context) error) {
		w := newRaceWorld(t, newShowWorld(t, Policy{All: true}, 1))
		w.pass(20)
		j := w.season(Job{Status: JobRunning})
		return w, j, func(ctx context.Context) error {
			_, err := wishes(w.s).Keep(ctx, actor(1, "sources.manage"), j.TitleKey)
			return err
		}
	}
	t.Run("the send first", func(t *testing.T) {
		w, j, press := setup(t)
		var d Dispatch
		send := w.begin(func(ctx context.Context, tx *sql.Tx) (err error) {
			d, err = w.s.WithTx(tx).BeginDispatch(ctx, dispatchFor(j, "acct", hashA))
			return err
		})
		pressed := w.start(press)
		check(t, send.Commit())
		check(t, <-pressed)
		got := must(w.s.Job(w.ctx, j.ID))
		if got.Kind != JobAdd || got.Status != JobParked || got.Outcome != JobDownloading || !got.WaitUntil.Equal(d.ReadAt) || len(w.dispatches(w.find(j.TitleKey))) != 1 {
			t.Fatalf("job %+v", got)
		}
		// The step that sent has lost the job; its answer is for the reading.
		if _, err := w.s.SettleDispatch(w.ctx, inline(j), Settlement{DispatchID: d.ID, Receipt: Receipt{Outcome: ReceiptPending, ItemID: "T1"}}, park); !errors.Is(err, ErrStale) {
			t.Errorf("settled by the step that lost it: %v", err)
		}
	})
	t.Run("the press first", func(t *testing.T) {
		w, j, _ := setup(t)
		press := w.begin(func(ctx context.Context, tx *sql.Tx) error {
			_, err := wishes(w.s.WithTx(tx)).Keep(ctx, actor(1, "sources.manage"), j.TitleKey)
			return err
		})
		send := w.start(func(ctx context.Context) error {
			_, err := w.s.BeginDispatch(ctx, dispatchFor(j, "acct", hashA))
			return err
		})
		check(t, press.Commit())
		if err := <-send; !errors.Is(err, ErrStale) {
			t.Errorf("sent after the press: %v", err)
		}
		if got := must(w.s.Job(w.ctx, j.ID)); got.Kind != JobAdd || got.Status != JobQueued || len(w.dispatches(w.find(j.TitleKey))) != 0 {
			t.Errorf("job %+v", got)
		}
	})
}

// A leader that is replaced while it waits, at an add and at a page: it writes
// nothing, and the next one does both, once.
func TestSeasonTwoLeaders(t *testing.T) {
	handOver := func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE cluster_leader SET epoch=2,node_id='b' WHERE id=1`)
		return err
	}
	t.Run("add", func(t *testing.T) {
		w := newRaceWorld(t, newShowWorld(t, Policy{All: true}, 1))
		w.pass(20)
		w.lead("a", 1)
		j := w.season(Job{Status: JobRunning})
		next := w.begin(handOver)
		send := w.start(func(ctx context.Context) error {
			_, err := w.s.AsLeader("a", 1).BeginDispatch(ctx, dispatchFor(j, "acct", hashA))
			return err
		})
		check(t, next.Commit())
		if err := <-send; !errors.Is(err, ErrNotLeader) || len(w.dispatches(w.find(j.TitleKey))) != 0 {
			t.Fatalf("the former leader sent: %v", err)
		}
		// The next one takes the job over and sends, and nobody does again.
		w.exec(`UPDATE keep_jobs SET owner_node='b' WHERE id=?`, j.ID)
		d := dispatchFor(j, "acct", hashA)
		d.Node = "b"
		b := w.s.AsLeader("b", 2)
		must(b.BeginDispatch(w.ctx, d))
		d.AccountFP = "other"
		if _, err := b.BeginDispatch(w.ctx, d); !errors.Is(err, ErrSendsSpent) {
			t.Errorf("a second send: %v", err)
		}
	})
	t.Run("page", func(t *testing.T) {
		shows, fills := heldShow(t, 5)
		w := newRaceWorld(t, shows)
		w.lead("a", 1)
		next := w.begin(handOver)
		page := w.start(func(ctx context.Context) error {
			_, err := w.s.AsLeader("a", 1).BindHeld(ctx, w.show.ID, hashOf(1), fills, fine)
			return err
		})
		check(t, next.Commit())
		if err := <-page; !errors.Is(err, ErrNotLeader) {
			t.Fatalf("the former leader's page: %v", err)
		}
		if bound := must(w.s.AsLeader("b", 2).BindHeld(w.ctx, w.show.ID, hashOf(1), fills, fine)); len(bound) != len(fills) {
			t.Errorf("the next leader bound %v", bound)
		}
	})
}

// The show is set to do nothing by itself while the add waits for the
// leadership: it is not sent.
func TestSeasonAddWaitsForTheLeader(t *testing.T) {
	w := newRaceWorld(t, newShowWorld(t, Policy{All: true}, 1))
	w.pass(20)
	w.lead("a", 1)
	j := w.season(Job{Status: JobRunning})
	busy := w.begin(func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `SELECT 1 FROM cluster_leader WHERE id=1 FOR UPDATE`)
		return err
	})
	send := w.start(func(ctx context.Context) error {
		_, err := w.s.AsLeader("a", 1).BeginDispatch(ctx, dispatchFor(j, "acct", hashA))
		return err
	})
	off := false
	w.change(ShowEdit{Auto: &off})
	check(t, busy.Rollback())
	if err := <-send; !errors.Is(err, ErrStale) || len(w.dispatches(w.find(j.TitleKey))) != 0 {
		t.Errorf("sent: %v", err)
	}
}
