package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io/fs"
	"runtime"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/livestat"
	"github.com/braedonsaunders/ether/internal/schedule"
)

// walCheckpointInterval is how often a background PASSIVE checkpoint copies
// WAL frames into the database. Short enough that one checkpoint stays a
// small fsync, long enough that an idle server is not rewriting the file
// continuously.
const walCheckpointInterval = time.Second

// Background writers stop adding frames while readers keep an oversized WAL
// from being recycled, even if PASSIVE has already copied all of its pages.
const activeWALLimit = 2 * journalSizeLimit

const walFrameHeaderBytes = 24

type checkpointFenceKey struct{}

// Checkpoint copies WAL frames back into the database using PASSIVE only.
// The truncate argument is retained for source compatibility, but no longer
// permits a strong checkpoint on a live pool. An idle InUse snapshot cannot
// fence the next writer, and TRUNCATE may copy/sync for longer than admission
// deadlines even after a successful PASSIVE. Physical reclamation requires the
// separate database-generation lifecycle, not a busy-timeout or idle hint.
// The existing journal_size_limit still bounds retained WAL upon full
// checkpoint plus subsequent writer reuse; it is not a peak-size/I/O bound.
// PostgreSQL owns its own checkpoints; no server CHECKPOINT is issued here.
func Checkpoint(ctx context.Context, db *sql.DB, _ bool) error {
	_, err := passiveCheckpoint(ctx, db)
	return err
}

// CheckpointUpgradeSpace confirms the frames were copied and SQLite's
// logical page count is reflected in the physical main file.
func CheckpointUpgradeSpace(ctx context.Context, db *sql.DB, path string) (bool, error) {
	copied, err := passiveCheckpoint(ctx, db)
	if err != nil || !copied || db == nil || DialectOf(db) == Postgres {
		return copied, err
	}
	var logicalBytes, freePages int64
	if err := db.QueryRowContext(ctx, `SELECT page_size*page_count,freelist_count
		FROM pragma_page_size(),pragma_page_count(),pragma_freelist_count()`).Scan(&logicalBytes, &freePages); err != nil {
		return false, err
	}
	physicalBytes, err := livestat.Size(path)
	if err != nil {
		return false, err
	}
	if freePages > vacuumSlackPages {
		return false, nil
	}
	if physicalBytes > logicalBytes && runtime.GOOS == "windows" {
		// Windows SQLite can silently leave a mapped file oversized and
		// mark that WAL prefix copied. Put a fresh logical database size
		// in the WAL so a later checkpoint retries the truncation.
		if freePages == 0 && !gateOfDB(ctx, db).allowUpgradeScratch(time.Now()) {
			return false, nil
		}
		return false, retrySQLiteMainFileTruncation(ctx, db, freePages)
	}
	return physicalBytes == logicalBytes, nil
}

// A persistent mapping can outlast the reuse slack. Limit the scratch
// transaction's schema work to the online maintenance retry interval. The
// regular checkpoint and file-size checks still run on every call.
func (g *writeGate) allowUpgradeScratch(now time.Time) bool {
	if g == nil {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if now.Before(g.nextUpgradeScratch) {
		return false
	}
	g.nextUpgradeScratch = now.Add(onlineRetryCap)
	return true
}

func retrySQLiteMainFileTruncation(ctx context.Context, db *sql.DB, freePages int64) error {
	ctx = MaintenanceWrite(ctx)
	if freePages > 0 {
		_, err := db.ExecContext(ctx, `PRAGMA incremental_vacuum(1)`)
		return err
	}
	// An external mapping can outlast the reuse slack. Allocate and release
	// a page in this transaction so incremental_vacuum can still record
	// the logical end of the database. No scratch table is committed.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `
		CREATE TABLE main.__ether_upgrade_reclaim_page (id INTEGER PRIMARY KEY);
		DROP TABLE main.__ether_upgrade_reclaim_page;
		PRAGMA incremental_vacuum(1);
	`); err != nil {
		return err
	}
	return tx.Commit()
}

func passiveCheckpoint(ctx context.Context, db *sql.DB) (bool, error) {
	if db == nil || DialectOf(db) == Postgres {
		return true, nil
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	var mode string
	if err := conn.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&mode); err != nil {
		return false, err
	}
	if !strings.EqualFold(mode, "wal") {
		return true, nil
	}
	busy, logFrames, checkpointed, err := walCheckpoint(ctx, conn, "PASSIVE")
	return err == nil && busy == 0 && checkpointed >= logFrames, err
}

func walCheckpoint(ctx context.Context, conn *sql.Conn, mode string) (busy, logFrames, checkpointed int, err error) {
	// The main file of a fenced database is the snapshot still being copied
	// (premigrate_online.go). Report busy, as for a reader pinning the WAL.
	if connGate(conn).snapshotFenced() {
		return 1, 0, 0, nil
	}
	var query string
	switch mode {
	case "NOOP":
		query = `PRAGMA wal_checkpoint(NOOP)`
	case "PASSIVE":
		query = `PRAGMA wal_checkpoint(PASSIVE)`
	case "TRUNCATE":
		// This canonical statement is writer-admitted by writes(). The gate
		// stays held until QueryRow.Scan closes its rows, including busy=1.
		// Admission does not make SQLite checkpoint I/O preemptible.
		query = `PRAGMA wal_checkpoint(TRUNCATE)`
	default:
		return 0, 0, 0, fmt.Errorf("wal checkpoint %s: unknown mode", mode)
	}
	err = conn.QueryRowContext(ctx, query).Scan(&busy, &logFrames, &checkpointed)
	if err != nil {
		err = fmt.Errorf("wal checkpoint %s: %w", mode, err)
	}
	return busy, logFrames, checkpointed, err
}

// ErrCheckpointBusy means SQLite reported that the TRUNCATE checkpoint
// could not finish.
var ErrCheckpointBusy = errors.New("store: WAL truncate checkpoint did not finish")

// CheckpointFull copies every WAL frame into the database file with a
// TRUNCATE checkpoint, waiting up to the connection's busy_timeout for
// readers and writers. Under synchronous=NORMAL, which every pool
// connection uses, SQLite syncs the WAL before the copy and the database
// file after it, so on nil everything committed before the call is in the
// synced database file, frames that came with a restored WAL included.
// A checkpoint that cannot finish returns ErrCheckpointBusy or SQLite's
// error. Rollback-journal databases and PostgreSQL need no checkpoint.
func CheckpointFull(ctx context.Context, db *sql.DB) error {
	if db == nil || DialectOf(db) == Postgres {
		return nil
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	var mode string
	if err := conn.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&mode); err != nil {
		return err
	}
	if !strings.EqualFold(mode, "wal") {
		return nil
	}
	busy, _, _, err := walCheckpoint(ctx, conn, "TRUNCATE")
	if err != nil {
		return err
	}
	if busy != 0 {
		return ErrCheckpointBusy
	}
	return nil
}

// RunCheckpointer copies frames without writer admission. It reclaims an
// oversized WAL only after a complete copy and a fenced, non-waiting attempt.
// The old idle callback remains for source compatibility. onErr may be nil.
//
// Chunk writers held for the WAL (wal_hold.go) rely on this loop for one
// thing: a reader that ends without an event of its own, such as one in
// another process, leaves nothing else to try the truncate again.
func RunCheckpointer(ctx context.Context, db *sql.DB, _ func() bool, onErr func(error)) {
	if db == nil || DialectOf(db) == Postgres {
		return
	}
	var seen walSeen
	for schedule.Wait(ctx, time.Now, walCheckpointInterval) {
		before, ok := seen.unchanged(ctx, db)
		if ok {
			continue
		}
		if err := checkpointPass(ctx, db); err != nil {
			if ctx.Err() == nil && onErr != nil {
				onErr(err)
			}
			continue
		}
		seen.last, seen.copied = before, true
	}
}

// walSeen lets an idle server skip the checkpointer's statements: a pass
// that copied everything leaves nothing to do until a commit appends to
// the WAL, which changes its modification time. A WAL over its budget is
// tried every pass, as a reader elsewhere may have let it go.
type walSeen struct {
	path     string
	resolved bool
	last     walStamp
	copied   bool
}

type walStamp struct {
	size    int64
	modTime time.Time
}

// unchanged stats the WAL (no statement) and reports whether it is as the
// last complete pass left it. before is the stamp to keep when this pass
// completes: a commit after it makes the next stamp differ.
func (w *walSeen) unchanged(ctx context.Context, db *sql.DB) (before walStamp, ok bool) {
	if !w.resolved {
		path, err := SQLiteWALFile(ctx, db)
		if err != nil {
			return walStamp{}, false
		}
		w.path, w.resolved = path, true
	}
	if w.path == "" {
		// In memory: there is no WAL to copy.
		return walStamp{}, w.copied
	}
	st, err := livestat.Stat(w.path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return walStamp{}, false
	default:
		before = walStamp{size: st.Size(), modTime: st.ModTime()}
	}
	return before, w.copied && before.size <= journalSizeLimit && before.size == w.last.size && before.modTime.Equal(w.last.modTime)
}

// checkpointPass is one turn of the runtime checkpointer. Each connection it
// gives back to the pool is an event for the WAL reclaimer, and a WAL over
// journalSizeLimit is truncated here when nothing reads from it.
func checkpointPass(ctx context.Context, db *sql.DB) error {
	large, err := walLargerThan(ctx, db, journalSizeLimit)
	if err != nil {
		return err
	}
	if large {
		_, err = checkpointLargeWAL(ctx, db)
		return err
	}
	return Checkpoint(ctx, db, false)
}

// CheckpointBulkWrite gives chunked writers a checkpoint opportunity after
// commit, including before the runtime checkpointer starts. As on the live
// pool, copy with PASSIVE and only try to truncate an already copied WAL
// under the nonblocking writer fence.
func CheckpointBulkWrite(ctx context.Context, db *sql.DB) error {
	if db == nil || DialectOf(db) == Postgres {
		return nil
	}
	large, err := walLargerThan(ctx, db, journalSizeLimit)
	if err != nil || !large {
		return err
	}
	_, err = checkpointLargeWAL(ctx, db)
	return err
}

// walLargerThan reports whether db's WAL is over limit. A WAL that cannot
// be measured is an error, never within limit.
func walLargerThan(ctx context.Context, db *sql.DB, limit int64) (bool, error) {
	size, err := WALSize(ctx, db)
	return err == nil && size > limit, err
}

type walProgress struct {
	frames, pending int
	frameBytes      int64
	busy            bool
}

func checkpointLargeWAL(ctx context.Context, db *sql.DB) (walProgress, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return walProgress{}, err
	}
	defer conn.Close()
	busy, frames, copied, err := walCheckpoint(ctx, conn, "PASSIVE")
	if err != nil {
		return walProgress{}, err
	}
	if busy != 0 || frames < 0 {
		// A concurrent checkpoint owns the WAL. Leave admission decisions
		// to its result on the next poll.
		return walProgress{busy: busy != 0}, nil
	}
	var pageSize int64
	if err := conn.QueryRowContext(ctx, `PRAGMA page_size`).Scan(&pageSize); err != nil {
		return walProgress{}, err
	}
	state := walProgress{frames: frames, pending: frames - copied, frameBytes: pageSize + walFrameHeaderBytes}
	// The callers found the file large. It is cut also when few of its frames,
	// or none, are in use.
	if state.pending == 0 {
		done, _, err := tryReclaimWAL(ctx, conn, state.frameBytes)
		if done || err != nil {
			return walProgress{}, err
		}
	}
	return state, nil
}

// maxReclaimTail bounds how much checkpoint I/O can run under the writer
// fence after PASSIVE has copied the WAL.
const maxReclaimTail = 256 << 10

// The fence prevents an in-process writer from appending frames between the
// NOOP check and TRUNCATE. Give up if writers have added a large tail, but
// permit a short commit in that gap so steady foreground writes don't keep
// chunk writers held indefinitely. A reader or external writer wins
// immediately because SQLite's busy handler is off during the attempt.
func tryReclaimWAL(ctx context.Context, conn *sql.Conn, frameBytes int64) (truncated, blocked bool, err error) {
	gate := connGate(conn)
	if gate == nil {
		return false, false, nil
	}
	if _, err := conn.ExecContext(ctx, `PRAGMA busy_timeout=0`); err != nil {
		return false, false, err
	}
	defer func() {
		if _, err := conn.ExecContext(context.WithoutCancel(ctx), `PRAGMA busy_timeout=10000`); err != nil {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()
	if !gate.tryAcquire() {
		return false, false, nil
	}
	// This release measures the WAL for held chunk turns (wal_hold.go) but
	// is not an event for the reclaimer, whose own truncate this may be: a
	// truncate that a reader stopped would otherwise run again at once.
	defer gate.releaseTurn(false)
	busy, frames, copied, err := walCheckpoint(ctx, conn, "NOOP")
	if err != nil || busy != 0 || frames < 0 || int64(frames-copied)*frameBytes > maxReclaimTail {
		return false, false, err
	}
	busy, _, _, err = walCheckpoint(context.WithValue(ctx, checkpointFenceKey{}, gate), conn, "TRUNCATE")
	if err != nil || busy != 0 {
		return false, err == nil && busy != 0, err
	}
	gate.truncatedWAL()
	return true, false, nil
}

// TruncateWAL runs a TRUNCATE checkpoint when the WAL file is larger than
// journalSizeLimit. Readers that never pause keep SQLite from restarting
// the WAL, so its file grows by everything written; a bulk job calls this
// between batches to bound it. It waits at most wait for readers on older
// snapshots (writers wait behind it meanwhile) and reports whether the WAL
// was truncated. PostgreSQL returns at once.
func TruncateWAL(ctx context.Context, db *sql.DB, wait time.Duration) (bool, error) {
	if db == nil || DialectOf(db) == Postgres {
		return false, nil
	}
	large, err := walLargerThan(ctx, db, journalSizeLimit)
	if err != nil || !large {
		return false, err
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, fmt.Sprintf(`PRAGMA busy_timeout=%d`, wait.Milliseconds())); err != nil {
		return false, err
	}
	defer conn.ExecContext(context.WithoutCancel(ctx), `PRAGMA busy_timeout=10000`)
	busy, _, _, err := walCheckpoint(ctx, conn, "TRUNCATE")
	if err != nil && strings.Contains(err.Error(), "SQLITE_BUSY") {
		return false, nil
	}
	return err == nil && busy == 0, err
}
