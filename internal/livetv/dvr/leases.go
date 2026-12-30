package dvr

import (
	"context"
	"database/sql"
	"errors"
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
	_, err := s.db.ExecContext(ctx, `DELETE FROM livetv_dvr_leases WHERE job_id=? AND holder=? AND generation=?`,
		lease.JobID, lease.Holder, lease.Generation)
	return err
}

// LeaseTx exposes the writes a recorder can pair with local file operations.
type LeaseTx struct {
	tx      *sql.Tx
	ctx     context.Context
	now     time.Time
	dialect store.Dialect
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

// WithLease holds the lease row's write lock through the mutation. A takeover
// waits for the transaction, including any accompanying local file operation.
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
	q := `UPDATE livetv_dvr_leases SET until_ms=until_ms
WHERE job_id=? AND holder=? AND generation=? RETURNING until_ms`
	if store.DialectOf(s.db) == store.Postgres {
		q = `SELECT until_ms FROM livetv_dvr_leases WHERE job_id=? AND holder=? AND generation=? FOR UPDATE`
	}
	err = tx.QueryRowContext(ctx, q, lease.JobID, lease.Holder, lease.Generation).Scan(&until)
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
	if renew > 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE livetv_dvr_leases SET until_ms=? WHERE job_id=?`,
			now+renew.Milliseconds(), lease.JobID); err != nil {
			return err
		}
	}
	if fn != nil {
		if err := fn(LeaseTx{tx: tx, ctx: ctx, now: s.now(), dialect: store.DialectOf(s.db)}); err != nil {
			return err
		}
	}
	return tx.Commit()
}
