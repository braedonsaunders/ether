package store

import (
	"context"
	"database/sql"
	"time"
)

// What a chunk costs after its commit.
//
// A commit appends its pages to the WAL, which is quick on any disk. Then a checkpoint
// copies them to their places in the database file and syncs them: thousands of single
// pages go into the disk's queue at once, and whoever writes anything after that waits
// until all of them are written. On a disk with 150 accesses a second a save of one row
// stood still for 10 to 50 seconds that way, though the chunks before it had held the
// writer for less than one.
//
// So a background writer waits before a chunk until the disk has what was written before
// (payDebt), holding nothing, and copies and syncs it itself if nobody else does. And the
// size of its chunks goes by both times, the writer's turn and what comes after it
// (chunkPrice). The price of a page is measured whenever a copy is synced; on a quick disk
// it is some microseconds, and nothing changes there.

const (
	// debtTime is what the disk may still have to do when a chunk begins.
	debtTime = 500 * time.Millisecond
	// chunkPriceTarget is what a chunk may leave the disk to do: a save that comes
	// right after it waits for that long.
	chunkPriceTarget = time.Second
	// debtSample is how many pages a price is taken from at least.
	debtSample = 32
	// pagePriceMost is what a page may cost at most. A hard disk needs 7 ms for one.
	pagePriceMost = 50 * time.Millisecond
	// debtStep is between two looks while somebody else copies, or a reader is in the way.
	debtStep = 100 * time.Millisecond
	// debtUnknown stands for a look that couldn't tell the pages.
	debtUnknown = -1
	// priceUnknown stands for enough pages to take a price from.
	priceUnknown = debtTime + 1
	// debtSaid is how long after telling of such a reader the log tells it again.
	debtSaid = 10 * time.Minute
)

// debtRest is how long a chunk waits for a reader that keeps the WAL from being copied.
// It goes on then: the WAL's budget stops it if the reader stays (wal_hold.go).
var debtRest = 10 * time.Second

// notePaidLocked takes the price of a page from a sync of that many. The caller holds
// g.mu.
//
// Few pages say little: most of the time is the sync itself. But if a price is too high,
// because a sync once stood behind somebody else's work, the chunks become so small that
// no copy has many pages any more. So small ones are added up, and may lower it.
func (g *writeGate) notePaidLocked(pages int, took time.Duration) {
	if pages <= 0 || g.pagePriceSet {
		return
	}
	small := pages < debtSample
	if small {
		g.paidPages, g.paidTime = g.paidPages+pages, g.paidTime+took
		if g.paidPages < debtSample {
			return
		}
		pages, took = g.paidPages, g.paidTime
		g.paidPages, g.paidTime = 0, 0
	}
	price := min(max(took/time.Duration(pages), 1), pagePriceMost)
	switch {
	case small && price >= g.pagePrice:
		return
	case g.pagePrice != 0:
		price = (g.pagePrice + price) / 2
	}
	g.pagePrice = price
}

// debt is how many pages the disk doesn't have yet at their places, and what they cost.
// Without a price they cost nothing until there are enough to take it from.
func (g *writeGate) debt(ctx context.Context, conn *sql.Conn) (pages int, price time.Duration, err error) {
	busy, frames, copied, err := walCheckpoint(ctx, conn, "NOOP")
	if err != nil {
		return 0, 0, err
	}
	if busy != 0 || frames < 0 {
		return debtUnknown, 0, nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	pages = max(frames-copied, 0) + g.walUnsynced
	if g.pagePrice == 0 && pages >= debtSample {
		return pages, priceUnknown, nil
	}
	return pages, time.Duration(pages) * g.pagePrice, nil
}

// payDebt returns when the disk has no more to do than debtTime, and how many pages are
// still left (chunkPages). The caller holds nothing that anybody waits for. A copy that fails is told by whoever truncates the
// WAL; the chunk itself may still succeed.
func (g *writeGate) payDebt(ctx context.Context, db *sql.DB) (left int, err error) {
	if g == nil || DialectOf(db) != SQLite || g.walPath() == "" {
		return 0, nil
	}
	g.mu.Lock()
	reclaimable := g.reclaimableLocked()
	g.mu.Unlock()
	if !reclaimable {
		return debtUnknown, nil // nothing is copied now, or the open path does it by itself
	}
	began, last := time.Now(), -1
	for {
		pages, price, ok := g.lookDebt(ctx, db, last >= 0)
		if !ok {
			return pages, ctx.Err()
		}
		if price <= debtTime {
			g.mu.Lock()
			g.debtInVain = false // no reader is in the way
			g.mu.Unlock()
			return pages, ctx.Err()
		}
		if last >= 0 {
			// Not fewer: somebody else copies just now, or a reader is in the way.
			stuck := pages >= last
			g.mu.Lock()
			g.debtInVain = stuck && (g.debtInVain || time.Since(began) >= debtRest)
			inVain := g.debtInVain
			g.mu.Unlock()
			if stuck && price == priceUnknown {
				return pages, nil // nothing could be copied to take a price from
			}
			if inVain {
				g.sayDebt(pages, price)
				return pages, nil // and the next chunk doesn't wait for the same reader again
			}
			if stuck {
				select {
				case <-ctx.Done():
					return pages, ctx.Err()
				case <-time.After(debtStep):
				}
			}
		}
		last = pages
	}
}

// lookDebt copies and syncs what there is, if copy says so, and returns what is left. It
// has a connection of the pool only for that.
func (g *writeGate) lookDebt(ctx context.Context, db *sql.DB, copy bool) (pages int, price time.Duration, ok bool) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return debtUnknown, 0, false
	}
	defer conn.Close()
	if copy {
		if _, _, _, err := walCheckpoint(ctx, conn, "PASSIVE"); err != nil {
			return debtUnknown, 0, false
		}
		g.syncCopied()
	}
	if pages, price, err = g.debt(ctx, conn); err != nil {
		return debtUnknown, 0, false
	}
	return pages, price, true
}

// sayDebt tells once in a while that chunks go on although the disk is behind.
func (g *writeGate) sayDebt(pages int, price time.Duration) {
	g.mu.Lock()
	said := time.Since(g.debtTold) < debtSaid
	if !said {
		g.debtTold = time.Now()
	}
	_, reader := g.longReadLocked()
	g.mu.Unlock()
	if !said {
		storeLog().Info("store: background writers go on although a reader keeps what they wrote from being copied",
			"pages", pages, "disk_time", price, "reader", reader)
	}
}

// PayForWrites is what RunChunkTx does before a chunk, for other writers of chunks: it
// returns when the disk has what was written before. Only work behind which nobody waits
// may call it, and only where nobody can join it.
func PayForWrites(ctx context.Context, db *sql.DB) (left int, err error) {
	return gateOfDB(ctx, db).payDebt(ctx, db)
}

// WritePrice is what the disk has to do for a chunk that was just committed: for the pages
// that are waiting now beyond those that were left when it began (PayForWrites). Behind a
// reader thousands may be waiting that aren't the chunk's.
func WritePrice(ctx context.Context, db *sql.DB, left int) time.Duration {
	g := gateOfDB(ctx, db)
	if g == nil || left == debtUnknown || DialectOf(db) != SQLite || g.walPath() == "" {
		return 0
	}
	pages, _, ok := g.lookDebt(ctx, db, false)
	if !ok || pages == debtUnknown {
		return 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return time.Duration(max(pages-left, 0)) * g.pagePrice
}

// ChunkHeld is a chunk's hold of the writer with its price: what a pace that aims for
// target goes by. Both count in full, each against its own target.
func ChunkHeld(held, price, target time.Duration) time.Duration {
	return max(held, time.Duration(float64(price)*float64(target)/float64(chunkPriceTarget)))
}

type chunkPriceKey struct{}

// chunkPrice carries the price of a chunk from RunChunkTx to whoever sets the size of
// the next: a step of an upgrade names its pace, others read price.
type chunkPrice struct {
	pace  *chunkPace
	price time.Duration
}

// noteChunkPrice is called right after a chunk's commit. left is what payDebt left.
func noteChunkPrice(ctx context.Context, db *sql.DB, left int) {
	note, ok := ctx.Value(chunkPriceKey{}).(*chunkPrice)
	if !ok {
		return
	}
	note.price = WritePrice(ctx, db, left)
	note.pace.paid(note.price)
}
