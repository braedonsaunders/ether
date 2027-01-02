package livetv

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"

	"github.com/braedonsaunders/ether/internal/livetv/dvr"
)

// A shared volume still resumes in place. If the former writer's file
// is elsewhere, even a reservation with no checkpoint may own media.
func (d *dvrRuntime) separateDisk(rec dvr.Recording) bool {
	if rec.ID == "" || rec.Writer == "" || rec.Writer == d.s.o.Node || !d.settings().PeerFiles {
		return false
	}
	return !d.s.MatchesRecordingFile(rec)
}

func interruptPart(tx dvr.LeaseTx, rec dvr.Recording) error {
	rec.Status = dvr.Interrupted
	rec.Gaps++
	return tx.SaveRecording(&rec)
}

// The window ended on a peer without the file. Release the job and
// leave the bytes and checkpoint for the server with the disk.
func (r *dvrRecorder) leavePart(ctx context.Context, rec dvr.Recording) {
	err := r.d.store.WithLease(ctx, r.lease, 0, func(tx dvr.LeaseTx) error {
		if err := interruptPart(tx, rec); err != nil {
			return err
		}
		r.job.Status, r.job.Reason = dvr.JobPartial, "the server stopped during the recording"
		return tx.UpdateJob(&r.job)
	})
	if err != nil {
		r.d.s.logger().Warn("dvr cannot close interrupted recording", "dvrJob", r.job.ID, "error", err)
	}
}

// Use the ordinary startup and storage pass. Only files detached by a
// fenced transaction qualify, never the file the current lease can append.
func (d *dvrRuntime) finishParts(ctx context.Context) error {
	set := d.settings()
	if !set.PeerFiles {
		return nil
	}
	parts, err := d.store.InterruptedParts(ctx)
	if err != nil {
		return err
	}
	var failures error
	for _, rec := range parts {
		if rec.Writer != d.s.o.Node && (rec.Writer != "" || !d.s.HasRecordingFile(rec)) {
			continue
		}
		err := d.store.FinishPart(ctx, rec, func() (int64, error) {
			root, err := os.OpenRoot(set.Dir)
			if err != nil {
				return 0, err
			}
			defer root.Close()
			rel, err := filepath.Rel(set.Dir, rec.Path)
			if err != nil || !filepath.IsLocal(rel) {
				return 0, os.ErrPermission
			}
			// A previous rename may have outlived the database transaction.
			size, err := checkedDVRFinalSize(root, rel, rec)
			if err != nil || size > 0 {
				return size, err
			}
			if size == 0 {
				return 0, errDVRMediaUnavailable
			}
			tmp := rel + dvrPartialSuffix
			size, err = checkedDVRFileSize(root, tmp, rec)
			if err != nil {
				return 0, err
			}
			if size < 0 {
				return 0, errDVRMediaUnavailable
			}
			if size == 0 {
				return 0, root.Remove(tmp)
			}
			// Do not publish an HLS initialization block as an episode.
			if rec.SizeBytes == 0 && rec.MediaPrefix != nil && size <= int64(rec.MediaPrefix.Size) {
				return 0, errDVRMediaUnavailable
			}
			return size, root.Rename(tmp, rel)
		})
		if err == nil {
			d.recordingsChanged()
		} else {
			failures = errors.Join(failures, err)
		}
	}
	return failures
}

// This is a display state only. Expired jobs still have to be found by
// DueJobs and resumed under a fresh lease.
func (d *dvrRuntime) displayStatus(ctx context.Context, id string, status dvr.JobStatus) dvr.JobStatus {
	if status == dvr.JobRecording && d.settings().PeerFiles {
		lease, err := d.store.ActiveLease(ctx, id)
		if errors.Is(err, sql.ErrNoRows) || err == nil && lease.Holder != d.holder && d.s.o.RecorderGone != nil && d.s.o.RecorderGone(ViewerRoute("recorder", lease.Holder)) {
			return dvr.Interrupted
		}
	}
	return status
}
