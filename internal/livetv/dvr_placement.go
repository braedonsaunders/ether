package livetv

import (
	"context"
	"database/sql"
	"os"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
)

func (s *Service) RecorderTag() string {
	if s.recorder == nil {
		return ""
	}
	return ViewerRoute("recorder", s.recorder.holder)
}

func (s *Service) WakeRecorder() {
	if s.recorder != nil {
		s.recorder.Wake()
	}
}

const recorderPreference = 2 * time.Second

// RecorderPreference limits which peers can improve on a local start.
type RecorderPreference uint8

const (
	PreferRecorderCard     RecorderPreference = iota // existing inputs first, then where the next viewer goes
	RequireRecorderInput                             // same channel or its sole provider line
	RequireRecorderChannel                           // moving a partial requires the exact channel
)

type recorderDelay struct {
	until time.Time
	retry time.Duration // zero for the initial placement preference
}

// Give the preferred recorder one chance at the first claim, including
// Record Now. A wake starts its scheduler immediately. The deadline only
// bounds fallback here and repeated wakes cannot extend it.
func (d *dvrRuntime) giveRecorderTime(ctx context.Context, job dvr.Job, now time.Time) time.Duration {
	if d.s.o.RecordingTarget == nil || d.s.o.WakeRecording == nil {
		return 0
	}
	d.mu.Lock()
	if !job.Status.Pending() {
		// A peer may have started and then drained during our delay.
		delete(d.deferred, job.ID)
		d.mu.Unlock()
		return 0
	}
	delay, deferred := d.deferred[job.ID]
	d.mu.Unlock()
	if deferred {
		return delay.until.Sub(now)
	}
	start, end := job.Window()
	if !end.After(now) {
		return 0
	}
	target := d.s.o.RecordingTarget(ctx, job.Programme.ChannelID, PreferRecorderCard)
	if target == "" || d.s.o.WakeRecording(ctx, target, nil) != nil {
		return 0
	}
	until := now.Add(min(recorderPreference, end.Sub(now)))
	if now.Before(start) && start.Before(until) {
		until = start
	}
	d.mu.Lock()
	d.deferUntilLocked(job.ID, until, 0)
	d.mu.Unlock()
	return until.Sub(now)
}

func (d *dvrRuntime) deferUntilLocked(id string, until time.Time, retry time.Duration) {
	if d.deferred == nil {
		d.deferred = map[string]recorderDelay{}
	}
	d.deferred[id] = recorderDelay{until: until, retry: retry}
}

// A first tune can join a peer immediately. Once the file has media,
// give the original recorder time to recover on its own volume first.
func (r *dvrRecorder) tryHandoff(ctx context.Context, file *os.File, rec dvr.Recording, prog dvrProgress, blockedSince time.Time) error {
	o := &r.d.s.o
	if o.RecordingTarget == nil || o.WakeRecording == nil || r.databaseAway() {
		return nil
	}
	preference := RequireRecorderInput
	if prog.bytes > 0 {
		if o.Now().Sub(blockedSince) < 10*time.Second {
			return nil
		}
		preference = RequireRecorderChannel
	}
	target := o.RecordingTarget(ctx, r.job.Programme.ChannelID, preference)
	if target == "" {
		return nil
	}

	// The new holder checks the file size as soon as it sees the wake.
	// Flush shared storage before publishing a checkpoint. Keep the file
	// open so a refused wake can resume locally on the same descriptor.
	if prog.bytes > 0 {
		if err := file.Sync(); err != nil {
			r.d.s.logger().Warn("dvr handoff sync failed", "dvrJob", r.job.ID, "error", err)
			return nil
		}
	}
	// PostgreSQL delivers the wake only once the checkpoint, reason and
	// release are visible together. A rejected wake rolls everything back.
	var refused bool
	if r.hold != nil { // the release is ours: no round takes it for a loss
		r.hold.job.leaving.Store(true)
		defer func() {
			if !r.handedOff {
				r.hold.job.leaving.Store(false)
			}
		}()
	}
	err := dvrDatabaseAttempt(ctx, func(ctx context.Context) error {
		return r.d.store.WithLease(ctx, r.lease, 0, func(tx dvr.LeaseTx) error {
			if err := saveDVRProgress(tx, &rec, prog); err != nil {
				return err
			}
			job := r.job
			job.Status, job.Reason = dvr.JobConflict, noTunerAvailable
			if err := tx.UpdateJob(&job); err != nil {
				return err
			}
			return tx.Handoff(func(t *sql.Tx) error {
				err := o.WakeRecording(ctx, target, t)
				refused = err != nil
				return err
			})
		})
	})
	if refused {
		return nil
	}
	if err != nil {
		return r.interruptDatabase(err)
	}
	r.handedOff = true
	return nil
}

// RecordingRoute looks up the claim itself. A heartbeat cannot tell a
// viewer who won a lease in the same second. Until then a due recording
// gets first use of a sole line, without naming any prospective worker.
func (s *Service) RecordingRoute(ctx context.Context, id string) (owner string, reserved bool) {
	if s.recorder == nil {
		return "", false
	}
	now := s.o.Now()
	// A conflict alone reserves nothing. Even a successful first
	// tune has status conflict while its holder is opening the input.
	rows, err := s.recorder.store.StartingChannels(ctx, now.Add(-5*time.Second), now.Add(dvrStartEarly))
	if err != nil || len(rows) == 0 {
		return "", false
	}
	account := s.SingleLineHint(ctx, id)
	for _, row := range rows {
		if row.Channel == id && row.Holder != "" {
			return ViewerRoute("recorder", row.Holder), account != ""
		}
		if account != "" && (row.Channel == id || s.SingleLineHint(ctx, row.Channel) == account) {
			reserved = true
		}
	}
	return "", reserved
}

// A viewer can join the recording only after its input is established.
func (s *Service) RecordingReady(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.recordingReadyLocked(id)
}

func (s *Service) recordingReadyLocked(id string) bool {
	for _, ss := range s.sessions {
		if ss.recorder != nil && ss.info.Channel.ID == id && ss.recorder.session.Load() != nil {
			return true
		}
	}
	return false
}

func (r *dvrRecorder) publishSession(id string) {
	s := r.d.s
	s.mu.Lock()
	defer s.mu.Unlock()
	r.session.Store(&id)
	if s.recordingStarted != nil {
		close(s.recordingStarted)
		s.recordingStarted = nil
	}
}

// WaitForRecording never asks the provider for the viewer's own line.
// All channels share one notification, so recheck the requested input
// after each wake without restarting the timer.
func (s *Service) WaitForRecording(ctx context.Context, id string) error {
	timer := s.newTimer(askWaitRecording)
	defer timer.Stop()
	for {
		s.mu.Lock()
		if s.recordingReadyLocked(id) {
			s.mu.Unlock()
			return ctx.Err()
		}
		if s.recordingStarted == nil {
			s.recordingStarted = make(chan struct{})
		}
		started := s.recordingStarted
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return &core.RecordingHoldsError{Holds: core.RecordingLine, Cause: ErrProviderBusy}
		case <-started:
		}
	}
}
