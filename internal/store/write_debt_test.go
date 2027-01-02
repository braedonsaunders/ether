package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

// debtDB is a file with rows of a page each, on a disk that takes price for a page.
func debtDB(t *testing.T, price time.Duration) (*sql.DB, *writeGate) {
	t.Helper()
	db, err := OpenPath(t.Context(), filepath.Join(t.TempDir(), "debt.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`CREATE TABLE debt(id INTEGER PRIMARY KEY, n INTEGER, pad BLOB);
		WITH RECURSIVE s(v) AS (SELECT 1 UNION ALL SELECT v+1 FROM s WHERE v<4000) INSERT INTO debt SELECT v,0,zeroblob(3500) FROM s`); err != nil {
		t.Fatal(err)
	}
	if err := CheckpointFull(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	g := gateOfDB(t.Context(), db)
	g.mu.Lock()
	g.pagePrice, g.pagePriceSet = price, price != 0
	g.mu.Unlock()
	return db, g
}

func writePages(first, count int) func(*sql.Tx) error {
	return func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE debt SET n=n+1 WHERE id>? AND id<=?`, first, first+count)
		return err
	}
}

func waitingPages(t *testing.T, db *sql.DB, g *writeGate) int {
	t.Helper()
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	pages, _, err := g.debt(t.Context(), conn)
	if err != nil {
		t.Fatal(err)
	}
	return pages
}

// However many chunks a background writer runs, the disk has what they wrote before the
// next one begins. Before, 64 MB of single pages could be waiting, and a person's save
// behind all of them.
func TestChunkBeginsWhenTheDiskHasWhatWasWritten(t *testing.T) {
	const price = 10 * time.Millisecond // 100 pages a second
	db, g := debtDB(t, price)
	most := 0
	for i := range 12 {
		if err := RunChunkTx(t.Context(), db, func(tx *sql.Tx) error {
			most = max(most, waitingPages(t, db, g))
			return writePages(i*300, 300)(tx)
		}); err != nil {
			t.Fatal(err)
		}
	}
	if limit := int(debtTime / price); most > limit {
		t.Errorf("%d pages were still waiting when a chunk began, more than %d", most, limit)
	}
	if waiting := waitingPages(t, db, g); waiting < 300 {
		t.Fatalf("the last chunk left %d pages: the test measures nothing", waiting)
	}
}

func TestPriceOfAChunkSetsTheSizeOfTheNext(t *testing.T) {
	db, _ := debtDB(t, 10*time.Millisecond)
	pace := &chunkPace{}
	ctx := context.WithValue(withChunkPace(t.Context(), pace), chunkPriceKey{}, &chunkPrice{pace: pace})
	chunk := func(rows int) {
		t.Helper()
		if err := RunChunkTx(ctx, db, func(tx *sql.Tx) error {
			pace.wrote(rows)
			defer pace.observe(time.Millisecond) // the hold alone would let it grow
			return writePages(0, rows)(tx)
		}); err != nil {
			t.Fatal(err)
		}
	}
	chunk(1000) // ten seconds of the disk's time
	if rows := ChunkRows(ctx, 100000); rows < 50 || rows > 150 {
		t.Errorf("the next chunk may write %d rows, a second of the disk is about 100", rows)
	}
	chunk(20)
	if rows := ChunkRows(ctx, 100000); rows != 30 {
		t.Errorf("after a cheap chunk %d rows, want half more than its 20", rows)
	}
}

// The price is taken from what the copies really take, and on a quick disk nobody waits
// and nobody copies for it.
func TestPriceOfAPageIsMeasured(t *testing.T) {
	db, g := debtDB(t, 0)
	g.mu.Lock()
	g.pagePrice = 0
	g.mu.Unlock()
	if err := RunChunkTx(t.Context(), db, writePages(0, 500)); err != nil {
		t.Fatal(err)
	}
	if _, err := PayForWrites(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	g.mu.Lock()
	price := g.pagePrice
	g.mu.Unlock()
	if price <= 0 {
		t.Fatal("no price after a copy")
	}
	g.mu.Lock()
	g.pagePrice, g.pagePriceSet = time.Microsecond, true
	g.mu.Unlock()
	for i := range 4 {
		if err := RunChunkTx(t.Context(), db, writePages(i*500, 500)); err != nil {
			t.Fatal(err)
		}
	}
	if waiting := waitingPages(t, db, g); waiting < 2000 {
		t.Errorf("%d pages waiting: chunks copy on a quick disk, too", waiting)
	}
}

// A price that was taken while the disk was somebody else's makes the chunks so small that
// no copy has many pages any more. Small ones correct it all the same.
func TestTooHighAPriceComesDownAgain(t *testing.T) {
	db, g := debtDB(t, 0)
	price := func() time.Duration {
		g.mu.Lock()
		defer g.mu.Unlock()
		return g.pagePrice
	}
	g.mu.Lock()
	g.pagePrice = 0
	g.notePaidLocked(40, 40*time.Second)
	g.mu.Unlock()
	if price() != pagePriceMost {
		t.Fatalf("a page costs %s", price())
	}
	for i := 0; price() > pagePriceMost/4; i++ { // ends only if it does
		if err := RunChunkTx(t.Context(), db, writePages(i%300*10, 10)); err != nil {
			t.Fatal(err)
		}
	}
}

// A reader that keeps the WAL from being copied holds chunks up once, not each of them.
func TestChunksGoOnBesideALongReader(t *testing.T) {
	defer func(d time.Duration) { debtRest = d }(debtRest)
	debtRest = 50 * time.Millisecond
	db, g := debtDB(t, 10*time.Millisecond)
	read, err := db.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer read.Rollback()
	var n int
	if err := read.QueryRow(`SELECT COUNT(*) FROM debt`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	chunk := func(ctx context.Context, first int) error { return RunChunkTx(ctx, db, writePages(first, 300)) }
	for i := range 2 { // the second finds what the first left, and waits
		if err := chunk(t.Context(), i*300); err != nil {
			t.Fatal(err)
		}
	}
	g.mu.Lock()
	told, inVain := g.debtTold, g.debtInVain
	g.mu.Unlock()
	if told.IsZero() || !inVain {
		t.Error("the log doesn't say that chunks go on")
	}
	debtRest = time.Hour // one more wait for this reader would not end
	for i := range 3 {
		if err := chunk(t.Context(), 600+i*300); err != nil {
			t.Fatal(err)
		}
	}
	// What waits behind the reader isn't the next chunk's: it may be as large as before.
	pace := &chunkPace{}
	paced := context.WithValue(withChunkPace(t.Context(), pace), chunkPriceKey{}, &chunkPrice{pace: pace})
	if err := RunChunkTx(paced, db, func(tx *sql.Tx) error {
		pace.wrote(64)
		defer pace.observe(time.Millisecond)
		return writePages(0, 10)(tx)
	}); err != nil {
		t.Fatal(err)
	}
	if rows := ChunkRows(paced, 100000); rows != 96 || waitingPages(t, db, g) < 1000 {
		t.Errorf("beside %d waiting pages the next chunk may write %d rows, want 96", waitingPages(t, db, g), rows)
	}
	// Once it has ended the disk catches up, and the next reader is waited for again.
	if err := read.Rollback(); err != nil {
		t.Fatal(err)
	}
	if _, err := PayForWrites(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	g.mu.Lock()
	inVain = g.debtInVain
	g.mu.Unlock()
	if waiting := waitingPages(t, db, g); waiting > 50 || inVain {
		t.Errorf("%d pages are left without the reader, still given up: %v", waiting, inVain)
	}
	next, err := db.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer next.Rollback()
	if err := next.QueryRow(`SELECT COUNT(*) FROM debt`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if err := chunk(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(20*time.Millisecond, cancel)
	if err := chunk(ctx, 300); err == nil {
		t.Error("a chunk that waits doesn't end with its work")
	}
}
