package livetv

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/datafs"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	dvrStorageEvery  = 5 * time.Minute
	dvrEvictionLimit = 256
	// dvrDiskFloor stops a recording before the disk is completely full.
	dvrDiskFloor = int64(512) << 20
	// dvrBytesPerSecond estimates a recording's size before it starts
	// (8 Mbit/s, a high-bitrate HD channel).
	dvrBytesPerSecond = int64(1) << 20
)

// dvrDiskUsage reads the volume holding the recordings; tests replace it.
var dvrDiskUsage = datafs.Usage

var (
	errDVRStorageBusy         = errors.New("recording storage is in use")
	ErrDVRFileUnavailableHere = errors.New("the recording file is unavailable on this node")
)

// In a standalone runtime, outstanding file appends share the free-space
// reserve while SQL is unavailable.
type dvrDiskReservations struct {
	sync.Mutex
	pending int64
}

func (d *dvrRuntime) reserveDVRDisk(path string, size int64, offline bool) (func(), error) {
	b := &d.diskReservations
	b.Lock()
	defer b.Unlock()
	if offline {
		if err := d.checkDVRDisk(path, b.pending+size); err != nil {
			return nil, err
		}
	}
	b.pending += size
	return func() {
		b.Lock()
		b.pending -= size
		b.Unlock()
	}, nil
}

func (d *dvrRuntime) checkDVRDisk(path string, size int64) error {
	space := d.diskSpace(d.settings(), 0)
	if !space.FreeKnown || space.freeShort(size) {
		return &os.PathError{Op: "record", Path: path, Err: syscall.ENOSPC}
	}
	return nil
}

// dvrSpace is the recordings folder's use and the disk's free space.
type dvrSpace struct {
	Used      int64 `json:"usedBytes"`
	Free      int64 `json:"freeBytes"`
	FreeKnown bool  `json:"freeKnown"`
	MaxBytes  int64 `json:"maxBytes"`
	MinFree   int64 `json:"minFreeBytes"`

	// Recordings is how many recordings the folder holds (storage view).
	Recordings int64 `json:"recordings"`
}

func (d *dvrRuntime) diskSpace(set DVRSettings, used int64) dvrSpace {
	sp := dvrSpace{Used: used, MaxBytes: set.MaxBytes, MinFree: set.MinFreeBytes}
	dir := set.Dir
	for dir != "" {
		if _, err := os.Stat(dir); err == nil {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	if _, free, err := dvrDiskUsage(dir); err == nil {
		sp.Free, sp.FreeKnown = free, true
	}
	return sp
}

// short reports whether need more bytes would break a limit.
func (sp dvrSpace) short(need int64) bool {
	if sp.MaxBytes > 0 && sp.Used+need > sp.MaxBytes {
		return true
	}
	return sp.freeShort(need)
}

func (sp dvrSpace) freeShort(need int64) bool {
	return sp.FreeKnown && sp.Free-need < max(sp.MinFree, dvrDiskFloor)
}

type dvrDeletionCheck func(context.Context) error

func (check dvrDeletionCheck) beforeDelete(ctx context.Context) error {
	if check != nil {
		return check(ctx)
	}
	return ctx.Err()
}

// Cleanup and buffered writes exclude each other. A competing cleanup
// leaves the work for the next ordinary storage check.
func (d *dvrRuntime) tryStorageCleanup(ctx context.Context) (func(), dvrDeletionCheck, error) {
	if d.s.o.Database.Down() {
		return nil, nil, errDVRStorageBusy
	}
	d.mu.Lock()
	for _, recorder := range d.active {
		if recorder.offline.Load() {
			d.mu.Unlock()
			return nil, nil, errDVRStorageBusy
		}
	}
	d.mu.Unlock()
	if !d.s.clustered() {
		return func() {}, nil, nil
	}
	lockCtx, cancel := context.WithTimeout(ctx, dvrDatabaseWait)
	defer cancel()
	unlock, ping, acquired, err := store.TrySessionLockWithCheck(lockCtx, d.s.o.DB, dvr.StorageCleanupLock)
	if err != nil {
		return nil, nil, err
	}
	if !acquired {
		return nil, nil, errDVRStorageBusy
	}
	if unlock == nil {
		return func() {}, nil, nil
	}
	check := func(ctx context.Context) error {
		if err := dvrDatabaseAttempt(ctx, ping); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return errDVRStorageBusy
		}
		return nil
	}
	return unlock, check, nil
}

func (d *dvrRuntime) cleanStorage(ctx context.Context, need int64) (dvrSpace, error) {
	unlock, check, err := d.tryStorageCleanup(ctx)
	if err != nil {
		return dvrSpace{}, err
	}
	defer unlock()
	return d.cleanStorageHeld(ctx, need, check)
}

func (d *dvrRuntime) recordingSpace(ctx context.Context, set DVRSettings) (dvrSpace, error) {
	used, err := d.store.RecordingFolderBytes(ctx)
	if err != nil {
		return dvrSpace{}, err
	}
	return d.diskSpace(set, used), nil
}

func (d *dvrRuntime) cleanStorageHeld(ctx context.Context, need int64, check dvrDeletionCheck) (dvrSpace, error) {
	set := d.settings()
	sp, err := d.recordingSpace(ctx, set)
	if err != nil {
		return sp, err
	}
	removed := 0
	for _, watchedFirst := range []bool{true, false} {
		if watchedFirst && d.watched == nil {
			continue
		}
		var cursor dvr.Recording
		for removed < dvrEvictionLimit && sp.short(need) {
			recs, err := d.store.EvictionBatch(ctx, cursor)
			if err != nil {
				return sp, err
			}
			if len(recs) == 0 {
				break
			}
			cursor = recs[len(recs)-1]
			for _, rec := range recs {
				if err := ctx.Err(); err != nil {
					return sp, err
				}
				if removed == dvrEvictionLimit || !sp.short(need) {
					break
				}
				if seen, _ := dvr.WatchedState(d.watched, rec); seen != watchedFirst {
					continue
				}
				// Freeing a different disk only helps with the shared quota.
				if set.PeerFiles && (sp.MaxBytes == 0 || sp.Used+need <= sp.MaxBytes) && !d.s.HasRecordingFile(rec) {
					continue
				}
				err := d.removeRecordingChecked(ctx, set.Dir, rec, "space was needed", false, nil, check)
				if err == nil {
					removed++
					sp = d.diskSpace(set, sp.Used-rec.SizeBytes)
					continue
				}
				if errors.Is(err, errDVRStorageBusy) || dvrDatabaseError(err) {
					// The deletion may already have committed. Start the
					// next pass with a fresh folder count.
					return sp, errDVRStorageBusy
				}
				if errors.Is(err, core.ErrNotFound) || errors.Is(err, ErrDVRFileUnavailableHere) {
					_, err := d.store.Recording(ctx, rec.ID)
					if errors.Is(err, core.ErrNotFound) {
						// Another cleanup has already acted on this count.
						return sp, errDVRStorageBusy
					}
					if err != nil {
						return sp, err
					}
				}
			}
		}
	}
	return sp, nil
}

// HasRecordingFile checks both names inside the configured recordings root.
func (s *Service) HasRecordingFile(rec dvr.Recording) bool {
	if s.recorder == nil || rec.Writer != "" && rec.Writer != s.o.Node {
		return false
	}
	return s.MatchesRecordingFile(rec)
}

// MatchesRecordingFile permits a relocated volume only when the
// original bytes can be verified. A peer asks after the writer is
// absent from membership or could not find the recording itself.
func (s *Service) MatchesRecordingFile(rec dvr.Recording) bool {
	if s.recorder == nil || rec.Writer != "" && rec.Writer != s.o.Node && rec.MediaPrefix == nil {
		return false
	}
	root, rel, err := openRecordingRemoval(s.recorder.settings().Dir, rec.Path)
	if err != nil {
		return false
	}
	defer root.Close()
	found, err := recordingIdentity(root, rel, rec)
	return err == nil && found
}

// Both names are removed together. A same-named file with another
// checkpoint must never be served or removed as this recording.
func recordingIdentity(root *os.Root, rel string, rec dvr.Recording) (bool, error) {
	found := false
	for _, name := range []string{rel, rel + dvrPartialSuffix} {
		size, err := checkedDVRFileSize(root, name, rec)
		if err != nil {
			return false, err
		}
		// Legacy removals carry only the final byte count.
		if size >= 0 && rec.MediaPrefix == nil && size != rec.SizeBytes {
			return false, errDVRMediaUnavailable
		}
		found = found || size >= 0
	}
	return found, nil
}

// RemoveHeldRecording accepts only an ID from the requesting peer.
// Reload the path and recheck protection and retention on this server.
func (s *Service) RemoveHeldRecording(ctx context.Context, id string, owner bool, policy *dvr.RetentionPolicy) error {
	d := s.recorder
	if d == nil || !d.settings().PeerFiles {
		return core.ErrNotAvailable
	}
	rec, err := d.store.Recording(ctx, id)
	if err != nil {
		return err
	}
	if !s.MatchesRecordingFile(rec) && !(owner && rec.Writer != "" && rec.Writer == s.o.Node) {
		return ErrDVRFileUnavailableHere
	}
	return d.unlinkHeld(ctx, d.settings().Dir, rec, owner, policy)
}

func (d *dvrRuntime) unlinkHeld(ctx context.Context, dir string, rec dvr.Recording, owner bool, policy *dvr.RetentionPolicy) error {
	root, rel, err := openRecordingRemoval(dir, rec.Path)
	// A missing file inside a mounted volume can mean a previous
	// unlink succeeded. An absent volume cannot confirm that.
	if os.IsNotExist(err) {
		return ErrDVRFileUnavailableHere
	}
	if err != nil {
		return err
	}
	defer root.Close()
	found, err := recordingIdentity(root, rel, rec)
	if err != nil || !found && !(owner && rec.Writer != "" && rec.Writer == d.s.o.Node) {
		return ErrDVRFileUnavailableHere
	}
	err = d.store.RemoveHeldRecording(ctx, rec, owner, policy, func() error {
		return removeRecordingFiles(root, rel)
	})
	if err == nil {
		d.recordingsChanged()
	}
	return err
}

func (d *dvrRuntime) removeRecording(ctx context.Context, dir string, r dvr.Recording, why string, owner bool, policy *dvr.RetentionPolicy) error {
	return d.removeRecordingChecked(ctx, dir, r, why, owner, policy, nil)
}

func (d *dvrRuntime) removeRecordingChecked(ctx context.Context, dir string, r dvr.Recording, why string, owner bool, policy *dvr.RetentionPolicy, check dvrDeletionCheck) error {
	if d.settings().PeerFiles {
		if err := check.beforeDelete(ctx); err != nil {
			return err
		}
		var err error
		if d.s.HasRecordingFile(r) || owner && r.Writer != "" && r.Writer == d.s.o.Node {
			err = d.unlinkHeld(ctx, dir, r, owner, policy)
		} else if d.s.o.RemoveRemoteRecording != nil {
			err = d.s.o.RemoveRemoteRecording(ctx, r, owner, policy)
		} else {
			return ErrDVRFileUnavailableHere
		}
		if !owner || err == nil || errors.Is(err, ErrDVRFileUnavailableHere) {
			return err
		}
		// Clean shutdown also removes membership. It is never proof that
		// the disk is gone for good. Preserve the exact removal until it returns.
		if err := d.store.QueuePeerRemoval(ctx, r); err != nil {
			return err
		}
		d.recordingsChanged()
		return nil
	}
	root, rel, err := openRecordingRemoval(dir, r.Path)
	if err != nil {
		return err
	}
	defer root.Close()
	if d.settings().Placed && r.SizeBytes > 0 {
		_, finalErr := root.Lstat(rel)
		_, partialErr := root.Lstat(rel + dvrPartialSuffix)
		if os.IsNotExist(finalErr) && os.IsNotExist(partialErr) {
			return ErrDVRFileUnavailableHere
		}
	}
	if err := check.beforeDelete(ctx); err != nil {
		return err
	}
	committed, err := d.store.DeleteRecordingFile(ctx, r, owner, policy, func() error {
		return removeRecordingFiles(root, rel)
	})
	if committed {
		d.recordingsChanged()
	}
	if err != nil {
		d.s.logger().Warn("dvr cannot delete recording", "path", r.Path, "error", err)
		return err
	}
	d.s.logger().Info("dvr recording deleted", "path", r.Path, "reason", why)
	return nil
}

// Open and check both paths before committing. The final unlink can still
// fail, so maintenance retries committed deletions that were left on disk.
func openRecordingRemoval(dir, path string) (*os.Root, string, error) {
	if !dvrInside(dir, path) {
		return nil, "", os.ErrPermission
	}
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return nil, "", err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, "", err
	}
	for _, p := range []string{rel, rel + dvrPartialSuffix} {
		info, err := root.Lstat(p)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			root.Close()
			return nil, "", err
		}
		if info.IsDir() {
			root.Close()
			return nil, "", core.ErrNotAvailable
		}
	}
	return root, rel, nil
}

func removeRecordingFiles(root *os.Root, rel string) error {
	for _, p := range []string{rel, rel + dvrPartialSuffix} {
		if err := root.Remove(p); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	for parent := filepath.Dir(rel); parent != "."; parent = filepath.Dir(parent) {
		if root.Remove(parent) != nil {
			break
		}
	}
	return nil
}

func (d *dvrRuntime) retryRecordingRemovals(ctx context.Context, check dvrDeletionCheck) error {
	pending, err := d.store.RemovalsFor(ctx, d.s.o.Node, &d.removalCursor)
	if err != nil {
		return err
	}
	set := d.settings()
	dir := set.Dir
	for _, rec := range pending {
		if rec.Writer != "" && rec.Writer != d.s.o.Node {
			continue
		}
		if rec.Writer == "" && (set.PeerFiles || set.Placed) && !d.s.HasRecordingFile(rec) {
			continue
		}
		root, rel, err := openRecordingRemoval(dir, rec.Path)
		if err != nil {
			continue
		}
		if _, err := recordingIdentity(root, rel, rec); err != nil {
			root.Close()
			continue
		}
		claimed, err := d.store.DeferRecordingRemoval(ctx, rec.ID)
		if err != nil || !claimed {
			root.Close()
			if err != nil {
				return err
			}
			continue
		}
		if err = check.beforeDelete(ctx); err != nil {
			root.Close()
			return err
		}
		err = removeRecordingFiles(root, rel)
		root.Close()
		if err != nil {
			d.s.logger().Warn("dvr cannot finish deleting recording", "path", rec.Path, "error", err)
			continue
		}
		if err := d.store.AckRecordingRemoval(ctx, rec.ID); err != nil {
			return err
		}
	}
	return nil
}

// preflight makes room for a job about to start. It returns a reason when
// the job cannot record at all.
func (d *dvrRuntime) preflight(ctx context.Context, j dvr.Job) error {
	_, end := j.Window()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !d.s.o.Now().Before(end) {
			return dvrPreflightFailure("the recording time has passed")
		}
		err := d.preflightAttempt(ctx, j)
		if !errors.Is(err, errDVRStorageBusy) {
			return err
		}
		left := time.Until(deadline)
		if left <= 0 {
			// The scheduler releases and immediately tries again,
			// without reserving storage or waiting for its usual tick.
			return err
		}
		delay := 250 * time.Millisecond
		if !j.Created.IsZero() && d.s.o.Now().Sub(j.Created) >= 5*time.Second {
			delay = time.Second
		}
		wait := d.s.newTimer(min(left, delay, max(0, end.Sub(d.s.o.Now()))))
		select {
		case <-ctx.Done():
			wait.Stop()
			return ctx.Err()
		case <-wait.C:
		}
	}
}

func (d *dvrRuntime) preflightAttempt(ctx context.Context, j dvr.Job) error {
	if !d.storageMu.TryLock() {
		return errDVRStorageBusy
	}
	defer d.storageMu.Unlock()
	start, end := j.Window()
	now := d.s.o.Now()
	if !now.Before(end) {
		return dvrPreflightFailure("the recording time has passed")
	}
	if start.Before(now) {
		start = now
	}
	reservation := max(0, int64(end.Sub(start)/time.Second)) * dvrBytesPerSecond
	need := reservation
	for _, existing := range d.reserved {
		need += existing
	}
	// Counting needs no cleanup lease. Take it only if deleting
	// might make room, and let cleanStorage count again under it.
	sp, err := d.recordingSpace(ctx, d.settings())
	if err == nil && sp.short(need) {
		sp, err = d.cleanStorage(ctx, need)
	}
	if err != nil {
		if errors.Is(err, errDVRStorageBusy) || dvrDatabaseError(err) {
			return err
		}
		return dvrPreflightFailure("could not check recording space")
	}
	switch {
	case sp.MaxBytes > 0 && sp.Used+need > sp.MaxBytes:
		return dvrPreflightFailure("the recordings folder is full")
	case !sp.FreeKnown || sp.freeShort(need):
		return dvrPreflightFailure("the disk is full")
	}
	if !d.s.o.Now().Before(end) {
		return dvrPreflightFailure("the recording time has passed")
	}
	d.reserved[j.ID] = reservation
	return nil
}

// diskFull is checked while recording: it frees space if it can and
// reports whether the recording must stop.
func (d *dvrRuntime) diskFull(ctx context.Context, jobID string, bytesWritten int64) (bool, error) {
	d.storageMu.Lock()
	defer d.storageMu.Unlock()
	d.reserved[jobID] = max(0, d.reserved[jobID]-bytesWritten)
	sp, err := d.cleanStorage(ctx, 0)
	if errors.Is(err, errDVRStorageBusy) {
		return false, nil
	}
	return err == nil && (!sp.FreeKnown || sp.short(0)), err
}

// applyRuleRetention deletes the recordings one rule's keep policy no longer
// keeps, reading that rule's recordings only.
func (d *dvrRuntime) applyRuleRetention(ctx context.Context, rule dvr.Rule) error {
	switch rule.Keep.Mode {
	case dvr.KeepLatest, dvr.KeepDays, dvr.KeepUntilWatched:
	default:
		// "all" and "until space is needed" never expire a recording.
		return nil
	}
	d.storageMu.Lock()
	defer d.storageMu.Unlock()
	delete(d.watchedCursor, rule.ID)
	_, err := d.applyRuleRetentionLocked(ctx, rule, nil)
	return err
}

func (d *dvrRuntime) applyRuleRetentionLocked(ctx context.Context, rule dvr.Rule, check dvrDeletionCheck) (bool, error) {
	policy := dvr.RetentionPolicy{Keep: rule.Keep, Now: d.s.o.Now()}
	var cursor dvr.Recording
	if rule.Keep.Mode == dvr.KeepUntilWatched {
		cursor = d.watchedCursor[rule.ID]
	}
	recs, err := d.store.RetentionBatch(ctx, rule, policy, cursor)
	if err != nil {
		return false, err
	}
	if rule.Keep.Mode == dvr.KeepUntilWatched {
		if len(recs) == dvr.RetentionBatchSize {
			d.watchedCursor[rule.ID] = recs[len(recs)-1]
		} else {
			delete(d.watchedCursor, rule.ID)
		}
	}
	dir := d.settings().Dir
	var failures error
	for _, rec := range recs {
		if rule.Keep.Mode == dvr.KeepUntilWatched {
			seen, at := dvr.WatchedState(d.watched, rec)
			if !policy.Expired(rec, 0, seen, at) {
				continue
			}
		}
		if err := d.removeRecordingChecked(ctx, dir, rec, "its rule no longer keeps it", false, &policy, check); err != nil {
			if errors.Is(err, errDVRStorageBusy) || dvrDatabaseError(err) {
				if rule.Keep.Mode == dvr.KeepUntilWatched {
					d.watchedCursor[rule.ID] = cursor
				}
				return false, errDVRStorageBusy
			}
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			if !errors.Is(err, core.ErrNotFound) {
				failures = errors.Join(failures, err)
			}
		}
	}
	return len(recs) == dvr.RetentionBatchSize, failures
}

// sweepStorage applies timed retention to a bounded batch per rule.
func (d *dvrRuntime) sweepStorage(ctx context.Context) error {
	if err := d.finishParts(ctx); err != nil {
		d.s.logger().Warn("dvr cannot publish interrupted part", "error", err)
	}
	d.storageMu.Lock()
	defer d.storageMu.Unlock()
	unlock, check, err := d.tryStorageCleanup(ctx)
	if errors.Is(err, errDVRStorageBusy) {
		return nil
	}
	if err != nil {
		return err
	}
	defer unlock()
	if err := d.retryRecordingRemovals(ctx, check); err != nil {
		if errors.Is(err, errDVRStorageBusy) {
			return nil
		}
		return err
	}
	rules, err := d.store.TimedRules(ctx)
	if err != nil {
		return err
	}
	var failures error
	for _, rule := range rules {
		if _, err := d.applyRuleRetentionLocked(ctx, rule, check); err != nil {
			if errors.Is(err, errDVRStorageBusy) {
				return failures
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			failures = errors.Join(failures, err)
		}
	}
	_, err = d.cleanStorageHeld(ctx, 0, check)
	if errors.Is(err, errDVRStorageBusy) {
		return failures
	}
	return errors.Join(failures, err)
}

// processLatest handles only rules with pending work from a save or finish.
func (d *dvrRuntime) processLatest(ctx context.Context) error {
	work, err := d.store.PendingLatest(ctx)
	if err != nil {
		return err
	}
	now := d.s.o.Now().UnixMilli()
	var failures error
	for _, item := range work {
		if item.RetryMS > now {
			break
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		d.storageMu.Lock()
		rule, err := d.store.Rule(ctx, item.RuleID)
		more := false
		if errors.Is(err, core.ErrNotFound) {
			err = nil
		} else if err == nil && rule.Keep.Mode == dvr.KeepLatest {
			more, err = d.applyRuleRetentionLocked(ctx, rule, nil)
		}
		d.storageMu.Unlock()
		if more || err != nil {
			failures = errors.Join(failures, err, d.store.RetryLatest(ctx, item, err != nil))
		} else {
			failures = errors.Join(failures, d.store.AckLatest(ctx, item))
		}
	}
	return failures
}

func (d *dvrRuntime) releaseSpace(jobID string) {
	d.storageMu.Lock()
	delete(d.reserved, jobID)
	d.storageMu.Unlock()
}
