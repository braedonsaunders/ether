package keep

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"
)

// Attempt records a candidate verdict in encounter order. A resumed
// release may have more than one entry, for example waiting then added.
type Attempt struct {
	ReleaseID string `json:"release_id"`
	Outcome   string `json:"outcome"`
}

// MaxAdds applies to one job for one title, including after a restart.
const MaxAdds = 10

const (
	ReasonAwaitingAdd       = "awaiting-add"
	ReasonAccountUnreadable = "account-unreadable"
	ReasonPicked            = "picked"
	ReasonUnverified        = "health-unverified"
)

// ReasonWaitingForSlot accompanies JobWaiting on a local capacity refusal.
const ReasonWaitingForSlot = "waiting for a free slot"

func encodeAttempts(attempts []Attempt) ([]byte, error) {
	if attempts == nil {
		return []byte("[]"), nil
	}
	return json.Marshal(attempts)
}

func (j Job) active() bool {
	return j.Status == JobQueued || j.Status == JobRunning || j.Status == JobParked
}

const jobColumns = `id,keep_id,title_key,keep_revision,binding_revision,batch,kind,status,outcome,reason,adds,tried,attempts,retry_at,owner_node,lease_until,resume_release,wait_until,waiting_since,revision,created_at,updated_at`

func scanJob(row interface{ Scan(...any) error }) (Job, error) {
	var j Job
	var until, since, created, updated, retry, lease int64
	var attempts string
	err := row.Scan(&j.ID, &j.KeepID, &j.TitleKey, &j.KeepRevision, &j.BindingRevision, &j.Batch, &j.Kind, &j.Status, &j.Outcome, &j.Reason, &j.Adds, &j.Tried, &attempts, &retry, &j.OwnerNode, &lease, &j.ResumeRelease, &until, &since, &j.Revision, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return Job{}, ErrNotFound
	}
	if err != nil {
		return Job{}, err
	}
	if err = json.Unmarshal([]byte(attempts), &j.Attempts); err != nil {
		return Job{}, err
	}
	j.RetryAt, j.LeaseUntil = fromMS(retry), fromMS(lease)
	j.WaitUntil, j.WaitingSince, j.CreatedAt, j.UpdatedAt = fromMS(until), fromMS(since), fromMS(created), fromMS(updated)
	return j, err
}

// AddJob returns the active job for this title, creating one if necessary.
// SupersedeJob is the explicit way to replace active work.
func (s *Store) AddJob(ctx context.Context, j Job) (Job, error) {
	if j.Status == "" {
		j.Status = JobQueued
	}
	var out Job
	err := s.tx(ctx, func(tx *sql.Tx) error {
		k, err := lockKeep(ctx, tx, j.KeepID)
		if err != nil {
			return err
		}
		at, err := s.WithTx(tx).DatabaseTime(ctx)
		if err != nil {
			return err
		}
		if err := validateJob(j, at, 0); err != nil {
			return err
		}
		now := ms(at)
		if j.TitleKey == 0 && k.Scope == ScopeTitle {
			j.TitleKey = k.TitleKey
		}
		if !k.covers(j.TitleKey) {
			return fmt.Errorf("keep: invalid job title")
		}
		out, err = scanJob(tx.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM keep_jobs WHERE keep_id=? AND title_key=? AND status IN ('queued','running','waiting')`, k.ID, j.TitleKey))
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		var revision int64
		err = tx.QueryRowContext(ctx, `INSERT INTO keep_bindings(keep_id,title_key) VALUES(?,?) ON CONFLICT(keep_id,title_key) DO UPDATE SET title_key=excluded.title_key RETURNING revision`, j.KeepID, j.TitleKey).Scan(&revision)
		if err != nil {
			return err
		}
		data, err := encodeAttempts(j.Attempts)
		if err != nil {
			return err
		}
		out, err = scanJob(tx.QueryRowContext(ctx, `INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,batch,kind,status,outcome,reason,adds,tried,attempts,retry_at,owner_node,lease_until,resume_release,wait_until,waiting_since,revision,created_at,updated_at)
VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,1,?,?) RETURNING `+jobColumns,
			j.KeepID, j.TitleKey, k.Revision, revision, j.Batch, j.Kind, j.Status, j.Outcome, j.Reason, j.Adds, j.Tried, string(data), ms(j.RetryAt), j.OwnerNode, ms(j.LeaseUntil), j.ResumeRelease, ms(j.WaitUntil), ms(j.WaitingSince), now, now))
		return err
	})
	return out, err
}

// SupersedeJob cancels exactly the version the caller observed and
// captures current settings and binding revisions for the replacement.
func (s *Store) SupersedeJob(ctx context.Context, old Job, kind JobKind) (Job, error) {
	var out Job
	err := s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := lockKeep(ctx, tx, old.KeepID); err != nil {
			return err
		}
		st := s.WithTx(tx)
		at, err := st.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		if err := changed(tx.ExecContext(ctx, `UPDATE keep_jobs SET status='cancelled',revision=revision+1,owner_node='',lease_until=0,updated_at=?
 WHERE id=? AND keep_id=? AND title_key=? AND revision=? AND status IN ('queued','running','waiting')`, ms(at), old.ID, old.KeepID, old.TitleKey, old.Revision)); err != nil {
			return err
		}
		out, err = st.AddJob(ctx, Job{KeepID: old.KeepID, TitleKey: old.TitleKey, Kind: kind, Batch: old.Batch})
		return err
	})
	return out, err
}

func validateJob(j Job, now time.Time, recordedAdds int) error {
	if j.Status == JobRunning && (j.OwnerNode == "" || ms(j.LeaseUntil) <= ms(now)) {
		return fmt.Errorf("keep: missing owner or valid lease")
	}
	if !j.active() && j.Status != JobDone && j.Status != JobFailed && j.Status != JobCancelled {
		return fmt.Errorf("keep: invalid job status")
	}
	// A late publication can take a job over the dispatch cap. Allow
	// closing it with the exact count already recorded.
	if j.Tried < 0 || j.Adds < 0 || j.Adds > MaxAdds && (j.active() || j.Adds != recordedAdds) {
		return fmt.Errorf("keep: invalid add count")
	}
	for _, a := range j.Attempts {
		if a.ReleaseID == "" || a.Outcome == "" {
			return fmt.Errorf("keep: invalid attempt")
		}
	}
	known := j.Reason == ReasonUnverified || j.Reason == ReasonAwaitingAdd || j.Reason == ReasonAccountUnreadable || j.Reason == ReasonPicked
	slotWait := j.Reason == ReasonWaitingForSlot && j.Outcome == JobWaiting
	if !slices.Contains([]JobKind{JobAdd, JobRetry, JobPutBack}, j.Kind) || !slices.Contains(jobOutcomes, j.Outcome) || j.Reason != "" && !known && !slotWait && !slices.Contains(needNames[1:], j.Reason) {
		return fmt.Errorf("keep: invalid job kind, outcome or reason")
	}
	return nil
}

// Job returns the progress saved for id.
func (s *Store) Job(ctx context.Context, id int64) (Job, error) {
	return scanJob(s.db.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM keep_jobs WHERE id=?`, id))
}

// UpdateJob writes j's progress if j.Revision is still current and returns
// j with its new revision; an older revision gets ErrStale.
func (s *Store) UpdateJob(ctx context.Context, j Job) (Job, error) {
	// The revision predicate below fences this prefix check against both
	// other workers and a spent add published after a lease change.
	current, err := s.Job(ctx, j.ID)
	if errors.Is(err, ErrNotFound) {
		return Job{}, ErrStale
	}
	if err != nil {
		return Job{}, err
	}
	if current.Revision != j.Revision || len(j.Attempts) < len(current.Attempts) || !slices.Equal(current.Attempts, j.Attempts[:len(current.Attempts)]) {
		return Job{}, ErrStale
	}
	at, err := s.DatabaseTime(ctx)
	if err != nil {
		return Job{}, err
	}
	if err := validateJob(j, at, current.Adds); err != nil {
		return Job{}, err
	}
	now := ms(at)
	data, err := encodeAttempts(j.Attempts)
	if err != nil {
		return Job{}, err
	}
	owner := j.OwnerNode
	if j.Status != JobRunning {
		j.OwnerNode = ""
		j.LeaseUntil = time.Time{}
	}
	out, err := scanJob(s.db.QueryRowContext(ctx, `UPDATE keep_jobs SET status=?,outcome=?,reason=?,adds=?,tried=?,attempts=?,retry_at=?,owner_node=?,lease_until=?,resume_release=?,wait_until=?,waiting_since=?,revision=revision+1,updated_at=?
WHERE id=? AND revision=? AND adds<=? AND tried<=? AND status IN ('queued','running','waiting') AND (status<>'running' OR (owner_node=? AND lease_until>?)) RETURNING `+jobColumns,
		j.Status, j.Outcome, j.Reason, j.Adds, j.Tried, string(data), ms(j.RetryAt), j.OwnerNode, ms(j.LeaseUntil), j.ResumeRelease, ms(j.WaitUntil), ms(j.WaitingSince), now, j.ID, j.Revision, j.Adds, j.Tried, owner, now))
	if errors.Is(err, ErrNotFound) {
		return Job{}, ErrStale
	}
	return out, err
}

// Jobs returns a keep's jobs, oldest first.
func (s *Store) Jobs(ctx context.Context, keepID int64) ([]Job, error) {
	return s.jobs(ctx, `SELECT `+jobColumns+` FROM keep_jobs WHERE keep_id=? ORDER BY id`, keepID)
}

const dueJobsSQL = `SELECT ` + jobColumns + ` FROM keep_jobs
WHERE status IN ('queued','waiting') AND retry_at<=? AND (status='queued' OR wait_until<=?)
 AND id>? AND id<=?
ORDER BY id LIMIT ?`

// DueJobs returns runnable jobs oldest first, using the same database
// clock as lease recovery. Both the retry and wait deadlines must pass.
func (s *Store) DueJobs(ctx context.Context, limit int) ([]Job, error) {
	if limit <= 0 {
		return nil, nil
	}
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return nil, err
	}
	return s.jobs(ctx, dueJobsSQL, ms(now), ms(now), 0, int64(math.MaxInt64), limit)
}

// WalkDueJobs fixes the deadline and upper ID for a finite pass. Advancing
// the cursor even on a failed claim prevents older jobs from monopolizing
// the first page. Each page closes its rows before visit runs.
func (s *Store) WalkDueJobs(ctx context.Context, pageSize int, visit func(Job) error) error {
	if pageSize <= 0 {
		return nil
	}
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return err
	}
	var after, last int64
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(id),0) FROM keep_jobs`).Scan(&last); err != nil {
		return err
	}
	for after < last {
		jobs, err := s.jobs(ctx, dueJobsSQL, ms(now), ms(now), after, last, pageSize)
		if err != nil {
			return err
		}
		for _, j := range jobs {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err := visit(j); err != nil {
				return err
			}
			after = j.ID
		}
		if len(jobs) < pageSize {
			break
		}
	}
	return nil
}

// Requeue recovers this node after restart and any expired foreign leases.
func (s *Store) Requeue(ctx context.Context, node string) (int, error) {
	if node == "" {
		return 0, fmt.Errorf("keep: missing node")
	}
	return s.requeue(ctx, node)
}

// RequeueExpired is for ordinary ticks, including while local workers run.
func (s *Store) RequeueExpired(ctx context.Context) (int, error) {
	return s.requeue(ctx, "")
}

func (s *Store) requeue(ctx context.Context, node string) (int, error) {
	at, err := s.DatabaseTime(ctx)
	if err != nil {
		return 0, err
	}
	now := ms(at)
	res, err := s.db.ExecContext(ctx, `UPDATE keep_jobs SET status='queued',owner_node='',lease_until=0,revision=revision+1,updated_at=? WHERE status='running' AND (lease_until<=? OR (owner_node<>'' AND owner_node=?))`, now, now, node)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

func (s *Store) jobs(ctx context.Context, query string, args ...any) ([]Job, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// BatchProgress is a batch's counts: jobs, jobs finished (done, failed or
// cancelled) and adds sent.
func (s *Store) BatchProgress(ctx context.Context, batch string) (Progress, error) {
	var p Progress
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*),
 COALESCE(SUM(CASE WHEN status IN ('done','failed','cancelled') THEN 1 ELSE 0 END),0),
 COALESCE(SUM(adds),0) FROM keep_jobs WHERE batch=?`, batch).Scan(&p.Total, &p.Finished, &p.Adds)
	return p, err
}

// recordAdd is called with the job locked. Even a superseded worker may
// have spent an add. Charge the original job without reviving it.
func recordAdd(ctx context.Context, tx *sql.Tx, j Job, h Hold, at time.Time) error {
	id := h.ReleaseID
	if id == "" {
		id = h.ContentKey
	}
	if !slices.ContainsFunc(j.Attempts, func(a Attempt) bool { return a.ReleaseID == id }) {
		j.Tried++
	}
	data, err := encodeAttempts(append(j.Attempts, Attempt{ReleaseID: id, Outcome: "added"}))
	if err != nil {
		return err
	}
	return changed(tx.ExecContext(ctx, `UPDATE keep_jobs SET adds=adds+1,tried=?,attempts=?,revision=revision+1,updated_at=? WHERE id=?`, j.Tried, string(data), ms(at), j.ID))
}
