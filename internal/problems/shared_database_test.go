package problems

import (
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

// Servers of a cluster record the same things in one database at once: all of
// them see a server go. A write that meets another's is made on the problem as
// it then is, instead of being dropped as "problem not found".
func TestWriteMeetingAnotherServersWriteIsMade(t *testing.T) {
	if os.Getenv(store.TestPostgresEnv) == "" {
		t.Skip("needs PostgreSQL: SQLite has one writer")
	}
	ctx := t.Context()
	var logs strings.Builder
	svc, clock := newTestService(t, Options{Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	lost := Occurrence{Type: TypeNodeLost, Subject: Subject{Kind: "node", ID: "three", Name: "Three"}, Text: "Three stopped checking in"}
	svc.Report(ctx, lost)
	page, err := svc.List(ctx, Query{})
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("list = %+v, err = %v", page, err)
	}
	id := page.Items[0].ID

	// meet runs write while another server's write of the row is not yet in,
	// and lets that one in once write waits for the row.
	meet := func(write func()) {
		t.Helper()
		other, err := svc.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer other.Rollback()
		if _, err := other.ExecContext(ctx, `UPDATE problems SET occurrences=occurrences+1 WHERE id=?`, id); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			write()
		}()
		for waiting := false; !waiting; {
			select {
			case <-done:
				t.Fatal("finished without meeting the other write")
			default:
			}
			if err := svc.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE wait_event_type='Lock' AND query LIKE 'UPDATE problems SET type=%')`).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
		}
		if err := other.Commit(); err != nil {
			t.Fatal(err)
		}
		<-done
	}

	clock.t = clock.t.Add(1)
	meet(func() { svc.Report(ctx, lost) })
	got, err := svc.Get(ctx, id)
	if err != nil || got.Occurrences != 3 || strings.Contains(logs.String(), "could not record") {
		t.Fatalf("occurrences = %d, err = %v, logs = %s", got.Occurrences, err, logs.String())
	}
	var resolveErr error
	meet(func() { resolveErr = svc.Resolve(ctx, id) })
	got, err = svc.Get(ctx, id)
	if resolveErr != nil || err != nil || got.Status != StatusResolved || got.Occurrences != 4 {
		t.Fatalf("resolve = %v, problem = %+v, err = %v", resolveErr, got, err)
	}
}
