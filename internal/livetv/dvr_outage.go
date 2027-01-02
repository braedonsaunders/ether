package livetv

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
	"github.com/braedonsaunders/ether/internal/store"
)

const dvrDatabaseWait = 2 * time.Second

var errDVRBufferFull = errors.New("the offline recording buffer is full")

// A shared recorder keeps up to 160 MB per recording and a quarter of
// effective host/container memory per server, capped at 1 GB. At capacity,
// keep the oldest pieces and wait for the database rather than discard them.
// After 45 seconds, or 15 seconds before lease expiry, stop the attempt.
const (
	dvrBufferPerRecording = 160_000_000
	dvrBufferMax          = 1_000_000_000
	dvrBufferFor          = 45 * time.Second
	dvrBufferLeaseMargin  = 15 * time.Second
)

func dvrDatabaseError(err error) bool {
	var file *os.PathError
	return !errors.As(err, &file) && store.IsTemporary(err)
}

func dvrDatabaseAttempt(ctx context.Context, work func(context.Context) error) error {
	attempt, cancel := context.WithTimeout(ctx, dvrDatabaseWait)
	defer cancel()
	err := work(attempt)
	if errors.Is(err, sql.ErrTxDone) && attempt.Err() != nil {
		return attempt.Err()
	}
	return err
}

func (r *dvrRecorder) recordDatabase(ctx context.Context, held bool, work func(context.Context) error) error {
	if r.databaseAway() {
		return nil
	}
	err := dvrDatabaseAttempt(ctx, work)
	if err == nil || errors.Is(err, ErrDVRNotAllowed) {
		return err
	}
	if held && dvrDatabaseError(err) {
		r.beginOutage()
		return nil
	}
	return r.interruptDatabase(err)
}

func (r *dvrRecorder) interruptDatabase(err error) error {
	if errors.Is(err, dvr.ErrLeaseLost) || errors.Is(err, errDVRWriteInterrupted) {
		return err
	}
	if dvrDatabaseError(err) {
		r.retryRelease = true
	}
	return fmt.Errorf("%w: %w", errDVRWriteInterrupted, err)
}

type dvrAppendFile interface {
	io.Writer
	Truncate(int64) error
	Stat() (os.FileInfo, error)
}

type dvrAppend struct {
	dvrAppendFile
	check   func() error
	perform dvrFileStep
}

func (f *dvrAppend) step(work func() error) error {
	if f.check != nil {
		if err := f.check(); err != nil {
			return err
		}
	}
	if f.perform != nil {
		return f.perform(work)
	}
	return work()
}

func (f *dvrAppend) Write(p []byte) (int, error) {
	var n int
	err := f.step(func() error {
		var err error
		n, err = f.dvrAppendFile.Write(p)
		return err
	})
	return n, err
}

func (f *dvrAppend) Truncate(size int64) error {
	if disk, ok := f.dvrAppendFile.(*os.File); ok {
		return truncateDVRFile(disk, size, f.step)
	}
	return f.step(func() error { return f.dvrAppendFile.Truncate(size) })
}

// replay clears an incomplete batch under the same check as any other
// truncate. Complete batches leave the buffer even if COMMIT's reply is lost.
func (f *dvrAppend) replay(position int64) error {
	var info os.FileInfo
	if err := f.perform(func() error {
		var err error
		info, err = f.Stat()
		return err
	}); err != nil {
		return err
	}
	if info.Size() > position {
		return f.Truncate(position)
	}
	if info.Size() < position {
		return errDVRMediaUnavailable
	}
	return nil
}

func (r *dvrRecorder) checkFileLease() error {
	if r.hold != nil { // its guard, the one that ends the reading too
		if !r.hold.mayRead() {
			return dvr.ErrLeaseLost
		}
		return nil
	}
	// A disconnected transaction loses its lock and any tentative renewal.
	// Use the last committed lease before each file operation. An operation
	// already in the kernel can still finish, as it could before buffering.
	sent := r.leaseSent
	if sent.IsZero() {
		sent = r.lease.SentAt
	}
	if r.d.s.clustered() && !r.d.s.o.Now().Before(sent.Add(dvrLeaseFor-dvrBufferLeaseMargin)) {
		return dvr.ErrLeaseLost
	}
	return nil
}

func writeDVRParts(f dvrAppendFile, position int64, parts ...[]byte) error {
	for _, part := range parts {
		if len(part) != 0 {
			if _, err := f.Write(part); err != nil {
				if errors.Is(err, dvr.ErrLeaseLost) || errors.Is(err, errDVRWriteInterrupted) {
					return err
				}
				trimErr := f.Truncate(position)
				if errors.Is(trimErr, dvr.ErrLeaseLost) || errors.Is(trimErr, errDVRWriteInterrupted) {
					return trimErr
				}
				return errors.Join(err, trimErr)
			}
		}
	}
	return nil
}

type dvrFileStep func(func() error) error

// Bound database work before and after local file IO. Cancelling a
// transaction during a synchronous file operation would release its lock.
func dvrFileDatabaseAttempt(ctx context.Context, until time.Time, work func(context.Context, dvrFileStep) error) error {
	budget := func() time.Duration {
		if until.IsZero() {
			return dvrDatabaseWait
		}
		return min(time.Until(until), dvrDatabaseWait)
	}
	wait := budget()
	if wait <= 0 {
		return context.DeadlineExceeded
	}
	dbCtx, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	defer cancel(nil)
	timeout := func() { cancel(context.DeadlineExceeded) }
	timer := time.AfterFunc(wait, timeout)
	defer timer.Stop()
	err := work(dbCtx, func(operation func() error) error {
		if !timer.Stop() {
			return context.DeadlineExceeded
		}
		defer func() {
			if wait := budget(); wait > 0 {
				timer.Reset(wait)
			} else {
				timeout()
			}
		}()
		return operation()
	})
	var file *os.PathError
	if err != nil && errors.Is(context.Cause(dbCtx), context.DeadlineExceeded) && !errors.As(err, &file) &&
		!errors.Is(err, dvr.ErrLeaseLost) && !errors.Is(err, errDVRWriteInterrupted) {
		return context.DeadlineExceeded
	}
	return err
}

// writeProgress keeps file bytes and their checkpoint behind the same lease.
func (r *dvrRecorder) writeProgress(ctx context.Context, f dvrAppendFile, rec *dvr.Recording, next dvrProgress, position int64, parts ...[]byte) (bool, error) {
	return r.writeProgressUntil(ctx, f, rec, next, position, time.Time{}, parts...)
}

func (r *dvrRecorder) writeProgressUntil(ctx context.Context, f dvrAppendFile, rec *dvr.Recording, next dvrProgress, position int64, until time.Time, parts ...[]byte) (bool, error) {
	recovering := r.databaseAway()
	clustered := r.d.s.clustered()
	sharedFlush := recovering && clustered
	withLease := r.d.store.WithLease
	if recovering && !clustered {
		withLease = r.d.store.RenewOwnedLease
	}
	file := &dvrAppend{dvrAppendFile: f, check: r.checkFileLease}
	var size int64
	for _, part := range parts {
		size += int64(len(part))
	}
	if size != 0 && !clustered {
		release, err := r.d.reserveDVRDisk(rec.Path, size, recovering)
		if err != nil {
			return false, err
		}
		defer release()
	}
	saved, appended := *rec, false
	var sent time.Time
	write := func(retry bool) error {
		sent = r.d.s.o.Now()
		return dvrFileDatabaseAttempt(ctx, until, func(ctx context.Context, fileIO dvrFileStep) error {
			return r.leased(ctx, withLease, func(tx dvr.LeaseTx) error {
				if r.buffer.expired(r.d.s.o.Now()) {
					return errDVRWriteInterrupted
				}
				if size != 0 {
					file.perform = fileIO
					file.check = r.checkFileLease
					if sharedFlush {
						if err := tx.LockRecordingVolume(); err != nil {
							return err
						}
					}
					if clustered {
						file.check = func() error {
							if err := r.checkFileLease(); err != nil {
								return err
							}
							if err := tx.CheckRecordingVolume(); err != nil {
								return r.interruptDatabase(err)
							}
							if err := r.checkFileLease(); err != nil {
								return err
							}
							if r.buffer.expired(r.d.s.o.Now()) {
								return errDVRWriteInterrupted
							}
							return nil
						}
					}
					if retry || sharedFlush {
						if err := file.replay(position); err != nil {
							return err
						}
						appended = false
					}
					if sharedFlush {
						if err := fileIO(func() error { return r.d.checkDVRDisk(rec.Path, size) }); err != nil {
							return err
						}
					}
					if err := writeDVRParts(file, position, parts...); err != nil {
						return err
					}
					appended = true
				}
				err := saveDVRProgress(tx, &saved, next)
				if err == nil && recovering {
					return tx.UpdateJob(&r.job)
				}
				// The checkpoint may have committed. Keep complete bytes
				// for recovery or for the new owner to trim to its checkpoint.
				return err
			})
		})
	}
	var err error
	if until.IsZero() {
		err = retryDVRPostgresWrite(ctx, write)
	} else {
		err = write(false)
	}
	if err == nil {
		*rec = saved
		r.leaseSent = sent
		if recovering {
			r.retryRelease = false
			r.offline.Store(false)
			r.buffer.until = time.Time{}
			r.buffer.full = false
		}
	}
	return appended, err
}

func (r *dvrRecorder) appendWithLease(ctx context.Context, f *os.File, rec *dvr.Recording, prev, next dvrProgress, init, data []byte) error {
	if rec.Capture != nil && r.d.s.o.Database.Down() {
		r.beginOutage()
	}
	if !r.databaseAway() {
		appended, err := r.writeProgress(ctx, f, rec, next, prev.bytes, init, data)
		if err == nil {
			return nil
		}
		if !dvrDatabaseError(err) {
			var file *os.PathError
			if errors.As(err, &file) {
				return err
			}
			return r.interruptDatabase(err)
		}
		if rec.Capture == nil {
			return r.interruptDatabase(err)
		}
		r.beginOutage()
		// An unknown COMMIT may already own these complete bytes.
		if appended {
			return nil
		}
	}
	if r.d.s.clustered() {
		return r.bufferPieces(prev, init, data)
	}
	release, err := r.d.reserveDVRDisk(rec.Path, int64(len(init))+int64(len(data)), true)
	if err != nil {
		return err
	}
	file := &dvrAppend{dvrAppendFile: f}
	defer release()
	return writeDVRParts(file, prev.bytes, init, data)
}

type dvrOutageBuffer struct {
	until time.Time
	start dvrProgress
	bytes int64
	parts [][]byte
	full  bool
}

func (b dvrOutageBuffer) expired(now time.Time) bool {
	return !b.until.IsZero() && !now.Before(b.until)
}

func (r *dvrRecorder) databaseAway() bool {
	return r.offline.Load() || !r.buffer.until.IsZero()
}

func (r *dvrRecorder) beginOutage() {
	r.retryRelease = true
	if !r.d.s.clustered() {
		r.offline.Store(true)
	} else if r.buffer.until.IsZero() {
		start := r.d.s.o.Now()
		if down := r.d.s.o.Database.State().DownSince; !down.IsZero() && down.Before(start) {
			start = down
		}
		r.buffer.until = r.leaseSent.Add(dvrLeaseFor - dvrBufferLeaseMargin)
		if limit := start.Add(dvrBufferFor); limit.Before(r.buffer.until) {
			r.buffer.until = limit
		}
		// By the short lease the pieces are held for as long as the job is,
		// which the other servers promise: its guard ends the holding.
		if r.hold != nil && r.d.s.shortJobs() {
			r.buffer.until = r.end.Add(dvrBufferFor)
		}
	}
}

func (r *dvrRecorder) bufferPieces(start dvrProgress, init, data []byte) error {
	if r.buffer.expired(r.d.s.o.Now()) {
		return errDVRWriteInterrupted
	}
	size := int64(len(init)) + int64(len(data))
	for {
		used := r.d.bufferedBytes.Load()
		if r.buffer.bytes+size > dvrBufferPerRecording || used+size > r.d.bufferLimit {
			r.buffer.full = true
			return errDVRBufferFull
		}
		if r.d.bufferedBytes.CompareAndSwap(used, used+size) {
			break
		}
	}
	if r.buffer.bytes == 0 {
		r.buffer.start = start
	}
	piece := make([]byte, int(size))
	copy(piece, init)
	copy(piece[len(init):], data)
	r.buffer.bytes += size
	r.buffer.parts = append(r.buffer.parts, piece)
	return nil
}

func (r *dvrRecorder) releaseBufferedPieces() {
	r.d.bufferedBytes.Add(-r.buffer.bytes)
	r.buffer.bytes, r.buffer.parts = 0, nil
}

func (r *dvrRecorder) saveOfflineProgress(ctx context.Context, user *core.User, file dvrAppendFile, rec *dvr.Recording, progress dvrProgress) error {
	return r.saveOfflineProgressUntil(ctx, user, file, rec, progress, time.Time{})
}

func (r *dvrRecorder) saveOfflineProgressUntil(ctx context.Context, user *core.User, file dvrAppendFile, rec *dvr.Recording, progress dvrProgress, until time.Time) error {
	if r.buffer.expired(r.d.s.o.Now()) {
		return errDVRWriteInterrupted
	}
	if err := dvrDatabaseAttempt(ctx, func(ctx context.Context) error {
		if err := r.d.s.DVRRecordAccess(ctx, user); err != nil {
			return err
		}
		if r.d.s.clustered() {
			return r.d.s.o.DB.PingContext(ctx)
		}
		return nil
	}); err != nil {
		return err
	}
	appended, err := r.writeProgressUntil(ctx, file, rec, progress, r.buffer.start.bytes, until, r.buffer.parts...)
	if appended {
		r.releaseBufferedPieces()
	}
	return err
}

func (r *dvrRecorder) waitForDatabase(ctx context.Context, work func(context.Context) error) error {
	for ctx.Err() == nil {
		err := work(ctx)
		if !dvrDatabaseError(err) {
			return err
		}
		r.retryRelease = true
		if !r.d.s.clustered() {
			r.offline.Store(true)
		}
		r.wait(ctx, time.Second, r.d.s.o.Now().Add(time.Second))
	}
	return ctx.Err()
}

// Give active standalone attempts the first renewal after an outage, before
// scheduling queries can treat an expired lease as an abandoned recording.
func (d *dvrRuntime) renewOfflineClaims(ctx context.Context) bool {
	if d.s.clustered() {
		return true
	}
	d.mu.Lock()
	var attempts []dvr.Lease
	for _, r := range d.active {
		if r.offline.Load() {
			attempts = append(attempts, r.lease)
		}
	}
	d.mu.Unlock()
	for _, lease := range attempts {
		read, cancel := context.WithTimeout(ctx, dvrDatabaseWait)
		err := d.store.RenewOwnedLease(read, lease, dvrLeaseFor, nil)
		cancel()
		if err != nil && !errors.Is(err, dvr.ErrLeaseLost) {
			return false
		}
	}
	return true
}
