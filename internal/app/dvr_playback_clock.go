package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/kindstream"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
)

const (
	recordingClockProbe       = "?clock=auto"
	recordingClockHeader      = "X-Ether-Recording-Clock"
	recordingClockScanVersion = 2
)

var recordingClockSlots = make(chan struct{}, 1)

func recordingClockVersion(info os.FileInfo) string {
	return fmt.Sprintf("%d-%d-%d", recordingClockScanVersion, info.Size(), info.ModTime().UnixNano())
}

func knownRecordingClock(rec dvr.Recording, info os.FileInfo) *dvr.RecordingClock {
	if c := rec.ClockRepair; rec.Gaps > 0 && c != nil && c.ScanVersion == recordingClockScanVersion && c.Size == info.Size() && c.MTime == info.ModTime().UnixNano() {
		return c
	}
	return nil
}

func (l *dvrLibrary) playbackClock(ctx context.Context, rec dvr.Recording, info os.FileInfo) *dvr.RecordingClock {
	if rec.Gaps == 0 || rec.DurationMS <= 0 {
		return nil
	}
	if known := knownRecordingClock(rec, info); known != nil {
		return known
	}
	key := rec.ID + "/" + recordingClockVersion(info)
	return l.awaitRecordingClock(ctx, key, func() (any, error) {
		scan, done, ok := l.a.background.Enter(context.Background())
		if !ok {
			return nil, context.Canceled
		}
		defer done()
		select {
		case recordingClockSlots <- struct{}{}:
			defer func() { <-recordingClockSlots }()
		case <-scan.Done():
			return nil, scan.Err()
		}
		file, current, err := openDVRPlaybackFile(l.a.liveTVDVRSettings().Dir, rec.Path)
		if err != nil {
			return nil, err
		}
		defer file.Close()
		if !os.SameFile(info, current) || recordingClockVersion(info) != recordingClockVersion(current) {
			return nil, nil
		}
		probe := &recordingClockReader{ctx: scan, file: file, waits: &l.clockWaits, key: key}
		spans, err := livetv.FindDVRClockSpans(probe, info.Size(), time.Duration(rec.DurationMS)*time.Millisecond, rec.Gaps)
		unclear := errors.Is(err, livetv.ErrUnclearDVRClock)
		if err != nil && !unclear {
			return nil, err
		}
		if err := scan.Err(); err != nil {
			return nil, err
		}
		if current, err = file.Stat(); err != nil || recordingClockVersion(info) != recordingClockVersion(current) {
			return nil, err
		}
		clock := &dvr.RecordingClock{Size: info.Size(), MTime: info.ModTime().UnixNano(),
			ScanVersion: recordingClockScanVersion, Unclear: unclear, Spans: spans}
		write, cancel := context.WithTimeout(scan, time.Second)
		defer cancel()
		return clock, l.store.SaveRecordingClock(write, rec, *clock)
	})
}

func (l *dvrLibrary) awaitRecordingClock(ctx context.Context, key string, scan func() (any, error)) *dvr.RecordingClock {
	if ctx.Err() != nil {
		return nil
	}
	l.clockWaits.add(key, 1)
	defer l.clockWaits.add(key, -1)
	result := l.clocks.DoChan(key, scan)
	select {
	case answer := <-result:
		if clock, ok := answer.Val.(*dvr.RecordingClock); answer.Err == nil && ok {
			return clock
		}
	case <-ctx.Done():
	}
	return nil
}

// The scan outlives its callers. Their per-file count only controls the pace.
type recordingClockWaiters struct {
	mu     sync.Mutex
	counts map[string]int
	joined chan struct{} // wakes a paced read so it can check for its own callers
}

func (w *recordingClockWaiters) add(key string, delta int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	count := w.counts[key] + delta
	if count == 0 {
		delete(w.counts, key)
		return
	}
	if w.counts == nil {
		w.counts = make(map[string]int)
	}
	w.counts[key] = count
	if delta > 0 && count == 1 && w.joined != nil {
		close(w.joined)
		w.joined = nil
	}
}

// nextJoin returns nil if a caller is already waiting on this scan.
func (w *recordingClockWaiters) nextJoin(key string) <-chan struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.counts[key] != 0 {
		return nil
	}
	if w.joined == nil {
		w.joined = make(chan struct{})
	}
	return w.joined
}

// Background reads leave a gap of at least 35 ms. An active playback can
// use those reads immediately, even when it joins a scan already in progress.
type recordingClockReader struct {
	ctx   context.Context
	file  io.ReaderAt
	waits *recordingClockWaiters
	key   string
	next  time.Time
}

func (r *recordingClockReader) ReadAt(p []byte, off int64) (int, error) {
	if wait := time.Until(r.next); wait > 0 {
		if err := r.pause(wait); err != nil {
			return 0, err
		}
	}
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := r.file.ReadAt(p, off)
	r.next = time.Now().Add(35 * time.Millisecond)
	return n, err
}

func (r *recordingClockReader) pause(wait time.Duration) error {
	joined := r.waits.nextJoin(r.key)
	if joined == nil {
		return nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for joined != nil {
		select {
		case <-timer.C:
			return nil
		case <-r.ctx.Done():
			return r.ctx.Err()
		case <-joined:
			joined = r.waits.nextJoin(r.key)
		}
	}
	return nil
}

type dvrClockByteSource struct {
	kindstream.ByteSource
	repaired    io.ReaderAt
	resumeLimit time.Duration
}

func (s *dvrClockByteSource) ReadAt(p []byte, off int64) (int, error) {
	return s.repaired.ReadAt(p, off)
}

func (s *dvrClockByteSource) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	if reader, ok := s.repaired.(core.ContextReaderAt); ok {
		return reader.ReadAtContext(ctx, p, off)
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return s.ReadAt(p, off)
}

func (s *dvrClockByteSource) PlaybackPositionLimit() time.Duration { return s.resumeLimit }

func (l *dvrLibrary) wrapLocalRecording(ctx context.Context, source core.PlayableSource, file kindstream.ByteSource, info os.FileInfo) kindstream.ByteSource {
	id, probe := strings.CutSuffix(source.URL, recordingClockProbe)
	if !probe {
		return file
	}
	read, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	rec, err := l.store.Recording(read, id)
	if err != nil || rec.Path != source.Path || rec.Status != dvr.JobCompleted && rec.Status != dvr.JobPartial {
		return file
	}
	if clock := l.playbackClock(read, rec, info); clock != nil && len(clock.Spans) != 0 {
		return &dvrClockByteSource{ByteSource: file, repaired: livetv.DVRClockReader(file, info.Size(), clock.Spans),
			resumeLimit: time.Duration(rec.DurationMS) * time.Millisecond}
	}
	return file
}
