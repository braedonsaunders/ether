package app

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// The sweep measures a request once its own statements have ended, also those that go on
// when it has been answered. Others it doesn't wait for, and one that hangs stays open.
func TestRouteSweepWaitsForTheStatementsOfItsRequest(t *testing.T) {
	db := store.OpenTest(t)
	ctx, stats := store.WithQueryStats(t.Context())
	stats.TrackOpenStatements()
	open := func(ctx context.Context) (end func()) {
		rows, err := db.QueryContext(ctx, `SELECT 1 UNION ALL SELECT 2`)
		if err != nil {
			t.Fatal(err)
		}
		if !rows.Next() {
			t.Fatal("no row")
		}
		return func() { _ = rows.Close() }
	}
	left := func() (n int64) {
		for _, statement := range stats.Statements() {
			n += statement.Open
		}
		return n
	}
	if behind := awaitRequestStatements(ctx, time.Minute); len(behind) != 0 {
		t.Fatalf("nothing runs, and it names %v", behind)
	}
	other := open(context.Background())
	if behind := awaitRequestStatements(ctx, time.Minute); len(behind) != 0 {
		t.Fatalf("another's statement runs, and it names %v", behind)
	}
	other()
	end := open(ctx)
	if behind := awaitRequestStatements(ctx, 50*time.Millisecond); len(behind) != 1 || left() != 1 {
		t.Fatalf("one hangs: it names %v, %d are open", behind, left())
	}
	time.AfterFunc(50*time.Millisecond, end)
	if behind := awaitRequestStatements(ctx, 5*time.Minute); len(behind) != 1 || left() != 0 {
		t.Fatalf("one goes on for a moment: it names %v, %d are open", behind, left())
	}
	if behind := awaitRequestStatements(context.Background(), time.Minute); behind != nil {
		t.Fatalf("it waited for %v of nobody's request", behind)
	}
}
