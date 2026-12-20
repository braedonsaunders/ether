package viewerpolicy

import (
	"context"
	"testing"
	"time"

	_ "github.com/braedonsaunders/ether/internal/favorites"
	"github.com/braedonsaunders/ether/internal/store"
)

// A writer transaction that touches a policy table publishes its advance at
// commit (PostgreSQL v12). While it is open, a viewer read must neither wait
// on the epoch row lock nor fail with ErrChanged, and the policy change must
// only become visible after the commit.
func TestPostgresLongPolicyWriterDoesNotBlockViewerFence(t *testing.T) {
	db := store.OpenTest(t)
	if store.DialectOf(db) != store.Postgres {
		t.Skip("PostgreSQL required")
	}
	db.SetMaxOpenConns(4)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := db.ExecContext(ctx, `INSERT INTO favorites_items(viewer_id,kind,subject_id,added_at) VALUES (72,'title','fixture',0)`); err != nil {
		t.Fatal(err)
	}
	epoch, err := Read(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO favorites_items(viewer_id,kind,subject_id,added_at) VALUES (73,'title','fixture',0)`); err != nil {
		t.Fatal(err)
	}
	// Uncommitted: another connection still reads the old epoch.
	if mid, err := Read(ctx, db); err != nil || mid != epoch {
		t.Fatalf("epoch published before commit: %d -> %d (%v)", epoch, mid, err)
	}
	start := time.Now()
	fenced := make(chan error, 1)
	go func() {
		rtx, err := db.BeginTx(ctx, nil)
		if err == nil {
			err = Fence(ctx, db, rtx, epoch)
			if err == nil {
				err = CheckReadSnapshot(ctx, db, epoch, 0, false)
			}
			if err == nil {
				err = rtx.Commit()
			}
			if err != nil {
				rtx.Rollback()
			}
		}
		fenced <- err
	}()
	select {
	case err := <-fenced:
		if err != nil {
			t.Fatalf("viewer fence failed behind an open writer transaction: %v (after %v)", err, time.Since(start))
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("viewer fence blocked behind an open writer transaction for %v", time.Since(start))
	}
	fenceWait := time.Since(start)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	after, err := Read(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if after != epoch+1 {
		t.Fatalf("commit published %d -> %d, want exactly one advance", epoch, after)
	}
	var pending int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM viewer_policy_pending`).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if pending != 0 {
		t.Fatalf("pending advances left after commit: %d", pending)
	}
	// Once published, a fence for the old epoch is refused.
	rtx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := Fence(ctx, db, rtx, epoch); err != ErrChanged {
		t.Fatalf("stale fence after commit = %v, want ErrChanged", err)
	}
	rtx.Rollback()
	// A rolled-back writer publishes nothing.
	rtx, err = conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rtx.ExecContext(ctx, `UPDATE favorites_items SET added_at=9 WHERE viewer_id=72`); err != nil {
		t.Fatal(err)
	}
	if err := Fence(ctx, db, rtx, after); err != ErrChanged {
		t.Fatalf("fence inside an arming transaction = %v, want ErrChanged", err)
	}
	if err := rtx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if rolled, err := Read(ctx, db); err != nil || rolled != after {
		t.Fatalf("rollback moved epoch %d -> %d (%v)", after, rolled, err)
	}
	t.Logf("fence wait with open policy writer: %v", fenceWait)
}

// Policy writes repeat over several cycles while each reader fences under the
// epoch it read. Before v12 the reader queued behind the writer's epoch row
// lock and then failed with ErrChanged after the commit; with v12 it completes
// inside the writer transaction.
func TestPostgresViewerFenceWaitsUnderPolicyWrites(t *testing.T) {
	db := store.OpenTest(t)
	if store.DialectOf(db) != store.Postgres {
		t.Skip("PostgreSQL required")
	}
	db.SetMaxOpenConns(4)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	const cycles = 10
	var errs int
	var total time.Duration
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for i := 0; i < cycles; i++ {
		epoch, err := Read(ctx, db)
		if err != nil {
			t.Fatal(err)
		}
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO favorites_items(viewer_id,kind,subject_id,added_at) VALUES (?,?,?,0)`, 200+i, "title", "fixture"); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			time.Sleep(100 * time.Millisecond)
			done <- tx.Commit()
		}()
		start := time.Now()
		rtx, err := db.BeginTx(ctx, nil)
		if err == nil {
			err = Fence(ctx, db, rtx, epoch)
			if err == nil {
				err = rtx.Commit()
			} else {
				rtx.Rollback()
			}
		}
		total += time.Since(start)
		if err != nil {
			errs++
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM favorites_items WHERE viewer_id >= 200`); err != nil {
		t.Fatal(err)
	}
	t.Logf("%d policy writer cycles: fence errors=%d/%d, mean fence latency=%v", cycles, errs, cycles, total/cycles)
	if errs != 0 {
		t.Fatalf("viewer fences failed under open policy writers: %d/%d (mean latency %v)", errs, cycles, total/cycles)
	}
	if mean := total / cycles; mean > 50*time.Millisecond {
		t.Fatalf("viewer fence queued behind open policy writer: mean latency %v", mean)
	}
}
