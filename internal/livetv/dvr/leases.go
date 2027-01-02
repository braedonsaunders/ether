package dvr

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

var ErrLeaseLost = errors.New("the recording lease ended")

// Lease identifies one attempt, including successive attempts by the same node.
type Lease struct {
	JobID      string
	Holder     string
	Generation string
	SentAt     time.Time
}

// ActiveLease addresses a stop to exactly the attempt holding this job.
func (s *Store) ActiveLease(ctx context.Context, id string) (Lease, error) {
	lease := Lease{JobID: id}
	err := s.db.QueryRowContext(ctx, `SELECT holder,generation FROM livetv_dvr_leases WHERE job_id=? AND until_ms>`+store.ClockMillisSQL(store.DialectOf(s.db)), id).Scan(&lease.Holder, &lease.Generation)
	return lease, err
}

// ClaimLease starts a new attempt. Only an expired lease may be replaced.
func (s *Store) ClaimLease(ctx context.Context, jobID, holder string, duration time.Duration) (Lease, error) {
	sent := s.now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Lease{}, err
	}
	defer tx.Rollback()
	if err := s.lockJobLease(ctx, tx, jobID); err != nil {
		return Lease{}, err
	}
	lease := Lease{JobID: jobID, Holder: holder, Generation: newID(), SentAt: sent}
	now, err := store.ClockMillis(ctx, store.DialectOf(s.db), tx)
	if err != nil {
		return Lease{}, err
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO livetv_dvr_leases(job_id,holder,until_ms,generation) VALUES(?,?,?,?)
ON CONFLICT(job_id) DO UPDATE SET holder=excluded.holder,until_ms=excluded.until_ms,generation=excluded.generation
WHERE livetv_dvr_leases.until_ms<=?`, jobID, holder, now+duration.Milliseconds(), lease.Generation, now)
	if err != nil {
		return Lease{}, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return Lease{}, err
	}
	if n == 0 {
		return Lease{}, ErrLeaseLost
	}
	return lease, tx.Commit()
}

// Serialize acquisitions with edits that can change an unleased job's
// window or status. Otherwise PostgreSQL can check for a lease using a
// snapshot from before a concurrent claim commits.
func (s *Store) lockJobLease(ctx context.Context, tx *sql.Tx, id string) error {
	return store.LockKey(ctx, store.DialectOf(s.db), tx, "livetv-dvr-job:"+id)
}

func (s *Store) ReleaseClaim(ctx context.Context, lease Lease) error {
	return releaseClaim(ctx, s.db, lease)
}

func releaseClaim(ctx context.Context, db execer, lease Lease) error {
	_, err := db.ExecContext(ctx, `DELETE FROM livetv_dvr_leases WHERE job_id=? AND holder=? AND generation=?`,
		lease.JobID, lease.Holder, lease.Generation)
	return err
}

// LeaseTx exposes the writes a recorder can pair with local file operations.
type LeaseTx struct {
	lease   Lease
	tx      *sql.Tx
	ctx     context.Context
	now     time.Time
	dialect store.Dialect
}

// Handoff releases the locked generation and queues the wake in the
// same transaction. A failed notification leaves the lease in place.
func (t LeaseTx) Handoff(notify func(*sql.Tx) error) error {
	if err := releaseClaim(t.ctx, t.tx, t.lease); err != nil {
		return err
	}
	return notify(t.tx)
}

func (t LeaseTx) UpdateJob(j *Job) error {
	return updateJob(t.ctx, t.tx, t.now, j, "", "")
}

func (t LeaseTx) SaveRecording(r *Recording) error {
	return saveRecording(t.ctx, t.tx, t.now, r)
}

func (t LeaseTx) DeleteRecording(id string) error {
	return deleteRecording(t.ctx, t.tx, id)
}

// StorageCleanupLock keeps cleanup separate from shared buffered writes.
const StorageCleanupLock = "livetv-dvr-recording-volume"

// LockRecordingVolume serializes shared flushes and their free-space checks.
func (t LeaseTx) LockRecordingVolume() error {
	return store.LockKey(t.ctx, t.dialect, t.tx, StorageCleanupLock)
}

// CheckRecordingVolume verifies that this transaction still has its session
// before another buffered file operation starts.
func (t LeaseTx) CheckRecordingVolume() error {
	_, err := t.tx.ExecContext(t.ctx, "SELECT 1")
	return err
}

// WithLease holds the job's lock through the mutation. A takeover takes that lock first,
// so it waits for the transaction, including any accompanying local file operation,
// however long the disk takes. The lease row is only read before that and written last:
// whoever renews it meanwhile never waits for a disk.
// Callers must fetch provider data before entering the transaction.
func (s *Store) WithLease(ctx context.Context, lease Lease, renew time.Duration, fn func(LeaseTx) error) error {
	return s.withLease(ctx, lease, renew, false, fn)
}

// RenewOwnedLease renews the exact attempt under the same lock as ClaimLease.
// It can recover an expired lease that nobody took over.
func (s *Store) RenewOwnedLease(ctx context.Context, lease Lease, renew time.Duration, fn func(LeaseTx) error) error {
	return s.withLease(ctx, lease, renew, true, fn)
}

func (s *Store) withLease(ctx context.Context, lease Lease, renew time.Duration, recoverExpired bool, fn func(LeaseTx) error) error {
	if lease.Generation == "" {
		return ErrLeaseLost
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.lockJobLease(ctx, tx, lease.JobID); err != nil {
		return err
	}
	var until int64
	err = tx.QueryRowContext(ctx, `SELECT until_ms FROM livetv_dvr_leases WHERE job_id=? AND holder=? AND generation=?`,
		lease.JobID, lease.Holder, lease.Generation).Scan(&until)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrLeaseLost
	}
	if err != nil {
		return err
	}
	// Sample after locking: a lease may expire while waiting for the row.
	now, err := store.ClockMillis(ctx, store.DialectOf(s.db), tx)
	if err != nil {
		return err
	}
	if until <= now && !recoverExpired {
		return ErrLeaseLost
	}
	if fn != nil {
		if err := fn(LeaseTx{lease: lease, tx: tx, ctx: ctx, now: s.now(), dialect: store.DialectOf(s.db)}); err != nil {
			return err
		}
	}
	if renew > 0 {
		// An end only moves forward: whoever confirmed a later one relies on it.
		if _, err := tx.ExecContext(ctx, `UPDATE livetv_dvr_leases SET until_ms=? WHERE job_id=? AND until_ms<?`,
			now+renew.Milliseconds(), lease.JobID, now+renew.Milliseconds()); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ExtendLeases moves the end of each named attempt that nobody has replaced to span from
// now by the database's clock, never to an earlier one, and names those.
func ExtendLeases(ctx context.Context, db *sql.DB, generations []string, span time.Duration) ([]string, error) {
	if len(generations) == 0 {
		return nil, nil
	}
	latest := "MAX"
	if store.DialectOf(db) == store.Postgres {
		latest = "GREATEST"
	}
	end := latest + "(until_ms," + store.ClockMillisSQL(store.DialectOf(db)) + "+?)"
	args := []any{span.Milliseconds()}
	for _, generation := range generations {
		args = append(args, generation)
	}
	rows, err := db.QueryContext(ctx, `UPDATE livetv_dvr_leases SET until_ms=`+end+` WHERE generation IN (`+store.Placeholders(len(generations))+`) RETURNING generation`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var held []string
	for rows.Next() {
		var generation string
		if err := rows.Scan(&generation); err != nil {
			return nil, err
		}
		held = append(held, generation)
	}
	return held, rows.Err()
}

// RunOut is the attempt at a job whose lease has ended unreleased.
func (s *Store) RunOut(ctx context.Context, id string) (Lease, bool, error) {
	lease := Lease{JobID: id}
	err := s.db.QueryRowContext(ctx, `SELECT holder,generation FROM livetv_dvr_leases WHERE job_id=? AND generation<>'' AND until_ms<=`+store.ClockMillisSQL(store.DialectOf(s.db)), id).Scan(&lease.Holder, &lease.Generation)
	if errors.Is(err, sql.ErrNoRows) {
		return Lease{}, false, nil
	}
	return lease, err == nil, err
}

// HeldElsewhere reports an attempt of another holder that runs, or ran out within lapse.
func (s *Store) HeldElsewhere(ctx context.Context, holder string, lapse time.Duration) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM livetv_dvr_leases WHERE holder<>? AND generation<>'' AND until_ms>`+store.ClockMillisSQL(store.DialectOf(s.db))+`-?`, holder, lapse.Milliseconds()).Scan(&n)
	return n > 0, err
}

// Unfed are the recordings inside their window that have begun and have no input: their
// attempt ran out within lapse and nobody has claimed it, or whoever has it waits for one.
func (s *Store) Unfed(ctx context.Context, now time.Time, lapse time.Duration) ([]Job, error) {
	dialect := store.DialectOf(s.db)
	clock := store.ClockMillisSQL(dialect)
	pre, post := store.JSONInt(dialect, "data", "prePad"), store.JSONInt(dialect, "data", "postPad")
	jobs, err := queryJobRows(ctx, s.db, `SELECT data FROM livetv_dvr_jobs
WHERE status IN ('conflict','recording') AND start_ms<=? AND end_ms+COALESCE(`+post+`,0)/1000000>?
AND start_ms-COALESCE(`+pre+`,0)/1000000<=?
AND EXISTS (SELECT 1 FROM livetv_dvr_leases l WHERE l.job_id=livetv_dvr_jobs.id AND l.generation<>''
AND (l.until_ms<=`+clock+` AND l.until_ms>`+clock+`-? OR l.until_ms>`+clock+` AND livetv_dvr_jobs.status='conflict'))`,
		now.Add(maxPad).UnixMilli(), now.UnixMilli(), now.UnixMilli(), lapse.Milliseconds())
	return slices.DeleteFunc(jobs, func(j Job) bool { return j.RecordingID == "" }), err
}
