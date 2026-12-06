package livetv

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/datafs"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
)

const (
	dvrStorageEvery = 5 * time.Minute
	// dvrDiskFloor stops a recording before the disk is completely full.
	dvrDiskFloor = int64(512) << 20
	// dvrBytesPerSecond estimates a recording's size before it starts
	// (8 Mbit/s, a high-bitrate HD channel).
	dvrBytesPerSecond = int64(1) << 20
)

// dvrDiskUsage reads the volume holding the recordings; tests replace it.
var dvrDiskUsage = datafs.Usage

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
	return sp.FreeKnown && sp.MinFree > 0 && sp.Free-need < sp.MinFree
}

// cleanStorage only selects eviction candidates while storage is short.
func (d *dvrRuntime) cleanStorage(ctx context.Context, need int64) (dvrSpace, error) {
	set := d.settings()
	totals, err := d.store.Totals(ctx, 0)
	if err != nil {
		return dvrSpace{}, err
	}
	sp := d.diskSpace(set, totals.Bytes)
	for batch := 0; batch < 4 && sp.short(need); batch++ {
		recs, err := d.store.EvictionBatch(ctx, d.evictionCursor)
		if err != nil {
			return sp, err
		}
		if len(recs) == 0 {
			d.evictionCursor = dvr.Recording{}
			break
		}
		d.evictionCursor = recs[len(recs)-1]
		_, evictable := dvr.Retention(recs, nil, d.watched, d.s.o.Now())
		for _, rec := range evictable {
			if !sp.short(need) {
				d.evictionCursor = dvr.Recording{}
				break
			}
			if d.removeRecording(ctx, set.Dir, rec, "space was needed", false) == nil {
				sp = d.diskSpace(set, sp.Used-rec.SizeBytes)
			}
		}
	}
	return sp, nil
}

// removeRecording deletes a recording's file and row. A file outside the
// recordings folder (the folder was moved) is never touched or evicted.
func (d *dvrRuntime) removeRecording(ctx context.Context, dir string, r dvr.Recording, why string, owner bool) error {
	if !dvrInside(dir, r.Path) {
		return os.ErrPermission
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	rel, err := filepath.Rel(dir, r.Path)
	if err != nil {
		return err
	}
	err = d.store.DeleteRecordingFile(ctx, r.ID, owner, func() error {
		for _, p := range []string{rel, rel + dvrPartialSuffix} {
			if err := root.Remove(p); err != nil && !os.IsNotExist(err) {
				d.s.logger().Warn("dvr cannot delete recording", "path", r.Path, "error", err)
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	for parent := filepath.Dir(rel); parent != "."; parent = filepath.Dir(parent) {
		if root.Remove(parent) != nil {
			break
		}
	}
	d.s.logger().Info("dvr recording deleted", "path", r.Path, "reason", why)
	d.recordingsChanged()
	return nil
}

// preflight makes room for a job about to start. It returns a reason when
// the job cannot record at all.
func (d *dvrRuntime) preflight(ctx context.Context, j dvr.Job) string {
	start, end := j.Window()
	if now := d.s.o.Now(); start.Before(now) {
		start = now
	}
	need := int64(end.Sub(start)/time.Second) * dvrBytesPerSecond
	d.storageMu.Lock()
	defer d.storageMu.Unlock()
	for _, existing := range d.reserved {
		need += existing
	}
	sp, err := d.cleanStorage(ctx, need)
	if err != nil {
		return "could not check recording space"
	}
	switch {
	case sp.MaxBytes > 0 && sp.Used+need > sp.MaxBytes:
		return "the recordings folder is full"
	case !sp.FreeKnown || sp.Free-need < max(sp.MinFree, dvrDiskFloor):
		return "the disk is full"
	}
	d.reserved[j.ID] = int64(end.Sub(start)/time.Second) * dvrBytesPerSecond
	return ""
}

// diskFull is checked while recording: it frees space if it can and
// reports whether the recording must stop.
func (d *dvrRuntime) diskFull(ctx context.Context, jobID string, bytesWritten int64) bool {
	d.storageMu.Lock()
	defer d.storageMu.Unlock()
	d.reserved[jobID] = max(0, d.reserved[jobID]-bytesWritten)
	sp, err := d.cleanStorage(ctx, 0)
	return err != nil || !sp.FreeKnown || sp.short(0) || sp.Free < dvrDiskFloor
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
	_, err := d.applyRuleRetentionLocked(ctx, rule)
	return err
}

func (d *dvrRuntime) applyRuleRetentionLocked(ctx context.Context, rule dvr.Rule) (bool, error) {
	now := d.s.o.Now()
	var cursor dvr.Recording
	if rule.Keep.Mode == dvr.KeepUntilWatched {
		cursor = d.watchedCursor[rule.ID]
	}
	recs, err := d.store.RetentionBatch(ctx, rule, now.AddDate(0, 0, -rule.Keep.N), cursor)
	if err != nil {
		return false, err
	}
	if rule.Keep.Mode == dvr.KeepUntilWatched {
		if len(recs) == 64 {
			d.watchedCursor[rule.ID] = recs[len(recs)-1]
		} else {
			delete(d.watchedCursor, rule.ID)
		}
	}
	dir := d.settings().Dir
	removed := 0
	for _, rec := range recs {
		if rule.Keep.Mode == dvr.KeepUntilWatched {
			if d.watched == nil {
				break
			}
			seen, at := d.watched(rec)
			if !seen || now.Sub(at) <= 24*time.Hour {
				continue
			}
		}
		if err := d.removeRecording(ctx, dir, rec, "its rule no longer keeps it", false); err == nil {
			removed++
		} else if ctx.Err() != nil {
			return false, ctx.Err()
		}
	}
	return len(recs) == 64 && removed > 0, nil
}

// sweepStorage applies timed retention to a bounded batch per rule.
func (d *dvrRuntime) sweepStorage(ctx context.Context) error {
	d.storageMu.Lock()
	defer d.storageMu.Unlock()
	rules, err := d.store.TimedRules(ctx)
	if err != nil {
		return err
	}
	for _, rule := range rules {
		if _, err := d.applyRuleRetentionLocked(ctx, rule); err != nil {
			return err
		}
	}
	_, err = d.cleanStorage(ctx, 0)
	return err
}

// processLatest handles only rules with pending work from a save or finish.
func (d *dvrRuntime) processLatest(ctx context.Context) error {
	work, err := d.store.PendingLatest(ctx)
	if err != nil {
		return err
	}
	for _, item := range work {
		d.storageMu.Lock()
		rule, err := d.store.Rule(ctx, item.RuleID)
		more := false
		if err == nil && rule.Keep.Mode == dvr.KeepLatest {
			more, err = d.applyRuleRetentionLocked(ctx, rule)
		}
		d.storageMu.Unlock()
		if err != nil && !errors.Is(err, core.ErrNotFound) {
			return err
		}
		if !more {
			if err := d.store.AckLatest(ctx, item); err != nil {
				return err
			}
		}
	}
	return nil
}

func (d *dvrRuntime) releaseSpace(jobID string) {
	d.storageMu.Lock()
	delete(d.reserved, jobID)
	d.storageMu.Unlock()
}
