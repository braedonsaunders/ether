// Disk admission shared by complete plugin files and playback segments.
// The plugin store supplies a short, pool-wide allocation lock. Segment IO
// runs outside it. A reservation covers the bytes between admission and
// publication, including writes in progress on another NAS node.
package segcache

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"time"
)

// FileCandidate is an idle whole file or a resumable partial. Evict rechecks
// the object's lease and returns the bytes it reclaimed or selected for unlink.
type FileCandidate struct {
	LastUsed time.Time
	Evict    func() (int64, error)
	Deferred bool      // The file pool must unlink selected files and retry admission.
	FailedAt time.Time // The last deletion failed then. Zero for an ordinary file.
}

// FileCandidates lists the oldest eligible files first. It is called only
// when a write or maintenance pass needs to reclaim space.
type FileCandidates func() ([]FileCandidate, error)

var ErrPoolFull = errors.New("media cache has insufficient evictable space")

// ErrFileUnlinkPending asks the file pool to finish queued unlinks and retry
// with current accounting before admitting a write.
var ErrFileUnlinkPending = errors.New("media files selected for unlink")

// FilePool supplies reservations and eviction for whole plugin files.
type FilePool interface {
	// accounted includes retained files, partials and the unwritten portion of
	// outstanding reservations.
	WithAllocation(ctx context.Context, fn func(accounted, unwritten int64, files FileCandidates) error) error
	FileUsage() (retained, reserved int64, err error)
}

func (c *Cache) allocationContext() (context.Context, context.CancelFunc) {
	if c.shared != nil {
		return c.shared.context()
	}
	return context.Background(), func() {}
}

// SetFilePool attaches the file store to the media cache budget.
func (c *Cache) SetFilePool(files FilePool) {
	if c.shared != nil && c.shared.fallback != nil {
		c.shared.fallback.SetFilePool(files)
	}
	c.mu.Lock()
	c.files = files
	c.filesKnown = false
	c.admissionFailed = false
	c.publishRoomLocked()
	c.mu.Unlock()
	if c.shared != nil || c.indexed.Load() {
		c.trimPool()
	}
}

// MediaFileCapacity bounds one object before admission accounts for other
// media and the volume's free-space floor. Zero budget means unlimited.
func (c *Cache) MediaFileCapacity() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.policy.Mode == "off" {
		return 0
	}
	if c.budget == 0 {
		return math.MaxInt64
	}
	return c.budget
}

func (c *Cache) trimPool() bool { return c.trimPoolWatermarked(false) }
func (c *Cache) trimPoolWatermarked(watermarked bool) bool {
	c.mu.Lock()
	files := c.files
	c.mu.Unlock()
	if files == nil {
		return false
	}
	if watermarked && c.shared == nil && !c.indexed.Load() {
		// Defer opportunistic eviction until accounting can rank all retained media.
		return true
	}
	owner, limit, err := c.prepareFileRoom(0, true)
	if err != nil {
		c.logger.Debug("media pool measurement", "err", err)
	}
	if c.shared != nil && c.shared.smb != nil && owner == c {
		// Sweep the share independently. A short local volume cannot
		// prevent remote budget or reserve eviction.
		if err := c.shared.trimDiskSpace(watermarked, false); err != nil {
			c.logger.Debug("NAS segment sweep", "err", err)
		}
	}
	ctx, cancel := c.allocationContext()
	defer cancel()
	if err := owner.trimInSteps(ctx, files, roomPolicy{watermarked: watermarked, disk: limit}); err != nil {
		c.logger.Debug("media pool sweep", "err", err)
	}
	return true
}

// trimStep is the most one step of a sweep takes out of the cache.
const trimStep = 32 << 20

// sweep is what the steps of one sweep share.
type sweep struct {
	going    bool     // it has begun, so it goes on to the low watermark
	more     bool     // the last step stopped at trimStep
	previews bool     // the last step left previews over their share
	victims  []*entry // out of the index, their files still to be deleted
	retried  bool     // it has tried its one file whose deletion failed before
}

// trimInSteps gives the allocation lock away between the steps and deletes the
// files outside of it: every write to the cache needs that lock, and a sweep can
// take a twentieth of the cache.
func (c *Cache) trimInSteps(ctx context.Context, files FilePool, policy roomPolicy) error {
	policy.sweep = &sweep{}
	for {
		policy.sweep.previews = false
		err := c.trimFiles(ctx, files, policy)
		victims := policy.sweep.victims
		policy.sweep.victims = nil
		if derr := c.deleteFiles(victims, false); derr != nil {
			c.logger.Warn("evict segments", "err", derr)
		}
		if err != nil || !policy.sweep.more && !policy.sweep.previews || ctx.Err() != nil {
			return err
		}
		policy.sweep.going = policy.sweep.going && policy.sweep.more // trimming previews alone begins nothing
	}
}

func (c *Cache) trimFiles(ctx context.Context, files FilePool, policy roomPolicy) error {
	return files.WithAllocation(ctx, func(accounted, unwritten int64, candidates FileCandidates) error {
		return c.makeRoom(accounted, unwritten, 0, candidates, policy)
	})
}

// TrimDiskSpace asks the existing eviction path to reclaim the reserve on
// the given backing volume without expiring entries due to age.
func (c *Cache) TrimDiskSpace(remote bool) error {
	if remote {
		if c.shared != nil && c.shared.smb != nil {
			return c.shared.trimDiskSpace(false, true)
		}
		return nil
	}
	owner, limit, err := c.prepareFileRoom(0, false)
	if err != nil {
		return err
	}
	owner.mu.Lock()
	files := owner.files
	owner.mu.Unlock()
	if files == nil {
		return owner.trimFloor()
	}
	ctx, cancel := c.allocationContext()
	defer cancel()
	return owner.trimFiles(ctx, files, roomPolicy{staging: true, disk: limit})
}

// MakeFileRoom is called under the pool allocation lock. Playback and
// plugin-file admissions use the same order when pressure requires eviction.
func (c *Cache) MakeFileRoom(accounted, unwritten, additional int64, candidates FileCandidates) error {
	return c.makeRoom(accounted, unwritten, additional, candidates, roomPolicy{admission: true})
}

type roomPolicy struct {
	watermarked bool
	staging     bool
	admission   bool
	disk        diskLimit
	sweep       *sweep
}

func (c *Cache) makeRoom(accounted, unwritten, additional int64, candidates FileCandidates, policy roomPolicy) (roomErr error) {
	if c.shared != nil {
		if fallback := c.shared.localFallback(); fallback != nil {
			return fallback.makeRoom(accounted, unwritten, additional, candidates, policy)
		}
	}
	if accounted < 0 || unwritten < 0 || additional < 0 || unwritten > accounted {
		return errors.New("invalid media allocation")
	}
	defer c.publishFileUsage(accounted - unwritten)()
	c.mu.Lock()
	c.fileAccounted, c.filesKnown = accounted, true
	trimPreviews := policy.sweep != nil && c.previewExcessLocked() > 0
	c.publishRoomLocked()
	c.mu.Unlock()
	defer func() {
		if roomErr == nil && additional > 0 {
			// The caller reserves what was admitted; count it at once.
			c.mu.Lock()
			c.fileAccounted = accounted + additional
			c.publishRoomLocked()
			c.mu.Unlock()
		}
	}()
	cap := c.MediaFileCapacity()
	if additional > cap {
		return ErrTooLarge
	}
	// Before accounting completes, use discovered bytes and in-flight
	// reservations. The same volume floor applies throughout startup.
	var used, pending int64
	var err error
	if c.shared != nil && c.shared.smb != nil {
		// PrepareFileRoom obtains this snapshot before the local pool
		// lock. SMB reservations enforce the remote floor in their DB tx.
		used = max(c.shared.localFileBudgetCharge.Load(), 0)
	} else {
		used, pending, err = c.segmentAllocation()
	}
	if err != nil {
		return err
	}
	total, err := sumSizes(used, pending, accounted, additional)
	if err != nil {
		return err
	}
	shortage := int64(0)
	if !policy.staging {
		shortage = max(total-cap, 0)
	}
	_, separate := c.fileVolume()
	var low int64
	begun := policy.sweep != nil && policy.sweep.going
	if policy.watermarked && !separate && cap < math.MaxInt64 {
		if c.shared == nil {
			c.mu.Lock()
			if active, goal := c.sweepGoalLocked(begun); active {
				low = c.used - goal
			}
			c.mu.Unlock()
		} else if (begun || used >= highWatermark(cap)) && (accounted != 0 || used > cap || c.hasMultipleSegments()) {
			low = total - lowWatermark(cap)
		}
	}
	physical, err := sumSizes(total, c.pendingSegmentUnlinks())
	if err != nil {
		return err
	}
	if separate {
		physical = accounted + additional
	}
	if policy.disk.valid {
		// The sample credited a piece that can now be absent from used
		// without having freed disk space. Let the next write sample again.
		if policy.admission && !separate && c.shared == nil && policy.disk.unlinkFailures != c.unlinkFailures.Load() {
			return ErrPoolFull
		}
		shortage = max(shortage, physical-policy.disk.bytes)
	}
	// Bytes reclaimed from segments or files pay the actual shortage
	// first. Only the remainder of the sweep is optional.
	hard := shortage
	shortage = max(hard, low)
	if policy.sweep != nil {
		policy.sweep.going = c.shared != nil || low > 0
		policy.sweep.more = shortage > trimStep
		shortage = min(shortage, trimStep)
	}
	soft := max(shortage-hard, 0)
	if shortage <= 0 {
		if trimPreviews {
			_, _ = c.evictSegmentsBefore(0, 0, time.Time{}, policy)
		}
		return nil
	}
	var files []FileCandidate
	if accounted > 0 && candidates != nil {
		files, err = candidates()
		if err != nil {
			return err
		}
	}

	// Walk the sorted file list. At each boundary, evict only playback
	// segments ranked older than that file. Its whole size is reclaimed
	// only if the older eligible segments did not meet the shortfall.
	selected := false
	retry := longestFailed(files)
	defer func() {
		if selected && (roomErr == nil || errors.Is(roomErr, ErrPoolFull)) {
			roomErr = ErrFileUnlinkPending
		}
	}()
	for i, file := range files {
		if used > 0 && !separate {
			reclaimed, err := c.evictSegmentsBefore(shortage, soft, file.LastUsed, policy)
			if err != nil {
				return err
			}
			shortage -= reclaimed
			used -= reclaimed
		}
		if shortage <= 0 {
			return nil
		}
		if c.shared == nil && shortage <= soft {
			if file.FailedAt.IsZero() {
				// Leave the oldest eligible file for a write that needs it.
				// Taking newer segments could keep that file here forever.
				policy.sweep.more = false
				return nil
			}
			// Files whose deletion failed must not hold up the sweep, but
			// nobody else may try them again. So each sweep tries one.
			if i != retry || policy.sweep.retried {
				continue
			}
			policy.sweep.retried = true
		}
		reclaimed, err := file.Evict()
		selected = selected || file.Deferred && reclaimed > 0
		if err != nil {
			return err
		}
		shortage -= reclaimed
		if shortage <= 0 || c.shared == nil && selected && shortage <= soft {
			// Recheck the marks after the file pool finishes the unlink.
			return nil
		}
	}
	if used > 0 && !separate {
		reclaimed, err := c.evictSegmentsBefore(shortage, soft, time.Time{}, policy)
		if err != nil {
			return err
		}
		shortage -= reclaimed
	}
	if shortage > 0 {
		return ErrPoolFull
	}
	return nil
}

// longestFailed is the index of the file whose last failed deletion is the
// longest ago, or -1. The sweep stops at the first ordinary file, so those
// behind it are out of its reach.
func longestFailed(files []FileCandidate) int {
	at := -1
	for i, file := range files {
		if file.FailedAt.IsZero() {
			break
		}
		if at < 0 || file.FailedAt.Before(files[at].FailedAt) {
			at = i
		}
	}
	return at
}

func (c *Cache) publishFileUsage(retained int64) func() {
	c.poolUsage.Store(&retained)
	return func() { c.poolUsage.CompareAndSwap(&retained, nil) }
}

func (c *Cache) evictSegmentsBefore(need, soft int64, cutoff time.Time, policy roomPolicy) (int64, error) {
	if c.shared == nil {
		if policy.admission || need == 0 { // trimming only pictures can wait for the next sweep
			// A local sweep or release removal may be doing disk IO.
			// Leave the allocation lock available to other writers.
			if !c.evictMu.TryLock() {
				return 0, ErrPoolFull
			}
		} else {
			c.evictMu.Lock()
		}
		defer c.evictMu.Unlock()
		return c.evictLocalTarget(false, false, need, soft, cutoff, policy.sweep)
	}
	var freed int64
	for freed < need {
		more, n, err := c.shared.evictTarget("", false, false, false, need-freed, cutoff, false)
		freed += n
		if err != nil || !more {
			return freed, err
		}
	}
	return freed, nil
}

func sumSizes(values ...int64) (int64, error) {
	var total int64
	for _, n := range values {
		if n < 0 || n > math.MaxInt64-total {
			return 0, ErrTooLarge
		}
		total += n
	}
	return total, nil
}

func (c *Cache) segmentAllocation() (used, pending int64, err error) {
	if c.shared == nil {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.used, c.segmentReserved, nil
	}
	s := c.shared
	ctx, cancel := s.context()
	defer cancel()
	err = s.db.QueryRowContext(ctx, `SELECT used, `+s.pendingWritesSQL()+` FROM segcache_pool WHERE id=1`).Scan(&used, &pending)
	return
}

func (c *Cache) hasMultipleSegments() bool {
	if c.shared == nil {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.segCount > 1
	}
	s := c.shared
	ctx, cancel := s.context()
	defer cancel()
	var multiple bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM segcache_segments LIMIT 1 OFFSET 1)`).Scan(&multiple)
	s.log(err)
	return multiple
}

func (c *Cache) pendingSegmentUnlinks() int64 {
	if c.shared != nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	// In-flight pictures spend disk reserve, never a playback budget slot.
	return c.pendingUnlinkBytes + c.previewPending
}

func (s *sharedCache) pendingWritesSQL() string {
	return `(SELECT COALESCE(SUM(bytes),0) FROM segcache_writes WHERE expires>` + s.nowSQL() + `)`
}

func (c *Cache) reserveSegment(files FilePool, size int64) (string, error) {
	if c.shared != nil && c.shared.smb != nil {
		return c.shared.reserveSMBSegment(files, size)
	}
	admit, err := c.PrepareFileRoom(size)
	if err != nil {
		return "", err
	}
	var lease string
	allocCtx, cancel := c.allocationContext()
	defer cancel()
	err = files.WithAllocation(allocCtx, func(accounted, unwritten int64, candidates FileCandidates) error {
		if err := admit(false, accounted, unwritten, size, candidates); err != nil {
			return err
		}
		if c.shared == nil {
			c.mu.Lock()
			c.segmentReserved += size
			c.fileAccounted -= size // admitted as a segment, not a file
			c.publishRoomLocked()
			c.mu.Unlock()
			return nil
		}
		s := c.shared
		lease = randomName()
		ctx, cancel := s.context()
		defer cancel()
		return s.tx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO segcache_writes(id,bytes,expires) VALUES(?,?,`+s.nowSQL()+`+600)`, lease, size)
			return err
		})
	})
	return lease, err
}

func (c *Cache) endReservation(lease string, size int64) {
	if c.shared == nil {
		c.mu.Lock()
		c.segmentReserved -= size
		c.publishRoomLocked()
		c.mu.Unlock()
		return
	}
	s := c.shared
	ctx, cancel := s.context()
	defer cancel()
	_, err := s.db.ExecContext(ctx, `DELETE FROM segcache_writes WHERE id=?`, lease)
	s.log(err)
}
