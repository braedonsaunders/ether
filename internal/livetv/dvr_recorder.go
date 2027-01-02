package livetv

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
	"github.com/braedonsaunders/ether/internal/mediacheck"
	"github.com/braedonsaunders/ether/internal/transcode"
)

const (
	dvrPartialSuffix = ".partial"
	// dvrStall re-tunes a session that has produced no new segment.
	dvrStall = time.Minute
)

const (
	dvrMediaPrefixSize = 4096
	dvrClockPrecision  = time.Millisecond
)

var (
	errDVRMediaUnavailable = errors.New("cannot find the original recording file")
	errDVRWriteInterrupted = errors.New("recording database write interrupted")
)

// dvrCaps asks a live session for MPEG-TS segments in the codecs IPTV
// carries, so the session copies the stream instead of transcoding it.
var dvrCaps = core.ClientCaps{
	Product:       "Ether DVR",
	Platform:      "Server",
	Device:        "Recorder",
	DeviceName:    "Ether DVR",
	VideoCodecs:   []string{"h264", "hevc", "mpeg2video"},
	AudioCodecs:   []string{"aac", "ac3", "eac3", "mp2", "mp3"},
	Containers:    []string{"mpegts"},
	HLSContainers: []string{"mpegts"},
	HDR10:         true, // Live playback uses this capability for HDR10 and HLG.
}

// dvrRecorder records one job. It is an in-process client of an ordinary
// live session: the session does source selection, failover and provider
// connection limits exactly as for a viewer, and the recorder appends the
// session's segments to the file within the job's capture window.
type dvrRecorder struct {
	d            *dvrRuntime
	job          dvr.Job
	lease        dvr.Lease
	end          time.Time
	endAsked     time.Time // when the guide is asked for the end again
	realEnd      time.Time // of a programme that turned out shorter than planned
	userID       int64
	session      atomic.Pointer[string]
	captureUntil atomic.Int64
	offline      atomic.Bool // a standalone capture has uncheckpointed bytes
	retryRelease bool
	handedOff    bool
	handoffDelay time.Duration
	buffer       dvrOutageBuffer
	leaseSent    time.Time
	piece        mediacheck.Play
	waitFor      func(context.Context, time.Duration)

	place   atomic.Pointer[viewerPlace]            // among its viewer's streams
	running atomic.Bool                            // something of it is recorded: it keeps its places
	work    atomic.Pointer[transcode.ChannelWork]  // what the session that has just ended converted
	encoder atomic.Pointer[transcode.ChannelGrant] // its converting place while it has no session
	login   atomic.Pointer[loginLease]             // its sign-in of a pool while it has no session

	mu      sync.Mutex
	cancel  context.CancelFunc
	stopped bool
	// The lease on its job as a place (job_place.go), nil outside a cluster. lost: this
	// server could not keep it, and neither reads nor writes any more.
	hold *loginLease
	lost atomic.Bool

	accounts []string      // the provider accounts it asks for its line again (asks)
	asking   chan struct{} // closed once it has
}

func (r *dvrRecorder) requestStop() {
	r.mu.Lock()
	r.stopped = true
	cancel := r.cancel
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (r *dvrRecorder) stopRequested() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stopped
}

type dvrProgress struct {
	bytes    int64
	duration time.Duration
	capture  dvr.CaptureProgress
	gaps     int
	lastErr  string
}

func (p *dvrProgress) permissionWithdrawn() {
	const reason = "the viewer can no longer record Live TV"
	if p.lastErr != reason {
		p.gaps++
		p.lastErr = reason
	}
}

func (r *dvrRecorder) run(parent context.Context) {
	ctx, cancel := context.WithCancel(parent)
	r.mu.Lock()
	r.cancel = cancel
	stopped := r.stopped
	r.mu.Unlock()
	defer cancel()
	if r.lost.Load() {
		return
	}
	defer r.d.releaseSpace(r.job.ID)
	defer r.releaseBufferedPieces()
	defer r.endPlaces()
	s := r.d.s
	bg := context.WithoutCancel(parent)
	if stopped {
		r.cancelBeforeStart(bg)
		return
	}
	log := s.logger().With("dvrJob", r.job.ID, "channel", r.job.Programme.ChannelID)
	var user *core.User
	for ctx.Err() == nil && s.o.Now().Before(r.end) {
		var err error
		user, err = s.dvrUser(ctx, r.job.UserID)
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			if r.stopRequested() {
				r.cancelBeforeStart(bg)
			}
			return
		}
		if err == core.ErrNotFound {
			r.finishOrFail(bg, "the account that scheduled this recording is gone")
			return
		}
		log.Warn("dvr account lookup failed", "error", err)
		sent := s.o.Now()
		if err := dvrDatabaseAttempt(ctx, func(ctx context.Context) error {
			return r.leased(ctx, r.d.store.WithLease, nil)
		}); err != nil {
			if r.stopRequested() {
				r.cancelBeforeStart(bg)
			}
			return
		}
		r.leaseSent = sent
		r.wait(ctx, 5*time.Second, r.end)
	}
	if r.stopRequested() {
		r.cancelBeforeStart(bg)
		return
	}
	if ctx.Err() != nil {
		return
	}
	if !s.o.Now().Before(r.end) {
		r.finishOrFail(bg, "could not find the account in time to record")
		return
	}
	if err := s.DVRRecordAccess(ctx, user); err != nil {
		if r.stopRequested() {
			r.cancelBeforeStart(bg)
			return
		}
		if errors.Is(err, ErrDVRNotAllowed) {
			r.finishOrFail(bg, "the viewer can no longer record Live TV")
		}
		return
	}
	preflight := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := r.d.preflight(ctx, r.job); err != nil {
			return err
		}
		return ctx.Err()
	}
	rec, f, err := r.openChecked(bg, preflight)
	if r.lost.Load() {
		if f != nil {
			_ = f.Close()
		}
		return
	}
	if err != nil {
		if r.stopRequested() {
			r.cancelBeforeStart(bg)
			return
		}
		if parent.Err() != nil {
			return
		}
		var reason dvrPreflightFailure
		if errors.As(err, &reason) {
			r.finishOrFail(bg, reason.Error())
			return
		}
		if errors.Is(err, dvr.ErrLeaseLost) {
			return
		}
		if errors.Is(err, errDVRStorageBusy) || dvrDatabaseError(err) {
			r.retryRelease = true
			return
		}
		log.Warn("dvr cannot write recording", "error", err)
		if errors.Is(err, errDVRMediaUnavailable) {
			r.waitForMedia(bg, rec)
			return
		}
		r.finishOrFail(bg, "cannot open the recording file")
		return
	}
	if f == nil {
		r.finishInterrupted(bg, rec)
		return
	}
	log.Debug("dvr recording file ready", "path", rec.Path)
	prog := dvrProgress{bytes: rec.SizeBytes, duration: time.Duration(rec.DurationMS) * time.Millisecond, gaps: rec.Gaps}
	if rec.Capture != nil {
		prog.capture = *rec.Capture
	} else if prog.bytes > 0 {
		// Older partials have no source clock. Keep their bytes and resume
		// from this attempt rather than copying rewind history into them.
		prog.capture.End = s.o.Now()
	}
	if prog.bytes > 0 && rec.Capture == nil {
		prog.gaps++
	}
	writeErr := r.pull(ctx, user, f, &rec, &prog, log)
	r.endPlaces()                     // capture is over: nobody may find the recording ended and its places taken
	if r.handedOff || r.lost.Load() { // the job goes on elsewhere, or here anew
		_ = f.Close()
		return
	}
	stoppedWithBuffer := r.stopRequested() && r.buffer.bytes != 0 && errors.Is(writeErr, context.Canceled)
	if !r.buffer.until.IsZero() && (writeErr == nil || stoppedWithBuffer) {
		// Stop ends capture. Keep the buffered pieces eligible to
		// flush until their existing deadline or service shutdown.
		writeErr = r.waitForDatabase(parent, func(ctx context.Context) error {
			return r.saveOfflineProgress(ctx, user, f, &rec, prog)
		})
	}
	if parent.Err() != nil && !r.stopRequested() && !errors.Is(writeErr, ErrDVRNotAllowed) {
		away := r.databaseAway()
		if away {
			// Leave an in-progress job to the next holder, after one chance
			// to commit the held media if the database has returned.
			flush, cancel := context.WithTimeout(bg, dvrDatabaseWait)
			until, _ := flush.Deadline()
			writeErr = r.saveOfflineProgressUntil(flush, user, f, &rec, prog, until)
			cancel()
		}
		if !errors.Is(writeErr, ErrDVRNotAllowed) && (s.o.Now().Before(r.end) || writeErr != nil) {
			if !away && writeErr == nil {
				if err := dvrDatabaseAttempt(bg, func(ctx context.Context) error {
					return r.checkpoint(ctx, &rec, prog)
				}); err != nil {
					log.Warn("dvr progress save failed", "error", err)
				}
			}
			_ = f.Close()
			return
		}
	}
	// Shared-file writes were synchronous under the lease, so closing this
	// descriptor after a takeover cannot flush stale data.
	closeErr := f.Close()
	if errors.Is(writeErr, dvr.ErrLeaseLost) {
		return
	}
	if errors.Is(writeErr, errDVRWriteInterrupted) && !r.stopRequested() {
		log.Warn("dvr could not checkpoint the next piece", "error", writeErr)
		return
	}
	if writeErr != nil && r.buffer.bytes != 0 {
		prog = r.buffer.start
	} else if errors.Is(writeErr, context.Canceled) && r.stopRequested() {
		writeErr = nil
	}
	if errors.Is(writeErr, ErrDVRNotAllowed) {
		prog.permissionWithdrawn()
		writeErr = nil
	}
	if writeErr == nil {
		writeErr = closeErr
	}
	if writeErr != nil {
		prog.gaps++
		prog.lastErr = "writing the file failed"
		log.Warn("dvr write failed", "error", writeErr)
	}
	r.finish(parent, rec, prog, user)
}

// waitForMedia lets another node resume on the original volume. Once the
// window closes, keep the reservation and its checkpoint for recovery.
func (r *dvrRecorder) waitForMedia(ctx context.Context, rec dvr.Recording) {
	r.job.Reason = "cannot open the recording file"
	log := r.d.s.logger().With("dvrJob", r.job.ID)
	if r.d.s.o.Now().Before(r.end) && !r.stopRequested() {
		if err := r.updateJob(ctx); err != nil {
			log.Warn("dvr could not report missing recording file", "error", err)
		}
		return
	}
	err := r.d.store.WithLease(ctx, r.lease, 0, func(tx dvr.LeaseTx) error {
		if rec.ID != "" {
			rec.Status = dvr.JobFailed
			rec.Gaps++
			if err := tx.SaveRecording(&rec); err != nil {
				return err
			}
		}
		r.job.Status = dvr.JobFailed
		return tx.UpdateJob(&r.job)
	})
	if err != nil {
		log.Warn("dvr could not close job with missing recording file", "error", err)
		return
	}
	r.d.recordingsChanged()
}

func (r *dvrRecorder) checkpoint(ctx context.Context, rec *dvr.Recording, prog dvrProgress) error {
	saved := *rec
	err := r.leased(ctx, r.d.store.WithLease, func(tx dvr.LeaseTx) error {
		return saveDVRProgress(tx, &saved, prog)
	})
	if err == nil {
		*rec = saved
	}
	return err
}

func saveDVRProgress(tx dvr.LeaseTx, rec *dvr.Recording, prog dvrProgress) error {
	rec.SizeBytes, rec.DurationMS, rec.Gaps = prog.bytes, prog.duration.Milliseconds(), prog.gaps
	rec.Capture = &prog.capture
	return tx.SaveRecording(rec)
}

// cancelBeforeStart marks a job cancelled/skipped when a stop arrived before
// recording opened a file, or finalizes an interrupted file if resuming.
func (r *dvrRecorder) cancelBeforeStart(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, dvrDatabaseWait)
	defer cancel()
	rec, err := r.d.store.RecordingForJob(ctx, r.job.ID)
	if err == nil {
		r.finishInterrupted(ctx, rec)
		return
	}
	if !errors.Is(err, core.ErrNotFound) {
		return
	}
	if !r.job.Status.Pending() {
		return
	}
	if r.job.RuleID == "" {
		r.job.Status = dvr.JobCancelled
	} else {
		r.job.Status = dvr.JobSkipped
	}
	r.job.Reason = dvr.ReasonCancelled
	if err := r.updateJob(ctx); err != nil {
		r.d.s.logger().Warn("dvr job cancel update failed", "dvrJob", r.job.ID, "error", err)
	}
}

type dvrPreflightFailure string

func (e dvrPreflightFailure) Error() string { return string(e) }

// open resumes the job's recording, or creates its file and row.
func (r *dvrRecorder) open(ctx context.Context) (dvr.Recording, *os.File, error) {
	return r.openChecked(ctx, nil)
}

func (r *dvrRecorder) openChecked(ctx context.Context, preflight func() error) (dvr.Recording, *os.File, error) {
	dir := r.d.settings().Dir
	if dir == "" || !filepath.IsAbs(dir) {
		return dvr.Recording{}, nil, fmt.Errorf("no recordings folder is set")
	}
	var rec dvr.Recording
	err := dvrDatabaseAttempt(ctx, func(ctx context.Context) error {
		var err error
		rec, err = r.d.store.RecordingForJob(ctx, r.job.ID)
		return err
	})
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		return dvr.Recording{}, nil, err
	}
	var earlier dvr.Recording
	if r.d.separateDisk(rec) {
		earlier, rec = rec, dvr.Recording{}
	}
	fresh := rec.ID == ""
	if fresh {
		if preflight != nil {
			if err := preflight(); err != nil {
				return rec, nil, err
			}
		}
		name := dvrRelPath(r.job.Programme)
		ext := filepath.Ext(name)
		id := randomID()
		// Persist the reservation before creating anything on disk. The
		// unique name lets recovery distinguish this job's file from others.
		name = strings.TrimSuffix(name, ext) + " (" + id[:dvrFileIDLength] + ")" + ext
		rec = dvr.Recording{ID: id, UserID: r.job.UserID, JobID: r.job.ID, RuleID: r.job.RuleID, MatchKey: r.job.MatchKey, Path: filepath.Join(dir, name), Programme: r.job.Programme, Status: dvr.JobRecording}
		if earlier.ID != "" {
			rec.Gaps = 1
			earlier.Part = max(1, earlier.Part)
			rec.Part = earlier.Part + 1
			if earlier.Capture != nil {
				// A playlist with rewind also has what the first part holds.
				rec.Capture = &dvr.CaptureProgress{End: earlier.Capture.End}
			}
			// RecordingForJob sorts by creation time, including across clocks.
			rec.Created = r.d.s.o.Now().UTC()
			if rec.Created.UnixMilli() <= earlier.Created.UnixMilli() {
				rec.Created = earlier.Created.Add(time.Millisecond)
			}
		}
		if r.d.s.clustered() {
			rec.Writer = r.d.s.o.Node
		}
	}
	if !dvrInside(dir, rec.Path) {
		if dvrHasCheckpoint(rec) {
			return rec, nil, errDVRMediaUnavailable
		}
		return rec, nil, os.ErrPermission
	}
	// Commit the reservation before creating the partial file so recovery
	// can always find it if the process stops during open.
	updateJob := func(tx dvr.LeaseTx) error {
		r.job.Status, r.job.Reason, r.job.RecordingID, r.job.Node = dvr.JobRecording, "", rec.ID, r.d.holder
		return tx.UpdateJob(&r.job)
	}
	if fresh {
		err = r.leased(ctx, r.d.store.WithLease, func(tx dvr.LeaseTx) error {
			// Detach the first file and reserve the rest in one generation.
			if earlier.ID != "" {
				if err := interruptPart(tx, earlier); err != nil {
					return err
				}
			}
			if err := tx.SaveRecording(&rec); err != nil {
				return err
			}
			return updateJob(tx)
		})
		if err != nil {
			return dvr.Recording{}, nil, err
		}
	}

	var f *os.File
	sent := r.d.s.o.Now()
	err = r.leased(ctx, r.d.store.WithLease, func(tx dvr.LeaseTx) error {
		var err error
		f, err = r.openDVRFile(dir, &rec)
		if err != nil {
			return err
		}
		if !fresh {
			// On shared storage the lease moved but the file stayed put.
			if r.d.settings().PeerFiles && rec.Writer != r.d.s.o.Node {
				rec.Writer = r.d.s.o.Node
				if err := tx.SaveRecording(&rec); err != nil {
					return err
				}
			}
			return updateJob(tx)
		}
		return nil
	})
	if err == nil {
		r.leaseSent = sent
		// The reopened file now ends at its verified checkpoint. Count
		// space after trimming, so the abandoned tail cannot evict a file.
		if !fresh && f != nil && preflight != nil {
			err = preflight()
		}
	}
	if err != nil && f != nil {
		_ = f.Close()
		f = nil
	}
	return rec, f, err
}

func dvrHasCheckpoint(rec dvr.Recording) bool {
	return rec.SizeBytes > 0 || rec.DurationMS > 0 || rec.MediaPrefix != nil
}

func dvrHasReplayPoint(rec dvr.Recording) bool {
	return rec.Capture != nil || rec.MediaPrefix != nil && rec.SizeBytes == 0
}

func (r *dvrRecorder) openDVRFile(dir string, rec *dvr.Recording) (*os.File, error) {
	hasMedia := dvrHasCheckpoint(*rec)
	if !hasMedia {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		if hasMedia && os.IsNotExist(err) {
			return nil, errDVRMediaUnavailable
		}
		return nil, err
	}
	defer root.Close()
	rel, err := filepath.Rel(dir, rec.Path)
	if err != nil {
		return nil, err
	}
	final, err := checkedDVRFinalSize(root, rel, *rec)
	if err != nil || final > 0 {
		// The former process may have renamed the file before committing.
		return nil, err
	}
	partial := rel + dvrPartialSuffix
	size, err := checkedDVRFileSize(root, partial, *rec)
	if err != nil {
		return nil, err
	}
	flags := os.O_WRONLY | os.O_APPEND
	if size < 0 {
		if hasMedia {
			return nil, errDVRMediaUnavailable
		}
		if err := root.MkdirAll(filepath.Dir(rel), 0o755); err != nil {
			return nil, err
		}
		flags |= os.O_CREATE | os.O_EXCL
	}
	var f *os.File
	if size > 0 && (rec.Capture == nil || rec.Capture.TSClock == nil) {
		// Older partial files have no saved packet clock. Read their tail if
		// possible, while retaining access to a write-only recording volume.
		f, _ = root.OpenFile(partial, os.O_RDWR|os.O_APPEND, 0o644)
	}
	if f == nil {
		f, err = root.OpenFile(partial, flags, 0o644)
	}
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() != max(size, 0) {
		_ = f.Close()
		return nil, errDVRMediaUnavailable
	}
	if dvrHasReplayPoint(*rec) && info.Size() > rec.SizeBytes {
		// Replay bytes written before the source checkpoint committed.
		file := dvrAppend{dvrAppendFile: f, check: r.checkFileLease}
		if err := file.Truncate(rec.SizeBytes); err != nil {
			_ = f.Close()
			return nil, err
		}
	} else {
		rec.SizeBytes = info.Size()
	}
	return f, nil
}

// A final file with data must match the checkpoint. An empty final
// does not establish ownership and may be replaced by a verified partial.
func checkedDVRFinalSize(root *os.Root, path string, rec dvr.Recording) (int64, error) {
	size, err := recordingFileSize(root, path)
	if err != nil || size <= 0 {
		return size, err
	}
	return validateDVRFileSize(root, path, size, rec)
}

// checkedDVRFileSize checks the checkpoint before any append or rename.
// Older reservations use their unique pathname and recorded byte count.
func checkedDVRFileSize(root *os.Root, path string, rec dvr.Recording) (int64, error) {
	size, err := recordingFileSize(root, path)
	if err != nil || size < 0 {
		return size, err
	}
	return validateDVRFileSize(root, path, size, rec)
}

var readDVRMediaPrefix = io.ReadFull

func validateDVRFileSize(root *os.Root, path string, size int64, rec dvr.Recording) (int64, error) {
	if size < rec.SizeBytes || (size == 0 && rec.DurationMS > 0) {
		return 0, errDVRMediaUnavailable
	}
	if rec.MediaPrefix != nil && size > 0 {
		n := rec.MediaPrefix.Size
		if n <= 0 || n > dvrMediaPrefixSize || int64(n) > size {
			return 0, errDVRMediaUnavailable
		}
		file, err := root.Open(path)
		if err != nil {
			return 0, err
		}
		defer file.Close()
		data := make([]byte, n)
		if _, err := readDVRMediaPrefix(file, data); err != nil {
			return 0, err
		}
		sum := sha256.Sum256(data)
		if hex.EncodeToString(sum[:]) != rec.MediaPrefix.Hash {
			return 0, errDVRMediaUnavailable
		}
	}
	return size, nil
}

// windowEnd is when the recording ends. On an own channel a programme runs as long
// as its file, which can be learned while it is on: the recording ends at its real
// end, too, plus the viewer's margin.
func (r *dvrRecorder) windowEnd() time.Time {
	recorded := r.job.Programme
	c, now := Channel{ID: recorded.ChannelID}, r.d.s.o.Now()
	if now.Before(r.endAsked) || !r.d.s.PlanMoves(c.ID) {
		return r.end // a provider's channel, or a plan that never moved
	}
	r.endAsked = now.Add(10 * time.Second)
	var found *Programme
	for _, p := range r.d.s.virtualProgrammes(c, recorded.Start.Add(-2*time.Hour), recorded.End.Add(2*time.Hour), "guide") {
		if p.Item.Slate != "" || dvr.EpisodeKey(dvrProgramme(p, "")) != dvr.EpisodeKey(recorded) && p.ID != recorded.ID {
			continue
		}
		if found == nil || p.Start.Sub(recorded.Start).Abs() < found.Start.Sub(recorded.Start).Abs() {
			found = &p
		}
	}
	if found != nil {
		r.realEnd = found.End
		if !found.titleEnd.IsZero() {
			r.realEnd = found.titleEnd // commercials follow it
		}
		r.end = r.realEnd.Add(r.job.PostPad)
	}
	return r.end
}

// programmeEnd is where a whole recording of the programme has its last picture.
func (r *dvrRecorder) programmeEnd() time.Time {
	if end := r.job.Programme.End; r.realEnd.IsZero() || end.Before(r.realEnd) {
		return end
	}
	return r.realEnd
}

// pull copies segments until the window ends or the job is stopped.
// It retries stream failures and returns on write failure or lease loss.
func (r *dvrRecorder) pull(ctx context.Context, user *core.User, f *os.File, rec *dvr.Recording, prog *dvrProgress, log interface {
	Warn(string, ...any)
}) error {
	s := r.d.s
	bg := context.WithoutCancel(ctx)
	windowStart, _ := r.job.Window()
	if prog.bytes > 0 && prog.capture.TSClock == nil {
		prog.capture.TSClock = readDVRTransportTail(f, prog.bytes)
	}
	sessionID, variant, lastMap := "", "", ""
	var lastSeq, lastSpan int64
	haveLast := false
	lastNew := s.o.Now()
	failures := 0
	leaseAt := s.o.Now()
	closeSession := func() {
		if sessionID != "" {
			r.session.Store(nil)
			_ = s.Stop(bg, sessionID, user)
			sessionID = ""
			r.holdEncoder(ctx)
		}
	}
	r.running.Store(prog.duration > 0)
	defer closeSession()
	// A stream that dropped left a hole where the pieces go on, and they count
	// it. Where none follow, the hole is all of the rest.
	dropped := false
	defer func() {
		if dropped && r.windowEnd().Sub(prog.capture.End) > dvrClockPrecision {
			prog.gaps++
		}
	}()
	refusal := "" // of the last try, said once
	var blockedSince time.Time
	mediaCtx := ctx
	var cancelGrace context.CancelFunc
	for mediaCtx.Err() == nil {
		now := s.o.Now()
		end := r.windowEnd()
		r.captureUntil.Store(end.UnixNano())
		waitUntil := end
		ending := !now.Before(end)
		if ending {
			waitUntil = end.Add(2 * prog.capture.Target)
			if sessionID == "" || !prog.capture.End.Before(end) || !now.Before(waitUntil) {
				return nil
			}
			if cancelGrace == nil {
				mediaCtx, cancelGrace = context.WithTimeout(ctx, waitUntil.Sub(now))
				defer cancelGrace()
			}
		}
		held := rec.Capture != nil
		if r.buffer.expired(now) {
			return errDVRWriteInterrupted
		}
		if until := r.buffer.until; !until.IsZero() && until.Before(waitUntil) {
			waitUntil = until
		}
		if r.databaseAway() && !now.Before(leaseAt) {
			if err := r.saveOfflineProgress(bg, user, f, rec, *prog); err != nil {
				if !dvrDatabaseError(err) {
					return err
				}
				leaseAt = now.Add(3 * time.Second)
			} else {
				leaseAt = now
			}
		}
		if r.buffer.full {
			r.wait(mediaCtx, time.Second, waitUntil)
			continue
		}
		if !r.databaseAway() && now.Sub(leaseAt) >= dvrLeaseFor/4 {
			if err := r.recordDatabase(ctx, held, func(ctx context.Context) error { return s.DVRRecordAccess(ctx, user) }); err != nil {
				return err
			}
			// Checkpoint the size so storage limits see this recording.
			written := prog.bytes - rec.SizeBytes
			if err := r.recordDatabase(bg, held, func(ctx context.Context) error {
				return r.checkpoint(ctx, rec, *prog)
			}); err != nil {
				log.Warn("dvr progress save failed", "error", err)
				return err
			}
			leaseAt = now
			if !r.databaseAway() {
				r.leaseSent = now
			}
			var full bool
			err := r.recordDatabase(bg, held, func(ctx context.Context) error {
				var err error
				full, err = r.d.diskFull(ctx, r.job.ID, written)
				return err
			})
			if err != nil {
				return err
			}
			if full {
				prog.lastErr = "the disk filled up"
				prog.gaps++
				return nil
			}
		}
		if sessionID == "" {
			// A resumed job has no session until this attempt tunes again.
			if r.job.Status == dvr.JobRecording {
				if err := r.waitForTuner(bg, held); err != nil {
					return err
				}
			}
			caps := dvrCaps
			caps.ClientID = "ether-dvr-" + r.job.ID + "-" + r.lease.Generation
			info, err := r.d.tune(context.WithValue(ctx, dvrTuneKey{}, r), user, r.job.Programme.ChannelID, caps, caps.ClientID)
			r.asked()
			if err != nil {
				r.holdEncoder(ctx)
				again := 10 * time.Second
				if ctx.Err() == nil {
					prog.lastErr = "could not tune the channel"
					if said := err.Error(); said != refusal {
						log.Warn("dvr tune failed", "error", err)
						refusal = said
					}
					if errors.Is(err, core.ErrStreamLimit) && !errors.Is(err, ErrProviderBusy) {
						again = time.Second // it asks nobody else, and begins as soon as its viewer stops
					}
					if errors.Is(err, core.ErrStreamLimit) || errors.Is(err, transcode.ErrTooManyTranscodes) {
						prog.lastErr = noTunerAvailable
						if blockedSince.IsZero() {
							blockedSince = s.o.Now()
						}
						if err := r.tryHandoff(ctx, f, *rec, *prog, blockedSince); err != nil || r.handedOff {
							return err
						}
						if err := r.waitForTuner(bg, held); err != nil {
							return err
						}
					}
				}
				r.wait(ctx, again, end)
				continue
			}
			blockedSince, r.handoffDelay = time.Time{}, 0
			sessionID, variant, lastMap, lastNew, failures = info.ID, "", "", now, 0
			s.inputRelay.taps.dropLine(r.job.ID)
			r.dropLogin()
			r.giveEncoder()
			r.work.Store(nil)
			haveLast = false
			r.publishSession(info.ID)
			r.job.Status, r.job.Reason = dvr.JobRecording, ""
			if err := r.recordDatabase(bg, held, r.updateJob); err != nil {
				log.Warn("dvr recording state update failed", "error", err)
				return err
			}
		}
		pl, err := r.playlist(mediaCtx, user, sessionID, &variant)
		if err != nil {
			if ending {
				return nil // keep the existing input, and never retune for the tail
			}
			failures++
			if errors.Is(err, core.ErrNotFound) {
				failures = 3 // it is gone
			}
			if failures >= 3 || now.Sub(lastNew) > dvrStall {
				if ctx.Err() == nil {
					prog.lastErr = "the stream stopped: " + err.Error()
					dropped = prog.bytes > 0
				}
				closeSession()
				continue
			}
			r.wait(ctx, 2*time.Second, waitUntil)
			continue
		}
		for _, seg := range pl.segments {
			if seg.duration <= 0 || seg.start.IsZero() || (haveLast && seg.n <= lastSeq) {
				continue
			}
			segEnd := seg.start.Add(seg.duration)
			if !segEnd.After(windowStart) || !seg.start.Before(end) {
				continue
			}
			watermark := prog.capture.End
			sameSpan := haveLast && seg.span == lastSpan
			// Sequence and discontinuity numbers are local to the tune.
			// Across tunes or spans, skip whole fragments that would
			// replay captured time. Inside a span, allow HLS rounding.
			head := watermark
			if sameSpan && seg.n == lastSeq+1 {
				head = head.Add(-dvrClockPrecision)
			}
			if !segEnd.After(watermark) || seg.start.Before(head) {
				continue
			}
			data, err := r.segment(mediaCtx, user, sessionID, seg)
			if err != nil || len(data) == 0 {
				break
			}
			var init []byte
			if seg.init != "" && (!sameSpan || seg.init != lastMap) {
				init, err = r.resource(mediaCtx, user, sessionID, seg.init)
				if err != nil || len(init) == 0 {
					break
				}
			}
			if mediaCtx.Err() != nil {
				return nil
			}
			next := *prog
			data, next.capture.TSClock = dvrTransportPiece(data, seg.duration, prog.capture.TSClock, !sameSpan || seg.n != lastSeq+1)
			next.bytes += int64(len(init)) + int64(len(data))
			next.duration += seg.duration
			next.capture.End = segEnd
			next.capture.Target = max(next.capture.Target, pl.target, seg.duration)
			from := latestDVRTime(latestDVRTime(seg.start, watermark), r.job.Programme.Start)
			to := segEnd
			if r.job.Programme.End.Before(to) {
				to = r.job.Programme.End
			}
			next.capture.Coverage += max(0, to.Sub(from))
			if (sameSpan && seg.n > lastSeq+1) || (prog.bytes > 0 && !watermark.IsZero() && seg.start.Sub(watermark) > dvrClockPrecision) {
				next.gaps++
			}
			// Fetch both objects before taking the lease. Checkpoint the
			// source boundary in the same fence as the file append.
			if prog.bytes == 0 {
				// Persist the identity before writing the first fragment so
				// another node can verify media left by an interrupted write.
				first := data
				if len(init) > 0 {
					first = init
				}
				n := min(len(first), dvrMediaPrefixSize)
				sum := sha256.Sum256(first[:n])
				rec.MediaPrefix = &dvr.MediaPrefix{Size: n, Hash: hex.EncodeToString(sum[:])}
				if err := retryDVRPostgresWrite(ctx, func(bool) error {
					return dvrDatabaseAttempt(bg, func(ctx context.Context) error {
						return r.d.store.WithLease(ctx, r.lease, 0, func(tx dvr.LeaseTx) error {
							return tx.SaveRecording(rec)
						})
					})
				}); err != nil {
					return r.interruptDatabase(err)
				}
			}

			if err := r.appendWithLease(ctx, f, rec, *prog, next, init, data); err != nil {
				if errors.Is(err, errDVRBufferFull) {
					if prog.lastErr != dvrAwayTooLong {
						log.Warn("dvr cannot hold more of the programme while the database is away")
						prog.lastErr = dvrAwayTooLong
						prog.gaps++
					}
					break
				}
				if mediaCtx.Err() != nil && errors.Is(err, mediaCtx.Err()) {
					return nil
				}
				return err
			}
			*prog = next
			lastSeq, lastSpan, lastMap, haveLast = seg.n, seg.span, seg.init, true
			lastNew, failures, dropped = s.o.Now(), 0, false
			r.running.Store(true)
		}
		if ending && !prog.capture.End.Before(end) {
			return nil
		}
		if s.o.Now().Sub(lastNew) > dvrStall {
			if ending {
				return nil
			}
			prog.lastErr = "the stream stalled"
			dropped = prog.bytes > 0
			closeSession()
			continue
		}
		pause := pl.target / 2
		if pause < time.Second {
			pause = time.Second
		}
		if pause > 3*time.Second {
			pause = 3 * time.Second
		}
		r.wait(mediaCtx, pause, waitUntil)
	}
	return nil
}

const waitingForTuner = "waiting for a tuner"
const dvrAwayTooLong = "the database was away too long to hold all of the programme"
const noTunerAvailable = "no tuner became available"

// Retry only when PostgreSQL has confirmed that the transaction rolled back.
func retryDVRPostgresWrite(ctx context.Context, write func(retry bool) error) error {
	const attempts = 12
	for attempt := 1; ; attempt++ {
		err := write(attempt > 1)
		var pg interface{ SQLState() string }
		if !errors.As(err, &pg) || pg.SQLState() != "40P01" && pg.SQLState() != "40001" {
			return err
		}
		if attempt == attempts || ctx.Err() != nil {
			// Leave the last checkpoint for the next attempt to reopen.
			return fmt.Errorf("%w: %w", errDVRWriteInterrupted, err)
		}
	}
}

func (r *dvrRecorder) waitForTuner(ctx context.Context, held bool) error {
	if r.job.Status == dvr.JobConflict && r.job.Reason == waitingForTuner {
		return nil
	}
	r.job.Status, r.job.Reason = dvr.JobConflict, waitingForTuner
	if err := r.recordDatabase(ctx, held, r.updateJob); err != nil {
		r.d.s.logger().Warn("dvr tuner wait update failed", "dvrJob", r.job.ID, "error", err)
		return err
	}
	return nil
}

func latestDVRTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

func (r *dvrRecorder) wait(ctx context.Context, d time.Duration, end time.Time) {
	if left := end.Sub(r.d.s.o.Now()); left < d {
		d = max(left, 0)
	}
	if r.waitFor != nil {
		r.waitFor(ctx, d)
		return
	}
	t := r.d.s.newTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// finish publishes the file and closes both rows while holding the lease.
func (r *dvrRecorder) finish(ctx context.Context, rec dvr.Recording, prog dvrProgress, user *core.User) {
	if r.d.separateDisk(rec) {
		r.leavePart(ctx, rec)
		return
	}
	log := r.d.s.logger().With("dvrJob", r.job.ID)
	dir := r.d.settings().Dir
	if !dvrInside(dir, rec.Path) {
		if dvrHasCheckpoint(rec) {
			r.waitForMedia(ctx, rec)
			return
		}
		r.fail(ctx, "the file is outside the recordings folder")
		return
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		if dvrHasCheckpoint(rec) {
			r.waitForMedia(ctx, rec)
			return
		}
		// Open can fail before the directory was created. Leave the
		// reservation intact so recovery can still find any media.
		r.fail(ctx, "cannot open the recordings folder")
		return
	}
	defer root.Close()
	rel, err := filepath.Rel(dir, rec.Path)
	if err != nil {
		r.fail(ctx, "cannot find the recording file")
		return
	}
	expected := rec
	expected.SizeBytes = max(rec.SizeBytes, prog.bytes)
	publishFile := func() error {
		// If a prior attempt renamed the file but could not commit, use
		// that file if it contains data. An empty final can be replaced
		// by a recoverable partial.
		final, err := checkedDVRFinalSize(root, rel, expected)
		if err != nil {
			return err
		}
		if final > 0 {
			prog.bytes = final
		} else {
			partial := rel + dvrPartialSuffix
			size, err := checkedDVRFileSize(root, partial, expected)
			if err != nil {
				return err
			}
			if size < 0 && dvrHasCheckpoint(expected) {
				return errDVRMediaUnavailable
			}
			if r.d.s.clustered() && dvrHasReplayPoint(rec) && size > expected.SizeBytes {
				file, err := root.OpenFile(partial, os.O_WRONLY, 0)
				if err != nil {
					return err
				}
				if err := r.checkFileLease(); err != nil {
					_ = file.Close()
					return err
				}
				trimErr := file.Truncate(expected.SizeBytes)
				if err := errors.Join(trimErr, file.Close()); err != nil {
					return err
				}
				size = expected.SizeBytes
			}
			prog.bytes = max(size, 0)
			if size > 0 {
				if err := r.checkFileLease(); err != nil {
					return err
				}
				if err := root.Rename(partial, rel); err != nil {
					return err
				}
			} else if size == 0 {
				if err := r.checkFileLease(); err != nil {
					return err
				}
				if err := root.Remove(partial); err != nil {
					return err
				}
			}
		}
		if prog.bytes == 0 && final == 0 {
			if err := r.checkFileLease(); err != nil {
				return err
			}
			return root.Remove(rel)
		}
		return nil
	}
	publish := func(tx dvr.LeaseTx, fileIO dvrFileStep) error {
		if err := fileIO(publishFile); err != nil {
			return err
		}
		if prog.bytes == 0 {
			if err := tx.DeleteRecording(rec.ID); err != nil {
				return err
			}
			if r.stopRequested() {
				r.job.Status, r.job.Reason, r.job.RecordingID = dvr.JobCancelled, dvr.ReasonCancelled, ""
				if r.job.RuleID != "" {
					r.job.Status = dvr.JobSkipped
				}
				return tx.UpdateJob(&r.job)
			}
			reason := prog.lastErr
			if reason == "" {
				reason = "no video was received"
			}
			r.job.Status, r.job.Reason, r.job.RecordingID = dvr.JobFailed, reason, ""
			return tx.UpdateJob(&r.job)
		}
		status, reason := dvr.JobCompleted, ""
		now := r.d.s.o.Now()
		switch {
		case prog.lastErr != "" && prog.gaps > 0:
			status, reason = dvr.JobPartial, prog.lastErr
		case prog.gaps > 0:
			status, reason = dvr.JobPartial, "the stream dropped and was tuned again"
		case r.stopRequested() && now.Before(r.programmeEnd().Add(-time.Minute)):
			status, reason = dvr.JobPartial, "stopped early"
		case prog.capture.Coverage == 0 || prog.capture.Coverage+prog.capture.Target+dvrClockPrecision < r.programmeEnd().Sub(r.job.Programme.Start):
			status, reason = dvr.JobPartial, "some of the programme was missed"
			if prog.lastErr != "" {
				reason = prog.lastErr
			}
		}
		rec.Status, rec.SizeBytes, rec.DurationMS, rec.Gaps = status, prog.bytes, prog.duration.Milliseconds(), prog.gaps
		rec.Capture = nil
		if err := tx.SaveRecording(&rec); err != nil {
			return err
		}
		r.job.Status, r.job.Reason, r.job.RecordingID = status, reason, rec.ID
		return tx.UpdateJob(&r.job)
	}
	local := !r.d.s.clustered() && expected.Capture != nil
	withLease := r.d.store.WithLease
	if local {
		withLease = r.d.store.RenewOwnedLease
	}
	stopping := r.stopRequested()
	attempt := func(ctx context.Context) error {
		return dvrFileDatabaseAttempt(ctx, time.Time{}, func(ctx context.Context, fileIO dvrFileStep) error {
			if stopping && r.checkFileLease() != nil {
				// A stopped recorder can renew only its own attempt.
				// Commit that renewal before touching the file.
				sent := r.d.s.o.Now()
				if err := r.leased(ctx, r.d.store.RenewOwnedLease, nil); err != nil {
					return err
				}
				r.leaseSent = sent
			}
			if local && user != nil && r.offline.Load() {
				if err := r.d.s.DVRRecordAccess(ctx, user); errors.Is(err, ErrDVRNotAllowed) {
					prog.permissionWithdrawn()
				} else if err != nil {
					return err
				}
			}
			return r.leased(ctx, withLease, func(tx dvr.LeaseTx) error {
				return publish(tx, fileIO)
			})
		})
	}
	if (local || stopping) && ctx.Err() == nil {
		err = r.waitForDatabase(ctx, attempt)
	} else {
		err = attempt(ctx)
	}
	if errors.Is(err, errDVRMediaUnavailable) {
		r.waitForMedia(ctx, rec)
		return
	}
	if err != nil {
		log.Warn("dvr finalization failed", "error", err)
		return
	}
	r.retryRelease = false
	if r.job.Status == dvr.JobCancelled || r.job.Status == dvr.JobSkipped {
		r.d.recordingsChanged()
		return
	}
	if r.job.Status == dvr.JobFailed {
		log.Warn("dvr recording failed", "reason", r.job.Reason)
		return
	}
	log.Info("dvr recording finished", "status", rec.Status, "bytes", rec.SizeBytes, "gaps", prog.gaps, "path", rec.Path)
	r.d.recordingsChanged()
	// A new recording is what makes "keep the latest N" drop an older one.
	if rec.RuleID != "" {
		if rule, err := r.d.store.Rule(ctx, rec.RuleID); err == nil {
			if err := r.d.applyRuleRetention(ctx, rule); err != nil && ctx.Err() == nil {
				log.Warn("dvr retention failed", "rule", rule.ID, "error", err)
			}
		}
	}
}

// recordingFileSize returns -1 for a missing file, including paths reserved
// by older versions whose names the filesystem could never create.
func recordingFileSize(root *os.Root, path string) (int64, error) {
	info, err := root.Lstat(path)
	if os.IsNotExist(err) || errors.Is(err, syscall.ENAMETOOLONG) {
		return -1, nil
	}
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() {
		return 0, os.ErrPermission
	}
	return info.Size(), nil
}

func (r *dvrRecorder) finishInterrupted(ctx context.Context, rec dvr.Recording) {
	r.finish(ctx, rec, dvrProgress{
		duration: time.Duration(rec.DurationMS) * time.Millisecond,
		gaps:     rec.Gaps + 1, lastErr: "the server stopped during the recording",
	}, nil)
}

func (r *dvrRecorder) finishOrFail(ctx context.Context, reason string) {
	rec, err := r.d.store.RecordingForJob(ctx, r.job.ID)
	switch {
	case err == nil:
		r.finish(ctx, rec, dvrProgress{
			duration: time.Duration(rec.DurationMS) * time.Millisecond,
			gaps:     rec.Gaps + 1, lastErr: reason,
		}, nil)
	case errors.Is(err, core.ErrNotFound):
		r.fail(ctx, reason)
	default:
		r.d.s.logger().Warn("dvr recording lookup failed", "dvrJob", r.job.ID, "error", err)
	}
}

func (r *dvrRecorder) updateJob(ctx context.Context) error {
	return r.leased(ctx, r.d.store.WithLease, func(tx dvr.LeaseTx) error {
		return tx.UpdateJob(&r.job)
	})
}

func (r *dvrRecorder) fail(ctx context.Context, reason string) {
	r.job.Status, r.job.Reason = dvr.JobFailed, reason
	if err := r.updateJob(ctx); err != nil {
		r.d.s.logger().Warn("dvr job update failed", "dvrJob", r.job.ID, "error", err)
		return
	}
	r.d.s.logger().Warn("dvr recording failed", "dvrJob", r.job.ID, "reason", reason)
}

// dvrResponse captures an in-process session response.
type dvrResponse struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (w *dvrResponse) Header() http.Header { return w.header }
func (w *dvrResponse) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
}
func (w *dvrResponse) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.body.Write(p)
}

func (r *dvrRecorder) call(ctx context.Context, id, path string, serve func(http.ResponseWriter, *http.Request)) ([]byte, error) {
	timeout := 15 * time.Second
	if until := r.buffer.until; !until.IsZero() {
		timeout = min(timeout, until.Sub(r.d.s.o.Now()))
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://ether-dvr.invalid"+path, nil)
	if err != nil {
		return nil, err
	}
	req.RemoteAddr = "127.0.0.1:0"
	w := &dvrResponse{header: http.Header{}}
	s := r.d.s
	keeper := mediacheck.Keeper{
		Down: func() bool { return r.databaseAway() || s.o.Database.Down() },
		// While the guard on its job holds, no other server can have the recording.
		Alone: func() bool { return !s.clustered() || r.hold != nil && r.hold.mayRead() }, Now: s.o.Now, Window: LoginPlaceFor,
		Reach: s.o.DB.PingContext,
	}
	if !keeper.Serve(http.HandlerFunc(serve), w, req, &r.piece, id, false) {
		serve(w, req)
	}
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if w.status != http.StatusOK {
		return nil, fmt.Errorf("session answered %d", w.status)
	}
	return w.body.Bytes(), nil
}

func (r *dvrRecorder) playlist(ctx context.Context, user *core.User, id string, variant *string) (dvrPlaylist, error) {
	s := r.d.s
	var body []byte
	var err error
	if *variant != "" {
		body, err = r.resource(ctx, user, id, *variant)
	} else {
		body, err = r.call(ctx, id, "/livetv/sessions/"+id+"/0/index.m3u8", func(w http.ResponseWriter, req *http.Request) { s.ServePlaylist(w, req, id, user) })
	}
	if err != nil {
		return dvrPlaylist{}, err
	}
	pl := parseDVRPlaylist(string(body))
	if pl.variant != "" && *variant == "" {
		*variant = pl.variant
		return r.playlist(ctx, user, id, variant)
	}
	return pl, nil
}

func (r *dvrRecorder) resource(ctx context.Context, user *core.User, id, name string) ([]byte, error) {
	s := r.d.s
	return r.call(ctx, id, "/livetv/sessions/"+id+"/0/resource/"+name, func(w http.ResponseWriter, req *http.Request) { s.ServeResource(w, req, id, name, user) })
}

func (r *dvrRecorder) segment(ctx context.Context, user *core.User, id string, seg dvrSegment) ([]byte, error) {
	s := r.d.s
	return r.call(ctx, id, "/livetv/sessions/"+id+"/0/relay/"+strconv.FormatInt(seg.n, 10)+seg.ext, func(w http.ResponseWriter, req *http.Request) { s.ServeRelaySegment(w, req, id, int(seg.n), user) })
}

type dvrSegment struct {
	n        int64
	start    time.Time
	duration time.Duration
	span     int64
	init     string
	ext      string
}

type dvrPlaylist struct {
	target   time.Duration
	variant  string
	segments []dvrSegment
}

// parseDVRPlaylist uses the same timing, map and discontinuity metadata as
// the relay. Resolve media objects through the session's own routes only.
func parseDVRPlaylist(body string) dvrPlaylist {
	media := parseHLSMedia([]byte(body), nil)
	pl := dvrPlaylist{target: media.target}
	if media.master {
		for _, seg := range media.segs {
			if pl.variant = dvrResourceName(seg.url); pl.variant != "" {
				break
			}
		}
		return pl
	}
	span := media.disc
	for _, seg := range media.segs {
		if seg.disc {
			span++
		}
		if n, ok := dvrSegmentNumber(seg.url); ok {
			pl.segments = append(pl.segments, dvrSegment{
				n: n, start: seg.pdt, duration: seg.dur, span: span,
				init: dvrResourceName(seg.mapURI), ext: filepath.Ext(dvrStripQuery(seg.url)),
			})
		}
	}
	return pl
}

func dvrStripQuery(uri string) string {
	if i := strings.IndexAny(uri, "?#"); i >= 0 {
		uri = uri[:i]
	}
	return uri
}

func dvrSegmentNumber(uri string) (int64, bool) {
	uri = dvrStripQuery(uri)
	i := strings.LastIndex(uri, "relay/")
	if i < 0 {
		return 0, false
	}
	n, ok := transcode.ParseSegmentName(uri[i+len("relay/"):])
	if !ok || n < 0 {
		return 0, false
	}
	return int64(n), true
}

func dvrResourceName(uri string) string {
	uri = dvrStripQuery(uri)
	i := strings.LastIndex(uri, "resource/")
	if i < 0 {
		return ""
	}
	name := uri[i+len("resource/"):]
	if un, err := url.PathUnescape(name); err == nil {
		name = un
	}
	return name
}
