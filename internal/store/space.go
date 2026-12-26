package store

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/braedonsaunders/ether/internal/datafs"
)

// SQLite space policy.
//
// Deleted rows leave free pages that SQLite reuses for later writes, but the
// file never shrinks on its own (auto_vacuum NONE). Retention prunes and
// moved-out data can free hundreds of megabytes at once, so every database
// runs with auto_vacuum=INCREMENTAL and the daily Maintain returns free
// pages beyond a small reuse slack with PRAGMA incremental_vacuum, in short
// steps. New databases get INCREMENTAL from the DSN (it must be set before
// the first table exists, and it also makes VACUUM INTO copies, so backups
// and pre-migrate snapshots, incremental). An existing NONE database needs
// one whole-file rewrite before it can return pages incrementally. Ether
// performs that conversion during idle maintenance or on an owner's request.
//
// Measured with the modernc driver on a laptop SSD (2026-11-07):
//   - converting VACUUM: 1.05 GB in 9.5 s + 1.5 s checkpoint, 2.9 GB in 99 s + 34 s.
//     The WAL grows to the database size and the temp copy is a second
//     database size, so conversion needs about twice the database free.
//     With temp_store=MEMORY the temp copy is in RAM (2.66 GB RSS for the
//     1.05 GB database), so the conversion switches the connection to FILE.
//   - incremental_vacuum: 512-page steps hold the write lock ≤19 ms on 2.9 GB;
//     167 MB returned in 1 s; 335 MB of freed blob pages in 2.8 s at 2048 pages.
//     That was with the file in memory.
//   - pointer-map overhead of INCREMENTAL: 307 pages (0.12%) on 1.05 GB.
//
// PostgreSQL reuses dead tuples through autovacuum. Retention deletes there
// run in PruneBatch-row transactions so autovacuum keeps up; Ether never runs
// VACUUM FULL, which locks tables.
const (
	SQLiteAutoVacuumNone  = 0
	autoVacuumIncremental = 2
	// vacuumStepLeast and vacuumStepMost are the pages of one incremental_vacuum
	// write transaction (vacuumPace). It begins with the least.
	vacuumStepLeast = 32
	vacuumStepMost  = 4096
	// vacuumSlackPages free pages are kept for reuse instead of being
	// returned and allocated again (8 MB at the default 4 KB page).
	vacuumSlackPages = 2048
	// vacuumHold is how long a step may hold the writer. After one that held it for
	// longer than vacuumHoldMost the next is one of the least.
	vacuumHold     = 50 * time.Millisecond
	vacuumHoldMost = 2 * vacuumHold
	// vacuumThere is for how long after they asked for a page, or saved something,
	// people count as there. A step is followed by a pause as long as itself, or
	// vacuumBeside times as long while they are, so that it is a tenth of the time.
	vacuumThere  = 30 * time.Second
	vacuumBeside = 9
	// vacuumStepPause lets queued writers run between steps.
	vacuumStepPause = 5 * time.Millisecond
	// vacuumGiveWay is how long a step waits for a page that somebody waits for now.
	vacuumGiveWay = 10 * time.Second
	// vacuumReadAhead is how long a step reads what it needs before it takes the
	// writer. What it has read by then is the step.
	vacuumReadAhead = 250 * time.Millisecond
	// vacuumLookPages is after how many pages at least a step looks whether it has to
	// end. A large one looks after vacuumStepLeast.
	vacuumLookPages = 4
	// A step that held the writer for longer than vacuumSlow, for all its care, met a
	// disk that something else keeps busy. The next one follows after vacuumRest.
	vacuumSlow = time.Second
	vacuumRest = 10 * time.Minute
)

// SQLiteAutoVacuum reports how an SQLite database releases unused pages.
func SQLiteAutoVacuum(ctx context.Context, db *sql.DB) (int, error) {
	var mode int
	err := db.QueryRowContext(ctx, `PRAGMA auto_vacuum`).Scan(&mode)
	return mode, err
}

type holdFreePagesKey struct{}

// HoldFreePages has ReleaseFreePages stand still, between two steps, for as long as held
// reports true: a check of the whole database, which reads for hours, goes first.
func HoldFreePages(ctx context.Context, held func() bool) context.Context {
	return context.WithValue(ctx, holdFreePagesKey{}, held)
}

func awaitFreePagesHold(ctx context.Context) error {
	held, _ := ctx.Value(holdFreePagesKey{}).(func() bool)
	for held != nil && held() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return ctx.Err()
}

// ReleaseFreePages returns free pages beyond vacuumSlackPages to the
// filesystem in short steps (vacuumPace) and reports how many it returned. A
// database still in auto_vacuum NONE (not converted yet) returns none.
// PostgreSQL does nothing.
func ReleaseFreePages(ctx context.Context, db *sql.DB) (int64, error) {
	if db == nil || DialectOf(db) == Postgres {
		return 0, nil
	}
	if mode, err := SQLiteAutoVacuum(ctx, db); err != nil || mode != autoVacuumIncremental {
		return 0, err
	}
	return releasePages(ctx, &vacuumRun{db: db, gate: gateOfDB(ctx, db), ahead: vacuumReader{db: db}})
}

// pageReleaser is a database that returns its free pages in steps.
type pageReleaser interface {
	// free is how many pages there are to return.
	free(context.Context) (int64, error)
	// list reads on, for a moment, in the list of free pages that every step looks
	// pages up in, and reports whether all of it has been read.
	list(context.Context) (done bool, took time.Duration)
	step(ctx context.Context, pages int64) (vacuumTurn, error)
	people() bool
	rest(context.Context, time.Duration) error
}

// vacuumTurn is what one step did.
type vacuumTurn struct {
	pages  int64
	held   time.Duration // the writer
	all    time.Duration // with what it read before
	waited bool          // a writer had to wait for it
}

func releasePages(ctx context.Context, d pageReleaser) (released int64, err error) {
	var pace vacuumPace
	// The list can be thousands of pages all over the file, a minute and more on a
	// slow disk. It is read once, and no step's pause is reckoned from it.
	for listed := false; ; {
		free, err := d.free(ctx)
		if err != nil || free <= 0 {
			return released, err
		}
		if !listed {
			var took time.Duration
			listed, took = d.list(ctx)
			if err := d.rest(ctx, max(vacuumStepPause, took)); err != nil {
				return released, err
			}
			continue
		}
		turn, err := d.step(ctx, min(free, pace.next()))
		if err != nil {
			if ctx.Err() != nil || !IsWriteContention(err) {
				return released, err
			}
			// Others had the writer for too long. That is no reason to end.
			turn = vacuumTurn{held: vacuumHold, all: vacuumHold, waited: true}
		}
		released += turn.pages
		if err := d.rest(ctx, pace.took(turn, d.people())); err != nil {
			return released, err
		}
	}
}

type vacuumRun struct {
	db    *sql.DB
	gate  *writeGate
	ahead vacuumReader
}

func (v *vacuumRun) free(ctx context.Context) (free int64, err error) {
	if err := awaitFreePagesHold(ctx); err != nil {
		return 0, err
	}
	err = v.db.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&free)
	return free - vacuumSlackPages, err
}

func (v *vacuumRun) list(ctx context.Context) (done bool, took time.Duration) {
	began := time.Now()
	return v.ahead.list(ctx, vacuumReadAhead), time.Since(began)
}

func (v *vacuumRun) people() bool { return v.gate.peopleThere(time.Now(), vacuumThere) }

func (v *vacuumRun) rest(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

func (v *vacuumRun) step(ctx context.Context, pages int64) (out vacuumTurn, err error) {
	if err := GiveWay(ctx, v.db, vacuumGiveWay); err != nil {
		return out, err
	}
	began := time.Now()
	pages = v.ahead.read(ctx, pages, vacuumReadAhead)
	read := time.Since(began)
	var turn time.Time
	// In the queue of the writers, behind everybody else. By itself the PRAGMA
	// takes SQLite's lock beside it, and whoever had the turn waited for that.
	price := &chunkPrice{}
	err = RunChunkTx(context.WithValue(ctx, chunkPriceKey{}, price), v.db, func(tx *sql.Tx) (err error) {
		turn = time.Now()
		out.pages, err = vacuumStep(ctx, tx, pages, func() bool {
			out.waited = v.gate.writerWaits()
			return out.waited || time.Since(turn) >= vacuumHold || v.gate.clientBusy()
		})
		return err
	})
	if err != nil {
		return vacuumTurn{}, fmt.Errorf("incremental vacuum: %w", err)
	}
	out.held = time.Since(turn)
	// What the disk has still to do for it counts for the pause in full, and for the
	// size of the next step as RunChunkTx's other chunks count it.
	out.all = read + out.held + price.price
	out.held = ChunkHeld(out.held, price.price, vacuumHold)
	out.waited = out.waited || v.gate.writerWaits()
	return out, nil
}

// vacuumPace lets the disk decide how much space goes back: how many pages a step
// takes, and how long the pause after it is.
type vacuumPace struct{ pages int64 }

func (p *vacuumPace) next() int64 { return max(p.pages, vacuumStepLeast) }

// took sets the next step after turn, and returns the pause before it.
func (p *vacuumPace) took(turn vacuumTurn, people bool) (pause time.Duration) {
	if turn.waited || turn.held > vacuumHoldMost || turn.pages == 0 {
		p.pages = vacuumStepLeast
	} else {
		fits := turn.pages * int64(vacuumHold) / max(int64(turn.held), 1)
		p.pages = min(max(fits, vacuumStepLeast), 2*p.next(), vacuumStepMost)
	}
	switch {
	case turn.held > vacuumSlow:
		return vacuumRest
	case people:
		return max(vacuumStepPause, vacuumBeside*turn.all)
	}
	return max(vacuumStepPause, turn.all)
}

// vacuumStep returns up to step free pages, and fewer when enough says so. It asks after
// every few pages: a statement that has begun can't be stopped, and on a busy disk each
// page can take long.
func vacuumStep(ctx context.Context, tx *sql.Tx, step int64, enough func() bool) (done int64, err error) {
	look := min(max(vacuumLookPages, step/32), vacuumStepLeast)
	for done < step {
		pages := min(look, step-done)
		// incremental_vacuum returns no rows but must be stepped to run;
		// Exec steps it to completion.
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`PRAGMA incremental_vacuum(%d)`, pages)); err != nil {
			return done, err
		}
		if done += pages; enough() {
			break
		}
	}
	return done, nil
}

// vacuumReader reads what the next step needs, so that it finds the pages in memory. The
// step takes the last pages of the file, moves those in use to free places nearer the
// front and corrects the page that points to each. On a cold disk reading is all of the
// time, and nobody has to wait for that. What it cannot find out the step reads itself,
// and is one of the least then.
type vacuumReader struct {
	db    *sql.DB
	trunk int64   // where the list of free pages goes on
	left  int64   // how many of its pages are left, 0 before it is begun
	moved []int64 // the pages in use that the step moves, for the tests
}

func (v *vacuumReader) page(ctx context.Context, n int64) (data []byte, err error) {
	err = v.db.QueryRowContext(ctx, `SELECT data FROM sqlite_dbpage WHERE pgno=?`, n).Scan(&data)
	return data, err
}

func pageNumber(b []byte) int64 { return int64(binary.BigEndian.Uint32(b)) }

// list reads on in the list of free pages for limit, and reports whether it has come
// to its end. SQLite looks a free last page of the file up in it, from its head.
func (v *vacuumReader) list(ctx context.Context, limit time.Duration) (done bool) {
	began := time.Now()
	if v.left == 0 {
		first, err := v.page(ctx, 1)
		if err != nil || len(first) < 100 {
			return true
		}
		v.trunk, v.left = pageNumber(first[32:]), pageNumber(first[36:])
	}
	// The list changes meanwhile. A page that has left it leads nowhere, and the rest
	// is what the steps read themselves.
	for ; v.trunk > 0 && v.left > 0; v.left-- {
		if time.Since(began) > limit {
			return false
		}
		data, err := v.page(ctx, v.trunk)
		if err != nil || len(data) < 4 {
			break
		}
		v.trunk = pageNumber(data)
	}
	return true
}

// read reads ahead for step pages, or for as many as it can in limit, and returns how
// many that is.
func (v *vacuumReader) read(ctx context.Context, step int64, limit time.Duration) (ready int64) {
	unread := min(step, vacuumStepLeast)
	page := func(n int64) ([]byte, error) { return v.page(ctx, n) }
	v.moved = v.moved[:0]
	first, err := page(1)
	if err != nil || len(first) < 100 {
		return unread
	}
	var last int64
	if err := v.db.QueryRowContext(ctx, `PRAGMA page_count`).Scan(&last); err != nil {
		return unread
	}
	// A pointer map page has five bytes for each of the pages behind it: a kind, and
	// the page that points there.
	const kindFree = 2
	began := time.Now()
	size := int64(len(first))
	each := (size - int64(first[20])) / 5
	pending := int64(1<<30)/size + 1 // never used
	var pointers []byte
	var pointersOf int64
	for n := last; n > max(last-step, 2); n-- {
		if read := last - n; read >= vacuumLookPages && time.Since(began) > limit {
			return read
		}
		at := (n-2)/(each+1)*(each+1) + 2
		if at == pending {
			at++
		}
		if n <= at || n == pending {
			continue
		}
		if at != pointersOf {
			if pointers, err = page(at); err != nil {
				return unread
			}
			pointersOf = at
		}
		entry := (n - at - 1) * 5
		if entry+5 > int64(len(pointers)) || pointers[entry] == kindFree {
			continue
		}
		v.moved = append(v.moved, n)
		if _, err := page(n); err != nil {
			return unread
		}
		if parent := pageNumber(pointers[entry+1:]); parent > 0 && parent <= last {
			if _, err := page(parent); err != nil {
				return unread
			}
		}
	}
	return step
}

// compactSecondsPerGB estimates a compaction on an idle machine: measured
// 11 s for 1.05 GB and 133 s for 2.9 GB (VACUUM plus checkpoint), rounded
// up. Writers wait for the VACUUM part, about three quarters of it.
const compactSecondsPerGB = 46

// CompactPlan is what compacting the database would take, for the owner
// to decide before starting it.
type CompactPlan struct {
	// Supported is false on PostgreSQL, which needs no compaction.
	Supported bool `json:"supported"`
	// Incremental means the database already returns free space daily;
	// compacting it again is not offered.
	Incremental bool `json:"incremental"`
	// DatabaseBytes is the file size; ReclaimableBytes its free pages now.
	DatabaseBytes    int64 `json:"databaseBytes"`
	ReclaimableBytes int64 `json:"reclaimableBytes"`
	// NeedBytes must be free on the database's volume. On a separate temp
	// volume, TempNeedBytes is what VACUUM's working copy also requires.
	NeedBytes       int64 `json:"needBytes"`
	DiskFreeBytes   int64 `json:"diskFreeBytes"`
	TempNeedBytes   int64 `json:"tempNeedBytes"`
	TempFreeBytes   int64 `json:"tempFreeBytes"`
	EstimateSeconds int64 `json:"estimateSeconds"`
	// Ready is whether Compact would start; Blocked says why not:
	// "incremental", "disk" or "temp".
	Ready   bool   `json:"ready"`
	Blocked string `json:"blocked,omitempty"`
}

// ErrCompactBlocked is returned by Compact when its plan is not ready.
var ErrCompactBlocked = errors.New("store: database compaction cannot start")
var ErrCompactForeground = errors.New("store: automatic database compaction yielded to a foreground writer")

// PlanCompact reports what Compact would cost on db.
func PlanCompact(ctx context.Context, db *sql.DB) (CompactPlan, error) {
	return planCompact(ctx, db, datafs.Usage, datafs.SameVolumeChecked)
}

func planCompact(ctx context.Context, db *sql.DB, usage func(string) (int64, int64, error), sameVolume func(string, string) (bool, error)) (CompactPlan, error) {
	if db == nil || DialectOf(db) == Postgres {
		return CompactPlan{}, nil
	}
	p := CompactPlan{Supported: true}
	path, err := sqlitePath(ctx, db)
	if err != nil || path == "" {
		return p, err
	}
	var mode, pageSize, pages, free int64
	for q, v := range map[string]*int64{`PRAGMA auto_vacuum`: &mode, `PRAGMA page_size`: &pageSize, `PRAGMA page_count`: &pages, `PRAGMA freelist_count`: &free} {
		if err := db.QueryRowContext(ctx, q).Scan(v); err != nil {
			return p, err
		}
	}
	// The size SQLite holds, not the file's: right after a compaction the
	// file shrinks only once the WAL is checkpointed in full.
	size := pages * pageSize
	p.Incremental = mode == autoVacuumIncremental
	p.DatabaseBytes, p.ReclaimableBytes = size, free*pageSize
	p.EstimateSeconds = max(5, (size*compactSecondsPerGB+(1<<30)-1)>>30)
	diskDir := filepath.Dir(path)
	if _, p.DiskFreeBytes, err = usage(diskDir); err != nil {
		return p, fmt.Errorf("measure SQLite database volume %q: %w", diskDir, err)
	}
	var configuredTemp sql.NullString
	if err := db.QueryRowContext(ctx, `PRAGMA temp_store_directory`).Scan(&configuredTemp); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return p, err
	}
	tempDir, err := compactTempDir(configuredTemp.String)
	if err != nil {
		return p, err
	}
	if _, p.TempFreeBytes, err = usage(tempDir); err != nil {
		return p, fmt.Errorf("measure SQLite temporary volume %q: %w", tempDir, err)
	}
	shared, err := sameVolume(diskDir, tempDir)
	if err != nil {
		return p, fmt.Errorf("compare SQLite database and temporary volumes: %w", err)
	}
	p.checkSpace(shared)
	return p, nil
}

// checkSpace asks for room for what VACUUM writes: a scratch copy and the WAL,
// each the size of the pages in use. Free pages are not copied. They can be
// most of a file that an upgrade has emptied.
func (p *CompactPlan) checkSpace(sharedVolume bool) {
	copyBytes := p.DatabaseBytes - min(p.ReclaimableBytes, p.DatabaseBytes) + 256<<20
	p.NeedBytes, p.TempNeedBytes = copyBytes, copyBytes
	if sharedVolume {
		// The scratch copy and the WAL coexist during the copy-back.
		// Count their needs against one pool of free space.
		p.NeedBytes += p.TempNeedBytes
		p.TempNeedBytes = 0
		p.DiskFreeBytes = min(p.DiskFreeBytes, p.TempFreeBytes)
	}
	switch {
	case p.Incremental:
		p.Blocked = "incremental"
	case p.DiskFreeBytes < p.NeedBytes:
		p.Blocked = "disk"
	case p.TempFreeBytes < p.TempNeedBytes:
		p.Blocked = "temp"
	default:
		p.Ready = true
	}
}

// Compact rewrites the database once with VACUUM, switching it to
// auto_vacuum=INCREMENTAL so daily maintenance returns free space from then
// on. It runs during maintenance or on an owner's request when PlanCompact
// is ready. Readers keep reading the last committed state
// throughout (WAL). This process's writers queue on the write gate while
// the VACUUM runs (not its checkpoint), for up to twice the estimate plus
// a minute; a write still waiting then fails as contention. Measured on the
// 1.05 GB lab copy with 4 readers and 2 writers: VACUUM 15.5 s; reads p99
// 2.6 ms, max 100 ms; all 60 writes succeeded, the longest after 15.5 s.
// Before the gate pause, 6 of 186 writes failed on busy_timeout.
func Compact(ctx context.Context, db *sql.DB) (CompactPlan, error) {
	return compact(ctx, db, false)
}

// CompactWhenIdle permits a foreground writer, such as a sign-in, to
// interrupt the automatic rewrite. A manual compaction keeps its writer turn.
func CompactWhenIdle(ctx context.Context, db *sql.DB) (CompactPlan, error) {
	return compact(ctx, db, true)
}

func compact(ctx context.Context, db *sql.DB, idle bool) (CompactPlan, error) {
	p, err := PlanCompact(ctx, db)
	if err != nil {
		return p, err
	}
	if !p.Ready {
		return p, fmt.Errorf("%w: %s", ErrCompactBlocked, p.Blocked)
	}
	// Writers queue for the estimate twice over plus a minute (a loaded
	// machine ran 6x slower than idle), then fail as before.
	until := time.Now().Add(2*time.Duration(p.EstimateSeconds)*time.Second + time.Minute)
	if err := vacuumIncremental(ctx, db, until, idle); err != nil {
		return p, err
	}
	return PlanCompact(ctx, db)
}

func sqlitePath(ctx context.Context, db *sql.DB) (string, error) {
	var seq int
	var name, path string
	err := db.QueryRowContext(ctx, `PRAGMA database_list`).Scan(&seq, &name, &path)
	return path, err
}

func vacuumIncremental(ctx context.Context, db *sql.DB, until time.Time, idle bool) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	gate := connGate(conn)
	// VACUUM builds its copy in a temp database; on this connection that is
	// RAM (temp_store=MEMORY) unless switched to a file first.
	if _, err := conn.ExecContext(ctx, `PRAGMA temp_store=FILE`); err != nil {
		return err
	}
	// Changing temp_store dropped the TEMP schema, and the commit work's
	// queue tables with it. The checkout has its connection now.
	_ = conn.Raw(func(dc any) error {
		if sc, ok := dc.(*stmtConn); ok && sc.sqliteConn != nil {
			sc.dropSession()
		}
		return nil
	})
	defer func() {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), `PRAGMA temp_store=MEMORY`)
		// Changing temp_store drops TEMP triggers. Reinstall them before
		// this connection serves another caller.
		_ = conn.Raw(func(dc any) error {
			if sc, ok := dc.(*stmtConn); ok && sc.sqliteConn != nil {
				sc.dropSession()
			}
			return nil
		})
	}()
	if _, err := conn.ExecContext(ctx, `PRAGMA auto_vacuum=INCREMENTAL`); err != nil {
		return err
	}
	// SQLite holds its write lock for the whole VACUUM. Holding this
	// process's write gate too makes Ether's own writers queue on it until
	// the VACUUM ends (up to until) instead of failing on busy_timeout.
	vacuumCtx := ctx
	var foreground func()
	if idle {
		cancelCtx, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		vacuumCtx = cancelCtx
		foreground = func() { cancel(ErrCompactForeground) }
	}
	resume := func() {}
	if gate != nil {
		if resume, err = gate.pause(ctx, until, foreground); err != nil {
			return err
		}
	}
	start := time.Now()
	_, err = conn.ExecContext(vacuumCtx, `VACUUM`)
	resume()
	if err != nil {
		if errors.Is(context.Cause(vacuumCtx), ErrCompactForeground) {
			return ErrCompactForeground
		}
		return err
	}
	vacuumed := time.Now()
	// The VACUUM went through the WAL. Copy it back with a PASSIVE
	// checkpoint, which writers do not wait on (TRUNCATE holds them off
	// while it runs: 34 s for 1 GB); the background checkpointer truncates
	// the WAL at its next idle moment.
	_, _, _, err = walCheckpoint(ctx, conn, "PASSIVE")
	storeLog().Info("store: database compacted", "vacuum", vacuumed.Sub(start).Round(time.Millisecond), "checkpoint", time.Since(vacuumed).Round(time.Millisecond), "err", err)
	return err
}
