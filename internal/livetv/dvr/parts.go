package dvr

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/braedonsaunders/ether/internal/store"
)

// Interrupted is a detached file, no longer open for append. It becomes
// partial when its disk is available and the final filename exists.
const Interrupted JobStatus = "interrupted"

// InterruptedParts returns only reservations left by an interrupted
// recording. A legacy job may have failed on a machine without its disk.
func (s *Store) InterruptedParts(ctx context.Context) ([]Recording, error) {
	reason := store.JSONText(store.DialectOf(s.db), "j.data", "reason")
	return s.retentionRows(ctx, `SELECT r.data FROM livetv_dvr_recordings r
 WHERE r.status='interrupted' OR (r.status='failed' AND EXISTS
 (SELECT 1 FROM livetv_dvr_jobs j WHERE j.id=r.job_id AND j.status='failed' AND `+reason+`='cannot open the recording file'))`)
}

// FinishPart serializes the final rename against deletion and other
// finalizers. No job lease is touched. The next part may be recording.
func (s *Store) FinishPart(ctx context.Context, rec Recording, publish func() (int64, error)) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	q := `SELECT id FROM livetv_dvr_recordings WHERE id=? AND path=? AND status=?`
	if store.DialectOf(s.db) == store.Postgres {
		q += " FOR UPDATE"
	}
	var data string
	if err := tx.QueryRowContext(ctx, q, rec.ID, rec.Path, rec.Status).Scan(&data); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	size, err := publish()
	if err != nil {
		return err
	}
	if size == 0 {
		if err := deleteRecording(ctx, tx, rec.ID); err != nil {
			return err
		}
	} else {
		rec.Status, rec.SizeBytes, rec.Capture = JobPartial, size, nil
		rec.Gaps = max(1, rec.Gaps)
		if err := saveRecording(ctx, tx, s.now(), &rec); err != nil {
			return err
		}
	}
	// An old job may have failed solely because the closing server could
	// not open the recording. Never rewrite the job of a later part.
	if err := tx.QueryRowContext(ctx, `SELECT data FROM livetv_dvr_jobs WHERE id=? AND status='failed'`, rec.JobID).Scan(&data); err == nil {
		var j Job
		if err := json.Unmarshal([]byte(data), &j); err != nil {
			return err
		}
		if size > 0 && j.RecordingID == rec.ID && j.Reason == "cannot open the recording file" {
			j.Status, j.Reason = JobPartial, "the server stopped during the recording"
			if err := updateJob(ctx, tx, s.now(), &j, "", ""); err != nil {
				return err
			}
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return tx.Commit()
}
