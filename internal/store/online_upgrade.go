package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync"
	"weak"
)

// Online upgrades.
//
// Opening a SQLite database with Options.OnlineUpgrade applies, before the
// server listens, only the part of each pending migration whose cost does
// not follow the size of the data: its tables, columns, triggers and views.
// Everything else is deferred and finished while the server runs:
//
//   - A chunked migration (RegisterSQLiteChunks) runs its first chunk, the
//     one that installs its schema, and leaves the backfill to the online
//     work queue: one chunk per background-writer turn, behind every
//     foreground writer. Backfills that do not wait for one another take
//     turns, so a short one is finished long before a long one.
//   - A migration that only creates or drops plain indexes is built on the
//     upgrade-index path, one index per interruptible writer turn.
//   - A migration that follows a deferred one (same component, or a component
//     registered after it) waits for it and is then applied in its place.
//
// A deferred migration is recorded in schema_migrations only when its work
// is complete. The ledger and the cursors in schema_migration_progress are
// the whole durable state: every start rebuilds the same plan from them, and
// an offline Migrate finishes the same work inline. Code that reads what a
// deferred migration builds asks Applied first and, until it says yes, serves
// from the structures the previous release used.
//
// A new migration must keep to this. Work that follows the size of a table
// belongs in chunks after the first, or in an index-only migration. The
// upgrade guardrail test fails a migration that reads or writes rows in
// proportion to the library before the server listens.

type onlineKind uint8

const (
	onlineBackfill onlineKind = iota + 1
	onlineIndexes
	onlineHeld
)

// onlineIndexOp is one statement of an index-only migration, rewritten so
// that running it twice is harmless.
type onlineIndexOp struct {
	name   string
	sql    string
	drop   bool
	strict bool // the original statement fails when already applied
}

type onlineStep struct {
	m     migration
	kind  onlineKind
	ops   []onlineIndexOp
	needs []*onlineStep
	// The fields below are guarded by onlineUpgrade.mu.
	finished bool
	next     int          // first index operation not yet known to be done
	want     *SQLiteIndex // an index the backfill asked for before it continues
	chunks   int
	maxRows  int64
}

type onlineRepair struct {
	m       migration
	after   *onlineStep
	drained bool
	claimed bool
}

type onlineUpgrade struct {
	gate *writeGate
	log  *slog.Logger

	mu      sync.Mutex
	steps   []*onlineStep
	turn    int // the step the next chunk is looked for at
	repairs []*onlineRepair
	working string
}

type onlineIndexKey struct{}

// indexWanted is returned through a chunk when it needs an index that an
// online upgrade builds outside the chunk's transaction.
type indexWanted struct{ index SQLiteIndex }

func (w *indexWanted) Error() string {
	return "store: index " + w.index.Name + " is built outside this migration chunk"
}

const onlineUpgradeWork = "schema upgrade"

func init() {
	RegisterOnlineSource(onlineUpgradeWork, func(ctx context.Context, db *sql.DB) error {
		if p := onlineUpgradeOf(ctx, db); p != nil {
			p.resume(db)
		}
		return nil
	})
}

func migrationName(m migration) string {
	return fmt.Sprintf("%s/%d", m.component, m.version)
}

func onlineUpgradeOf(ctx context.Context, db *sql.DB) *onlineUpgrade {
	gate := gateOfDB(ctx, db)
	if gate == nil {
		return nil
	}
	return gate.online.Load()
}

var (
	onlineCreateIndex = regexp.MustCompile(`(?is)^CREATE\s+INDEX\s+(IF\s+NOT\s+EXISTS\s+)?"?([A-Za-z_][A-Za-z_0-9]*)"?\s+(ON\s.+)$`)
	onlineDropIndex   = regexp.MustCompile(`(?is)^DROP\s+INDEX\s+(IF\s+EXISTS\s+)?"?([A-Za-z_][A-Za-z_0-9]*)"?$`)
)

// sqlStatements splits a migration script at the semicolons outside its
// literals and drops its comments. A trigger body comes apart too: its
// pieces are not index statements, and topLevelStatements joins them again.
func sqlStatements(script string) []string {
	var out []string
	var current strings.Builder
	flush := func() {
		if statement := strings.TrimSpace(current.String()); statement != "" {
			out = append(out, statement)
		}
		current.Reset()
	}
	for _, part := range splitSQL(script) {
		if !part.code {
			if strings.HasPrefix(part.text, "--") || strings.HasPrefix(part.text, "/*") {
				current.WriteByte(' ')
			} else {
				current.WriteString(part.text)
			}
			continue
		}
		text := part.text
		for {
			before, after, found := strings.Cut(text, ";")
			current.WriteString(before)
			if !found {
				break
			}
			flush()
			text = after
		}
	}
	flush()
	return out
}

// onlineIndexOps reads a migration that does nothing but create and drop
// plain indexes. Anything else, a unique index included (writers rely on it
// for conflict handling the moment it is declared), returns nil.
func onlineIndexOps(m migration) []onlineIndexOp {
	if m.sqliteApply != nil || m.sqliteChunk != nil || m.sqliteRepair != nil || len(m.sqliteIndexes) != 0 {
		return nil
	}
	var ops []onlineIndexOp
	seen := map[string]bool{}
	for _, statement := range sqlStatements(m.sqlFor(SQLite)) {
		var op onlineIndexOp
		if match := onlineCreateIndex.FindStringSubmatch(statement); match != nil {
			op = onlineIndexOp{name: match[2], sql: "CREATE INDEX IF NOT EXISTS " + match[2] + " " + match[3], strict: match[1] == ""}
		} else if match := onlineDropIndex.FindStringSubmatch(statement); match != nil {
			op = onlineIndexOp{name: match[2], sql: "DROP INDEX IF EXISTS " + match[2], drop: true, strict: match[1] == ""}
		} else {
			return nil
		}
		// Dropping and creating one name cannot be told apart from a
		// half-finished run by looking at the schema.
		if seen[op.name] {
			return nil
		}
		seen[op.name] = true
		ops = append(ops, op)
	}
	return ops
}

func sqliteIndexExists(ctx context.Context, q queryer, name string) (bool, error) {
	var exists bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM main.sqlite_schema WHERE type='index' AND name=?)`, name).Scan(&exists)
	return exists, err
}

// partlyApplied reports whether an index-only migration's own statements
// would fail because an interrupted online build already ran some of them.
func partlyApplied(ctx context.Context, q queryer, ops []onlineIndexOp) (bool, error) {
	for _, op := range ops {
		if !op.strict {
			continue
		}
		exists, err := sqliteIndexExists(ctx, q, op.name)
		if err != nil {
			return false, err
		}
		if exists != op.drop {
			return true, nil
		}
	}
	return false, nil
}

// applySQLiteMigration runs one unchunked migration in tx and records it.
func applySQLiteMigration(ctx context.Context, tx *sql.Tx, m migration) error {
	var err error
	if m.sqliteApply != nil {
		// sqliteApply is SQLite-only. PostgreSQL goes through migratePostgres.
		err = m.sqliteApply(ctx, tx)
	} else {
		ops := onlineIndexOps(m)
		resumed := false
		if ops != nil {
			if resumed, err = partlyApplied(ctx, tx, ops); err != nil {
				return err
			}
		}
		if resumed {
			for _, op := range ops {
				if _, err = tx.ExecContext(ctx, op.sql); err != nil {
					break
				}
			}
		} else {
			_, err = tx.ExecContext(ctx, m.sqlFor(SQLite))
		}
	}
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(component, version) VALUES (?, ?)`,
		m.component, m.version); err != nil {
		return err
	}
	WorkProgress(ctx, "statistics", 0, 0)
	if err := analyseNewIndexes(ctx, tx); err != nil {
		return fmt.Errorf("statistics: %w", err)
	}
	return nil
}

func migrationApplied(ctx context.Context, q queryer, m migration) (bool, error) {
	var applied bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE component=? AND version=?)`,
		m.component, m.version).Scan(&applied)
	return applied, err
}

// dependencyClosure is component and everything it was registered after.
func dependencyClosure(component string) map[string]bool {
	regMu.Lock()
	defer regMu.Unlock()
	seen := map[string]bool{component: true}
	stack := []string{component}
	for len(stack) != 0 {
		current := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for dependency := range dependencies[current] {
			if !seen[dependency] {
				seen[dependency] = true
				stack = append(stack, dependency)
			}
		}
	}
	return seen
}

func mentionsIdentifier(text, name string) bool {
	for from := 0; ; {
		at := strings.Index(text[from:], name)
		if at < 0 {
			return false
		}
		start, end := from+at, from+at+len(name)
		if (start == 0 || !isIdentByte(text[start-1])) && (end == len(text) || !isIdentByte(text[end])) {
			return true
		}
		from = end
	}
}

// namedLater reports whether the script of a later migration names an index
// that ops create or drop.
func namedLater(ops []onlineIndexOp, later []migration) bool {
	for _, follower := range later {
		script := follower.sqlFor(SQLite)
		for _, op := range ops {
			if mentionsIdentifier(script, op.name) {
				return true
			}
		}
	}
	return false
}

// admit decides, while the database opens, whether m is finished after the
// server listens. later holds the pending migrations that follow it. It
// reports true when the caller has nothing more to do for m now.
func (p *onlineUpgrade) admit(ctx context.Context, db *sql.DB, m migration, later []migration) (bool, error) {
	closure := dependencyClosure(m.component)
	var needs []*onlineStep
	blocked := false
	for _, s := range p.steps {
		if closure[s.m.component] {
			needs = append(needs, s)
			blocked = blocked || s.kind != onlineIndexes
		}
	}
	step := &onlineStep{m: m, needs: needs}
	switch ops := onlineIndexOps(m); {
	case m.sqliteChunk != nil:
		if _, err := db.ExecContext(ctx, createMigrationProgress); err != nil {
			return false, err
		}
		if !blocked {
			// The first chunk installs the migration's schema. It runs
			// now, exactly once: a cursor shows it already did.
			var cursor string
			err := db.QueryRowContext(ctx, `SELECT cursor FROM schema_migration_progress WHERE component=? AND version=?`,
				m.component, m.version).Scan(&cursor)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return false, err
			}
			if cursor == "" {
				done, err := migrateSQLiteChunk(context.WithValue(ctx, onlineIndexKey{}, true), db, m)
				var want *indexWanted
				if err != nil && !errors.As(err, &want) {
					return false, err
				}
				if done {
					return true, nil
				}
			}
		}
		step.kind = onlineBackfill
	case ops != nil:
		// A later migration that names one of these indexes was written to
		// run after them. Keep the order by applying this one now; the
		// guardrail test fails it if the table holds rows.
		if !blocked && namedLater(ops, later) {
			return false, nil
		}
		step.kind, step.ops = onlineIndexes, ops
	case blocked:
		step.kind = onlineHeld
	default:
		return false, nil
	}
	// The row marks the migration as begun, so a restart continues this
	// upgrade instead of taking a new snapshot for it.
	if _, err := db.ExecContext(ctx, createMigrationProgress); err != nil {
		return false, err
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO schema_migration_progress(component,version,cursor) VALUES(?,?,'')
		ON CONFLICT(component,version) DO NOTHING`, m.component, m.version); err != nil {
		return false, err
	}
	p.steps = append(p.steps, step)
	return true, nil
}

// stepFor returns the unfinished step that still has to apply m, if any.
func (p *onlineUpgrade) stepFor(m migration) *onlineStep {
	for _, s := range p.steps {
		if s.m.component == m.component && s.m.version == m.version {
			return s
		}
	}
	return nil
}

func (s *onlineStep) ready() bool {
	for _, need := range s.needs {
		if !need.finished {
			return false
		}
	}
	return true
}

// runnable is the next backfill or held migration that can make progress
// now. A step waits for the earlier steps it was registered after (needs).
// The others take turns, a chunk each: a backfill of a few chunks is not kept
// waiting for one of thousands, and what reads around it until it is recorded
// (Applied) does so for minutes rather than for the whole upgrade.
func (p *onlineUpgrade) runnable() *onlineStep {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.gate.snapshotFenced() {
		return nil
	}
	for i := range p.steps {
		s := p.steps[(p.turn+i)%len(p.steps)]
		if !s.finished && s.kind != onlineIndexes && s.want == nil && s.ready() {
			return s
		}
	}
	return nil
}

// begin names s as the step being worked on and gives the next turn to the
// step after it.
func (p *onlineUpgrade) begin(s *onlineStep) string {
	name := migrationName(s.m)
	p.mu.Lock()
	p.working = name
	p.turn = slices.Index(p.steps, s) + 1
	p.mu.Unlock()
	return name
}

func (p *onlineUpgrade) finish(s *onlineStep) {
	p.mu.Lock()
	already := s.finished
	s.finished, s.want = true, nil
	left := 0
	for _, other := range p.steps {
		if !other.finished {
			left++
		}
	}
	p.mu.Unlock()
	if already {
		return
	}
	p.log.Info("store: finished an upgrade step in the background", "migration", migrationName(s.m), "remaining", left)
}

func (p *onlineUpgrade) setWorking(name string) {
	p.mu.Lock()
	p.working = name
	p.mu.Unlock()
}

// resume queues the sequencer when a backfill, a held migration or a repair
// can run. It never blocks and never runs the work itself.
func (p *onlineUpgrade) resume(db *sql.DB) {
	if p.runnable() != nil || p.repair() != nil {
		SubmitOnlineWork(db, onlineUpgradeWork, p.advance)
	}
}

// advance is the upgrade's unit of online work: one chunk of one backfill,
// one held migration or one repair batch per background-writer turn. It
// reports done when nothing can run now; whoever unblocks the next step
// (the index builder, the snapshot copy) queues it again, so it never spins.
func (p *onlineUpgrade) advance(ctx context.Context, tx *sql.Tx) (bool, error) {
	for {
		s := p.runnable()
		if s == nil {
			p.setWorking("")
			return p.drainRepair(ctx, tx)
		}
		// A step is finished only once its receipt is committed, which this
		// transaction can see and the previous one could not promise.
		applied, err := migrationApplied(ctx, tx, s.m)
		if err != nil {
			return false, err
		}
		if applied {
			p.finish(s)
			continue
		}
		name := p.begin(s)
		if s.kind == onlineHeld {
			if err := applySQLiteMigration(ctx, tx, s.m); err != nil {
				return false, fmt.Errorf("migration %s: %w", name, err)
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM schema_migration_progress WHERE component=? AND version=?`,
				s.m.component, s.m.version); err != nil {
				return false, err
			}
			return false, nil
		}
		if err := p.chunk(ctx, tx, s); err != nil {
			return false, fmt.Errorf("migration %s: %w", name, err)
		}
		return false, nil
	}
}

// chunk runs one chunk of a backfill inside the caller's transaction and
// counts the rows it changed. A chunk that asks for an index is undone and
// parked until the index builder has built it.
func (p *onlineUpgrade) chunk(ctx context.Context, tx *sql.Tx, s *onlineStep) error {
	var before, after int64
	if err := tx.QueryRowContext(ctx, `SELECT total_changes()`).Scan(&before); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `SAVEPOINT online_chunk`); err != nil {
		return err
	}
	_, err := migrateSQLiteChunkTx(context.WithValue(ctx, onlineIndexKey{}, true), tx, s.m, true)
	var want *indexWanted
	if errors.As(err, &want) {
		if _, err := tx.ExecContext(ctx, `ROLLBACK TO online_chunk`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `RELEASE online_chunk`); err != nil {
			return err
		}
		p.mu.Lock()
		index := want.index
		s.want = &index
		p.mu.Unlock()
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `RELEASE online_chunk`); err != nil {
		return err
	}
	if err := tx.QueryRowContext(ctx, `SELECT total_changes()`).Scan(&after); err != nil {
		return err
	}
	p.mu.Lock()
	s.chunks++
	s.maxRows = max(s.maxRows, after-before)
	p.mu.Unlock()
	return nil
}

// repair is the first repair queue that can be drained now.
func (p *onlineUpgrade) repair() *onlineRepair {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.gate.snapshotFenced() {
		return nil
	}
	for _, r := range p.repairs {
		if !r.drained && (r.after == nil || r.after.finished) {
			return r
		}
	}
	return nil
}

func (p *onlineUpgrade) drainRepair(ctx context.Context, tx *sql.Tx) (bool, error) {
	for {
		r := p.repair()
		if r == nil {
			return true, nil
		}
		var pending bool
		if err := tx.QueryRowContext(ctx, r.m.sqliteRepair.pendingSQL).Scan(&pending); err != nil {
			return false, fmt.Errorf("migration %s repair: %w", migrationName(r.m), err)
		}
		// The probe is the truth. A batch that reported the queue drained
		// while the probe still finds work must not turn into a busy loop.
		if !pending || r.claimed {
			p.mu.Lock()
			r.drained = true
			p.mu.Unlock()
			if pending {
				p.log.Warn("store: a repair reported its queue drained with work left; it runs again at the next start",
					"migration", migrationName(r.m))
			}
			continue
		}
		p.setWorking(migrationName(r.m))
		done, err := r.m.sqliteRepair.batch(ctx, tx)
		if err != nil {
			return false, fmt.Errorf("migration %s repair: %w", migrationName(r.m), err)
		}
		p.mu.Lock()
		r.claimed = done
		p.mu.Unlock()
		return false, nil
	}
}

// yieldingWrite runs one long statement as a background writer that a queued
// foreground writer interrupts. The interrupted statement rolls back whole.
func yieldingWrite(ctx context.Context, db *sql.DB, write func(context.Context) error) error {
	release, err := BackgroundWrite(ctx, db)
	if err != nil {
		return err
	}
	defer release()
	build, cancel := context.WithCancelCause(WithSQLiteBackgroundWriter(ctx))
	defer cancel(nil)
	build = context.WithValue(build, sqliteYieldIndexKey{}, cancel)
	if err := write(build); err != nil {
		if cause := context.Cause(build); cause != nil {
			return cause
		}
		return err
	}
	return nil
}

// nextIndex is the next piece of index work: an index a backfill is waiting
// for, or the first index-only migration whose prerequisites are finished.
func (p *onlineUpgrade) nextIndex() (*onlineStep, *SQLiteIndex) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.gate.snapshotFenced() {
		return nil, nil
	}
	for _, s := range p.steps {
		if !s.finished && s.want != nil {
			return s, s.want
		}
	}
	for _, s := range p.steps {
		if !s.finished && s.kind == onlineIndexes && s.ready() {
			return s, nil
		}
	}
	return nil, nil
}

// OnlineIndexPending reports whether db's upgrade has an index it could
// build now.
func OnlineIndexPending(ctx context.Context, db *sql.DB) bool {
	p := onlineUpgradeOf(ctx, db)
	if p == nil {
		return false
	}
	s, _ := p.nextIndex()
	return s != nil
}

// BuildOnlineIndexes builds the indexes db's upgrade is ready for, each in
// its own writer turn together with its statistics. A queued foreground
// writer interrupts the index being built, which returns ErrWriteGateBusy;
// indexes already committed stay. It returns nil when no index is ready,
// including when the rest wait for a backfill.
func BuildOnlineIndexes(ctx context.Context, db *sql.DB) error {
	p := onlineUpgradeOf(ctx, db)
	if p == nil {
		return nil
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		s, wanted := p.nextIndex()
		if s == nil {
			return nil
		}
		p.setWorking(migrationName(s.m))
		if wanted != nil {
			exists, err := sqliteIndexExists(ctx, db, wanted.Name)
			if err != nil {
				return err
			}
			if !exists {
				if err := buildDeferredSQLiteIndex(ctx, db, *wanted); err != nil {
					return err
				}
			}
			p.mu.Lock()
			s.want = nil
			p.mu.Unlock()
			p.resume(db)
			continue
		}
		p.mu.Lock()
		next := s.next
		p.mu.Unlock()
		if next < len(s.ops) {
			op := s.ops[next]
			exists, err := sqliteIndexExists(ctx, db, op.name)
			if err != nil {
				return err
			}
			switch {
			case exists && op.drop:
				// Dropping an index frees every page it holds.
				err = yieldingWrite(ctx, db, func(build context.Context) error {
					_, err := db.ExecContext(build, op.sql)
					return err
				})
			case !exists && !op.drop:
				err = buildDeferredSQLiteIndex(ctx, db, SQLiteIndex{Name: op.name, DDL: op.sql})
			}
			if err != nil {
				return fmt.Errorf("migration %s: %w", migrationName(s.m), err)
			}
			p.mu.Lock()
			s.next = next + 1
			p.mu.Unlock()
			continue
		}
		err := RunBackgroundTx(ctx, db, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(component,version) VALUES(?,?)
				ON CONFLICT(component,version) DO NOTHING`, s.m.component, s.m.version); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `DELETE FROM schema_migration_progress WHERE component=? AND version=?`,
				s.m.component, s.m.version)
			return err
		})
		if err != nil {
			return err
		}
		p.finish(s)
		p.resume(db)
	}
}

// buildsIndex reports whether the unfinished part of the upgrade creates
// the index name.
func (p *onlineUpgrade) buildsIndex(name string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, s := range p.steps {
		if s.finished {
			continue
		}
		if s.want != nil && s.want.Name == name {
			return true
		}
		for _, op := range s.ops {
			if !op.drop && op.name == name {
				return true
			}
		}
	}
	return false
}

// BuildSQLiteMigrationIndex is how a chunked migration creates an index on
// a table that already holds rows. Offline it runs the DDL in the chunk's
// transaction. In an online upgrade the chunk is undone and runs again once
// the index exists, because the build must be one interruptible writer turn
// of its own; the chunk must therefore ask before it writes anything it
// cannot repeat, and never in its first chunk. Return the error unchanged.
func BuildSQLiteMigrationIndex(ctx context.Context, tx *sql.Tx, index SQLiteIndex) error {
	exists, err := sqliteIndexExists(ctx, tx, index.Name)
	if err != nil || exists {
		return err
	}
	if ctx.Value(onlineIndexKey{}) != nil {
		return &indexWanted{index: index}
	}
	_, err = tx.ExecContext(ctx, index.DDL)
	return err
}

// OnlineUpgradeStatus describes the part of an upgrade that finishes after
// the server listens.
type OnlineUpgradeStatus struct {
	// Steps is how many migrations this start deferred; Done how many of
	// them are complete.
	Steps, Done int
	// Working names the migration being worked on, "" between steps.
	Working string
	// Snapshot is set while the copy of the database from before the upgrade
	// is still being written. Backfills wait for it.
	Snapshot bool
}

// Pending reports whether background upgrade work remains.
func (s OnlineUpgradeStatus) Pending() bool { return s.Snapshot || s.Done < s.Steps }

// OnlineUpgrade reports the progress of db's online upgrade. The zero value
// means nothing was deferred, as on PostgreSQL, whose deferred work is
// reported by RunDeferredPostgresIndexes.
func OnlineUpgrade(ctx context.Context, db *sql.DB) OnlineUpgradeStatus {
	gate := gateOfDB(ctx, db)
	if gate == nil {
		return OnlineUpgradeStatus{}
	}
	status := OnlineUpgradeStatus{Snapshot: gate.snapshotFenced()}
	p := gate.online.Load()
	if p == nil {
		return status
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	status.Steps, status.Working = len(p.steps), p.working
	for _, s := range p.steps {
		if s.finished {
			status.Done++
		}
	}
	for _, r := range p.repairs {
		status.Steps++
		if r.drained {
			status.Done++
		}
	}
	return status
}

// OnlineBackfill is what one deferred backfill did since the database opened.
type OnlineBackfill struct {
	Migration string
	// Chunks is how many chunks committed; MaxRows the most rows one of
	// them changed, the bound on how long a chunk holds the writer.
	Chunks   int
	MaxRows  int64
	Finished bool
}

// OnlineBackfills lists the backfills of db's online upgrade in plan order.
func OnlineBackfills(ctx context.Context, db *sql.DB) []OnlineBackfill {
	p := onlineUpgradeOf(ctx, db)
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []OnlineBackfill
	for _, s := range p.steps {
		if s.kind == onlineBackfill {
			out = append(out, OnlineBackfill{Migration: migrationName(s.m), Chunks: s.chunks, MaxRows: s.maxRows, Finished: s.finished})
		}
	}
	return out
}

// FinishOnlineUpgrade completes everything db's online upgrade deferred, in
// the caller: the snapshot copy, every backfill and every index. Tests and
// offline tools use it. A server never does; its own loops do the same work
// between requests.
func FinishOnlineUpgrade(ctx context.Context, db *sql.DB) error {
	for {
		if err := FinishUpgradeSnapshot(ctx, db); err != nil {
			return err
		}
		p := onlineUpgradeOf(ctx, db)
		if p == nil {
			return nil
		}
		p.resume(db)
		if err := DrainOnlineWork(ctx, db); err != nil {
			return err
		}
		if err := BuildOnlineIndexes(ctx, db); err != nil {
			return err
		}
		if p.runnable() == nil && p.repair() == nil {
			if s, _ := p.nextIndex(); s == nil {
				if status := OnlineUpgrade(ctx, db); status.Pending() {
					return fmt.Errorf("store: online upgrade cannot make progress with %d of %d steps done", status.Done, status.Steps)
				}
				return nil
			}
		}
	}
}

type appliedKey struct {
	db        weak.Pointer[sql.DB]
	component string
	version   int
}

var appliedCache sync.Map // appliedKey -> struct{}

// Applied reports whether db has recorded the migration. An online upgrade
// records a deferred migration when its background work is complete, so a
// reader of what the migration builds asks here before relying on it. Yes is
// remembered; no costs one primary-key probe.
func Applied(ctx context.Context, db *sql.DB, component string, version int) (bool, error) {
	key := appliedKey{weak.Make(db), component, version}
	if _, ok := appliedCache.Load(key); ok {
		return true, nil
	}
	var applied bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE component=? AND version=?)`,
		component, version).Scan(&applied)
	if err != nil || !applied {
		return false, err
	}
	appliedCache.Store(key, struct{}{})
	return true, nil
}

var missingIndexError = regexp.MustCompile(`no such index: "?([A-Za-z_][A-Za-z_0-9]*)`)

// withoutPendingHint removes an INDEXED BY that names an index the running
// upgrade has not built yet. The hint only chooses a plan, so the statement
// returns the same rows without it. Any other missing index stays an error.
func (g *writeGate) withoutPendingHint(query string, err error) (string, bool) {
	if g == nil || err == nil {
		return "", false
	}
	p := g.online.Load()
	if p == nil {
		return "", false
	}
	match := missingIndexError.FindStringSubmatch(err.Error())
	if match == nil || !p.buildsIndex(match[1]) {
		return "", false
	}
	hint, compileErr := regexp.Compile(`(?i)\s+INDEXED\s+BY\s+"?` + regexp.QuoteMeta(match[1]) + `"?([^A-Za-z_0-9"]|$)`)
	if compileErr != nil {
		return "", false
	}
	stripped := hint.ReplaceAllString(query, " $1")
	return stripped, stripped != query
}
