package transcode

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// The normal preview queue owns one job per release. Fan out only within
// that job, under the same background playback permit and read budgets.
func (t *Thumbnails) generateSeekSheet(ctx context.Context, src core.TrickplaySource, toneMapped bool) {
	start := src.Request.Start - src.Request.Start%t.interval
	end := min(src.Info.Duration, start+time.Duration(min(src.Request.Slots, maxPreviewWindowSlots))*t.interval)
	targets := make(chan time.Duration, maxPreviewWindowSlots)
	t.mu.Lock()
	entry := t.entries[src.ReleaseID]
	for _, at := range seekSheetTargets(start, end, t.interval) {
		if len(entry.frames[at]) == 0 {
			targets <- at
		}
	}
	t.mu.Unlock()
	close(targets)
	if len(targets) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, min(t.frameTimeout, 1350*time.Millisecond))
	defer cancel()
	if t.waitForPlayback != nil {
		ready, release, err := t.waitForPlayback(ctx)
		if err != nil {
			return
		}
		defer release()
		ctx = ready
	}

	var lut string
	if toneMapped {
		dir, err := os.MkdirTemp("", "ether-seek-sheet-")
		if err != nil {
			return
		}
		defer os.RemoveAll(dir)
		lut = filepath.Join(dir, "tone.cube")
	}
	filter, err := previewPictureFilter(t.width, src.Info.Video(), lut)
	if err != nil {
		return
	}

	var workers sync.WaitGroup
	var published atomic.Int32
	for range min(4, len(targets)) {
		workers.Go(func() {
			for at := range targets {
				if !previewSourceCurrent(ctx, src) {
					return
				}
				frame := t.seekSheetFrame(ctx, src, at, filter)
				if len(frame) == 0 || !previewSourceCurrent(ctx, src) {
					continue
				}
				t.mu.Lock()
				if ctx.Err() == nil && !t.disabled && len(entry.frames[at]) == 0 {
					entry.frames[at] = frame
					delete(entry.failedSlots, at)
					entry.bytes += int64(len(frame))
					t.touchLocked(entry)
					t.bumpRevisionLocked(entry)
					t.evictLocked(src.ReleaseID)
					published.Add(1)
				}
				t.mu.Unlock()
			}
		})
	}
	workers.Wait()
	t.log.Debug("seek sheet extraction finished", "key", src.ReleaseID, "start", start, "end", end, "frames", published.Load(), "err", ctx.Err())
	if published.Load() > 0 {
		t.persistPreview(src.ReleaseID, toneMapped)
	}
}

// Spread the first four seeks across the sheet. A slow source can hit the
// extraction deadline after one batch, so each quarter needs an early image.
func seekSheetTargets(start, end, interval time.Duration) []time.Duration {
	count := int((end - start + interval - 1) / interval)
	if count <= 0 {
		return nil
	}
	targets := make([]time.Duration, 0, count)
	anchors := make([]bool, count)
	for quarter := range min(4, count) {
		q := min(4, count)
		slot := (2*quarter + 1) * count / (2 * q)
		anchors[slot] = true
		targets = append(targets, start+time.Duration(slot)*interval)
	}
	for slot, anchor := range anchors {
		if !anchor {
			targets = append(targets, start+time.Duration(slot)*interval)
		}
	}
	return targets
}

func (t *Thumbnails) seekSheetFrame(ctx context.Context, src core.TrickplaySource, at time.Duration, filter string) []byte {
	if t.indexedPreviewInput != nil {
		input, closeInput, err := t.indexedPreviewInput(ctx, src.InputURL, at)
		if err == nil {
			frame := t.projectedSheetFrame(ctx, input, filter)
			closeInput()
			if len(frame) != 0 || ctx.Err() != nil {
				return frame
			}
		}
	}
	input := backgroundReadURL(src.InputURL)
	if t.previewInput != nil {
		scoped, closeInput, err := t.previewInput(ctx, src.InputURL)
		if err != nil {
			return nil
		}
		defer closeInput()
		input = scoped
	}
	var start time.Duration
	if src.Info.FormatStartTime != nil {
		start = *src.Info.FormatStartTime
	}
	seek := previewSeek(src.Info.Keyframes, src.Info.KeyframesSource, at, start, previewInputReorders(src.Info))
	run := func(ranged, headerSeek bool) ([]byte, bool) {
		args := []string{"-nostdin", "-hide_banner", "-loglevel", "error", "-filter_threads", "1"}
		args = append(args, inputSafetyArgs(input, false)...)
		if ranged {
			args = append(args, "-initial_request_size", "262144", "-request_size", "262144", "-multiple_requests", "1")
		}
		args = append(args, "-threads", "1", "-probesize", "1048576", "-analyzeduration", "500000")
		target := seek
		if headerSeek {
			args = append(args, "-nofind_stream_info")
			if start != 0 {
				args = append(args, "-seek_timestamp", "1")
				target += start
			}
		}
		args = append(args, "-skip_frame", "nokey", "-ss", strconv.FormatFloat(target.Seconds(), 'f', 6, 64),
			"-noaccurate_seek", "-i", input, "-map", "0:V:0", "-frames:v", "1", "-vf", filter,
			"-c:v", "mjpeg", "-threads", "1", "-q:v", strconv.Itoa(t.quality), "-f", "image2pipe", "pipe:1")
		var stdout bytes.Buffer
		var stderr tailWriter
		err := t.runner.Run(ctx, Command{Path: t.ffmpegPath(), Args: args, Stdout: &stdout, Stderr: &stderr, PreviewPriority: true})
		if err != nil {
			return nil, ranged && unsupportedPreviewRangeOption(stderr.String())
		}
		return limitPreviewJPEG(stdout.Bytes()), false
	}
	ranged := t.previewInput != nil && isNetworkURL(input)
	headerSeek := previewCanSeekFromHeaders(src.Info)
	frame, retry := run(ranged, headerSeek)
	if retry && ctx.Err() == nil {
		ranged = false
		frame, _ = run(ranged, headerSeek)
	}
	if len(frame) == 0 && headerSeek && ctx.Err() == nil {
		// Some containers still need stream discovery. Keep that fallback
		// under the original deadline and scoped input's byte budget.
		frame, _ = run(ranged, false)
	}
	return frame
}

// Remux just the first video keyframe. The finite clip lets the decoder
// drain its reorder buffer without fetching more of the original cluster.
func (t *Thumbnails) projectedSheetFrame(ctx context.Context, input, filter string) []byte {
	file, err := os.CreateTemp("", "ether-preview-keyframe-*.mkv")
	if err != nil {
		return nil
	}
	path := file.Name()
	_ = file.Close()
	defer os.Remove(path)

	args := []string{"-y", "-nostdin", "-hide_banner", "-loglevel", "error"}
	args = append(args, inputSafetyArgs(input, false)...)
	args = append(args, "-threads", "1", "-seekable", "0", "-nofind_stream_info", "-i", input,
		"-map", "0:V:0", "-c:v", "copy", "-frames:v", "1", "-f", "matroska", path)
	started := time.Now()
	err = t.runner.Run(ctx, Command{Path: t.ffmpegPath(), Args: args, PreviewPriority: true})
	t.log.Debug("indexed seek preview packet", "elapsed", time.Since(started), "err", err)
	if err != nil {
		return nil
	}
	info, err := os.Stat(path)
	if err != nil || info.Size() == 0 {
		return nil
	}

	args = []string{"-nostdin", "-hide_banner", "-loglevel", "error", "-filter_threads", "1",
		"-threads", "1", "-nofind_stream_info", "-i", path, "-map", "0:V:0", "-frames:v", "1", "-vf", filter,
		"-c:v", "mjpeg", "-threads", "1", "-q:v", strconv.Itoa(t.quality), "-f", "image2pipe", "pipe:1"}
	var stdout bytes.Buffer
	started = time.Now()
	err = t.runner.Run(ctx, Command{Path: t.ffmpegPath(), Args: args, Stdout: &stdout, PreviewPriority: true})
	t.log.Debug("indexed seek preview decode", "elapsed", time.Since(started), "packetClipBytes", info.Size(), "err", err)
	if err != nil {
		return nil
	}
	return limitPreviewJPEG(stdout.Bytes())
}
