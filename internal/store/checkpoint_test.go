package store

import (
	"context"
	"runtime"
	"sync"
	"testing"
)

func TestWALReclaimBoundsWorkAfterConcurrentCommit(t *testing.T) {
	const shortWrite = `INSERT INTO hold_rows(id,v) VALUES (10000,x'cafe')`
	for _, tc := range []struct {
		name     string
		write    string
		truncate bool
	}{
		{"short tail", shortWrite, true},
		{"large tail", holdRows, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, gate, _ := openHoldDB(t)
			ctx := t.Context()
			if _, err := db.ExecContext(ctx, holdRows); err != nil {
				t.Fatal(err)
			}
			// Keep a reader on the copied prefix so the next writer must
			// append to this WAL instead of restarting it.
			unpin := sync.OnceFunc(pinSnapshot(t, db))
			defer unpin()
			conn, err := db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			var pageSize int64
			if err := conn.QueryRowContext(ctx, `PRAGMA page_size`).Scan(&pageSize); err != nil {
				t.Fatal(err)
			}
			frameBytes := pageSize + walFrameHeaderBytes
			busy, frames, prefix, err := walCheckpoint(ctx, conn, "PASSIVE")
			if err != nil || busy != 0 || frames != prefix || int64(prefix)*frameBytes <= maxReclaimTail {
				t.Fatalf("initial copy: busy=%d frames=%d copied=%d (%d bytes, want >%d) err=%v",
					busy, frames, prefix, int64(prefix)*frameBytes, maxReclaimTail, err)
			}
			// Commit on a different connection between the copy and the
			// truncate attempt, as a foreground writer can on a live pool.
			if _, err := db.ExecContext(ctx, tc.write); err != nil {
				t.Fatal(err)
			}
			busy, frames, copied, err := walCheckpoint(ctx, conn, "NOOP")
			tail := int64(frames-copied) * frameBytes
			if err != nil || busy != 0 || copied != prefix || tail <= 0 || (tail <= maxReclaimTail) != tc.truncate {
				t.Fatalf("after append: busy=%d frames=%d copied=%d (want %d) tail=%d bytes err=%v",
					busy, frames, copied, prefix, tail, err)
			}
			t.Logf("PASSIVE copied %d bytes; the writer appended %d bytes", int64(prefix)*frameBytes, tail)
			unpin()
			truncated, blocked, err := tryReclaimWAL(ctx, conn, frameBytes)
			if err != nil || blocked || truncated != tc.truncate {
				t.Fatalf("truncate=%v blocked=%v err=%v, want truncate=%v", truncated, blocked, err, tc.truncate)
			}
			if size := measuredWAL(t, gate); (size == 0) != tc.truncate {
				t.Errorf("WAL size=%d after truncate=%v", size, truncated)
			}
			if tc.truncate {
				var value string
				if err := db.QueryRowContext(ctx, `SELECT hex(v) FROM hold_rows WHERE id=10000`).Scan(&value); err != nil || value != "CAFE" {
					t.Fatalf("short commit after reclaim: value=%q err=%v", value, err)
				}
			} else {
				busy, remaining, checkpointed, err := walCheckpoint(ctx, conn, "NOOP")
				if err != nil || busy != 0 || remaining != frames || checkpointed != prefix {
					t.Fatalf("large tail after declined reclaim: busy=%d frames=%d copied=%d err=%v, want frames=%d copied=%d",
						busy, remaining, checkpointed, err, frames, prefix)
				}
			}
		})
	}
}

// A bulk writer between batches (WaitWALBudget) waits only for a WAL over
// its budget that this process can truncate, and then only until it has
// been: it waits on the WAL hold's events, never on a clock, and never
// gives up. Every wait below is for a state of the gate.
func TestWALBudgetWaitsOnlyForWhatCanBeTruncated(t *testing.T) {
	ctx := context.Background()
	t.Run("within budget", func(t *testing.T) {
		db, gate, _ := openHoldDB(t)
		if err := WaitWALBudget(ctx, db); err != nil {
			t.Fatal(err)
		}
		if n := holdCount(gate); n != 0 {
			t.Fatalf("%d holds began for a WAL of %d bytes", n, measuredWAL(t, gate))
		}
	})
	t.Run("empty WAL with a reader", func(t *testing.T) {
		db, gate, path := openHoldDB(t)
		if err := CheckpointFull(ctx, db); err != nil {
			t.Fatal(err)
		}
		defer pinOutside(t, path)()
		defer BeginLongRead(db, "maintenance read")()
		if size := measuredWAL(t, gate); size != 0 {
			t.Fatalf("WAL still has %d bytes", size)
		}
		if err := WaitWALBudget(ctx, db); err != nil {
			t.Fatal(err)
		}
		if n := holdCount(gate); n != 0 {
			t.Fatalf("%d holds began for an empty WAL", n)
		}
	})
	// Beta 8 waited 15 minutes here and failed the sync: under the fence
	// every checkpoint reports busy, so nothing could ever be truncated.
	t.Run("under the snapshot fence", func(t *testing.T) {
		db, gate, _ := openHoldDB(t)
		if _, err := db.ExecContext(ctx, holdRows); err != nil {
			t.Fatal(err)
		}
		gate.snapshot.Store(&fencedSnapshot{})
		defer gate.snapshot.Store(nil)
		if size := measuredWAL(t, gate); size <= holdBudget {
			t.Fatalf("WAL of %d bytes is within the %d-byte budget; the test proves nothing", size, holdBudget)
		}
		if err := WaitWALBudget(ctx, db); err != nil {
			t.Fatal(err)
		}
		if n := holdCount(gate); n != 0 {
			t.Fatalf("%d holds began under the fence", n)
		}
	})
	t.Run("reader in the pool", func(t *testing.T) {
		db, gate, _ := openHoldDB(t)
		end := pinSnapshot(t, db)
		if _, err := db.ExecContext(ctx, holdRows); err != nil {
			t.Fatal(err)
		}
		waited := make(chan error, 1)
		go func() { waited <- WaitWALBudget(ctx, db) }()
		awaitBulkWriterHeld(t, gate, waited)
		end()
		if err := <-waited; err != nil {
			t.Fatal(err)
		}
		if size := measuredWAL(t, gate); size > holdBudget {
			t.Fatalf("the writer went on with a WAL of %d bytes", size)
		}
	})
	t.Run("announced long read", func(t *testing.T) {
		db, gate, path := openHoldDB(t)
		endRead := pinOutside(t, path)
		endLongRead := BeginLongRead(db, "integrity check")
		if _, err := db.ExecContext(ctx, holdRows); err != nil {
			t.Fatal(err)
		}
		waited := make(chan error, 1)
		go func() { waited <- WaitWALBudget(ctx, db) }()
		awaitBulkWriterHeld(t, gate, waited)
		endRead()
		// Its connection is outside the pool: the end of the long read
		// is the event.
		endLongRead()
		if err := <-waited; err != nil {
			t.Fatal(err)
		}
	})
	t.Run("cancelled", func(t *testing.T) {
		db, gate, _ := openHoldDB(t)
		end := pinSnapshot(t, db)
		defer end()
		if _, err := db.ExecContext(ctx, holdRows); err != nil {
			t.Fatal(err)
		}
		cctx, cancel := context.WithCancel(ctx)
		waited := make(chan error, 1)
		go func() { waited <- WaitWALBudget(cctx, db) }()
		awaitBulkWriterHeld(t, gate, waited)
		cancel()
		if err := <-waited; err != context.Canceled {
			t.Fatalf("cancelled wait returned %v", err)
		}
	})
}

// awaitBulkWriterHeld waits until the bulk writer behind waited has begun a
// hold and waits for it, and the reclaimer waits for an event. It fails if
// the writer returns first.
func awaitBulkWriterHeld(t *testing.T, g *writeGate, waited chan error) {
	t.Helper()
	for walHoldOf(g) == nil {
		select {
		case err := <-waited:
			t.Fatalf("the writer went on (%v) with a WAL of %d bytes and a %d-byte budget", err, measuredWAL(t, g), g.walBudget.Load())
		default:
		}
		runtime.Gosched()
	}
	awaitHold(t, g, 1)
}

// A reader nothing here can name that keeps the WAL is reported once the
// hold has lasted walHoldReportAfter, and the hold's end is reported too.
// The writer waits throughout and fails nothing.
func TestWALHoldReportsReaderThatKeepsIt(t *testing.T) {
	ctx := context.Background()
	db, gate, path := openHoldDB(t)
	reports := make(chan WALHoldReport, 4)
	defer SetWALHoldReporter(ctx, db, func(r WALHoldReport) { reports <- r })()
	end := pinOutside(t, path)
	if _, err := db.ExecContext(ctx, holdRows); err != nil {
		t.Fatal(err)
	}
	waited := make(chan error, 1)
	go func() { waited <- WaitWALBudget(ctx, db) }()
	awaitBulkWriterHeld(t, gate, waited)
	select {
	case r := <-reports:
		t.Fatalf("a new hold was reported: %+v", r)
	default:
	}
	// Move the hold's start walHoldReportAfter back: the next refused
	// attempt, after the runtime checkpointer's pass, reports it.
	gate.mu.Lock()
	gate.walHold.began = gate.walHold.began.Add(-walHoldReportAfter)
	gate.mu.Unlock()
	if err := checkpointPass(ctx, db); err != nil {
		t.Fatal(err)
	}
	r := <-reports
	if r.Ended || r.Bytes <= holdBudget {
		t.Fatalf("report %+v", r)
	}
	if held, n, _ := holdState(gate); !held || n != 1 {
		t.Fatalf("after the report: held=%v waiting=%d", held, n)
	}
	end()
	if err := checkpointPass(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err := <-waited; err != nil {
		t.Fatal(err)
	}
	if r := <-reports; !r.Ended {
		t.Fatalf("end of the hold reported as %+v", r)
	}
}
