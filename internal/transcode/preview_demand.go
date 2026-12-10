package transcode

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"image/jpeg"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const maxPreviewDuration = 24 * time.Hour

func (t *Thumbnails) TrickplayEnabled() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.demand && !t.disabled && !t.closed
}

// SetPreviewEnabled leaves published cache entries intact for the next enable.
func (t *Thumbnails) SetPreviewEnabled(enabled bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.disabled = !enabled
	if !enabled {
		for _, job := range t.running {
			job.canceled, job.pending = true, nil
			job.cancel()
		}
	}
}

func (t *Thumbnails) RequestTrickplay(ctx context.Context, src core.TrickplaySource) {
	if src.Request != nil && src.Info.Duration > 0 && src.Info.Duration <= maxPreviewDuration {
		t.EnsureTrickplay(ctx, src)
	}
}

// Keep adjacent sheet requests in arrival order. Retrying one window
// should not displace other windows while FFmpeg works.
func (job *thumbJob) enqueuePreview(src core.TrickplaySource) {
	sameWindow := func(other core.TrickplaySource) bool {
		return src.InputURL == other.InputURL && *src.Request == *other.Request
	}
	const maxPendingWindows = 32
	if len(job.pending) >= maxPendingWindows || (!job.canceled && sameWindow(job.source)) || slices.ContainsFunc(job.pending, sameWindow) {
		return
	}
	job.pending = append(job.pending, src)
}

func (t *Thumbnails) previewSlots(duration time.Duration, req core.TrickplayRequest) []time.Duration {
	var slots []time.Duration
	if req.Coarse {
		return intervalSlots(duration, core.TrickplayCoarseInterval)
	}
	start := max(0, req.Start)
	start -= start % t.interval
	// Publish one frame per coarse bucket first so a sheet can render
	// while its fine cells fill in.
	end := min(duration, start+time.Duration(min(req.Slots, 100))*t.interval)
	for at := start - start%core.TrickplayCoarseInterval; at < end; at += core.TrickplayCoarseInterval {
		slots = append(slots, at)
	}
	for at := start; at < end; at += t.interval {
		if at%core.TrickplayCoarseInterval != 0 {
			slots = append(slots, at)
		}
	}
	return slots
}

func (t *Thumbnails) generateRequested(ctx context.Context, src core.TrickplaySource) {
	if !previewSourceCurrent(ctx, src) || t.TrickplayFailed(src.ReleaseID, src.Request) {
		return
	}
	t.restorePreview(src.ReleaseID)
	slots := t.previewSlots(src.Info.Duration, *src.Request)
	changed := false
	extractionFailed := false
	defer func() {
		t.mu.Lock()
		changed = changed || t.running[src.ReleaseID].tapPublished
		t.mu.Unlock()
		if changed {
			t.persistPreview(src.ReleaseID)
		}
	}()
	const previewBatch = 4
	for start := 0; start < len(slots); {
		if !previewSourceCurrent(ctx, src) {
			return
		}
		// The first available coarse image publishes independently. Following
		// seeks share a pair of FFmpeg processes without reading between cues.
		end := start + 1
		if start > 0 {
			end = min(start+previewBatch, len(slots))
		}
		var targets []time.Duration
		for _, at := range slots[start:end] {
			if !t.previewFrameReady(ctx, src.ReleaseID, at) {
				targets = append(targets, at)
			}
		}
		if len(targets) == 0 || !previewSourceCurrent(ctx, src) {
			start = end
			continue
		}
		jpegs, err := t.extractPreviews(ctx, src, targets)
		if !previewSourceCurrent(ctx, src) {
			return
		}
		if err != nil {
			t.log.Debug("seek preview extraction failed", "key", src.ReleaseID, "slots", targets, "err", err)
		}
		preempted := errors.Is(err, context.Canceled)
		t.mu.Lock()
		entry := t.entries[src.ReleaseID]
		if ctx.Err() != nil || t.disabled {
			t.mu.Unlock()
			return
		}
		for i, at := range targets {
			if len(entry.frames[at]) != 0 {
				continue
			}
			if i >= len(jpegs) || !IsJPEG(jpegs[i]) {
				if !preempted {
					if entry.failedSlots == nil {
						entry.failedSlots = make(map[time.Duration]bool)
					}
					entry.failedSlots[at] = true
					extractionFailed = true
				}
				continue
			}
			jpeg := jpegs[i]
			entry.frames[at] = jpeg
			entry.bytes += int64(len(jpeg))
			t.touchLocked(entry)
			t.bumpRevisionLocked(entry)
			changed = true
		}
		t.evictLocked(src.ReleaseID)
		t.mu.Unlock()
		if preempted {
			continue // Playback preempted the permit. Retry the missing slots.
		}
		if src.Request.Coarse && extractionFailed && start > 0 {
			break // A complete index cannot be built from the remaining slots.
		}
		start = end
	}
	if extractionFailed && previewSourceCurrent(ctx, src) {
		t.mu.Lock()
		entry := t.entries[src.ReleaseID]
		if ctx.Err() == nil && len(t.running[src.ReleaseID].pending) == 0 &&
			len(entry.frames) == 0 && len(entry.fallback) == 0 {
			t.markPreviewFailedLocked(src.ReleaseID, entry, "Video frames could not be read")
		}
		t.mu.Unlock()
	}
}

func (t *Thumbnails) previewFrameReady(ctx context.Context, key string, at time.Duration) bool {
	t.mu.Lock()
	entry := t.entries[key]
	have := len(entry.frames[at]) != 0 || entry.failedSlots[at]
	tap := t.running[key].tap
	t.mu.Unlock()
	if have || tap == nil || tap.at != at {
		return have
	}
	wait := time.NewTimer(2 * time.Second)
	defer wait.Stop()
	select {
	case <-tap.done:
	case <-wait.C:
	case <-ctx.Done():
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.entries[key].frames[at]) != 0
}

func previewSourceCurrent(ctx context.Context, src core.TrickplaySource) bool {
	return ctx.Err() == nil && (src.Current == nil || src.Current())
}

// previewSeek returns the -ss value whose input seek lands on the indexed
// keyframe at or before at (title time). Container index times (Matroska
// cues, MP4 stss or sidx) are presentation timestamps while -ss counts from
// the format start time, so they are rebased by start. Points without a
// container source (a packet scan of an MPEG-TS title) are already title
// time and are used as they are.
//
// For Matroska and WebM, ffmpeg moves an input seek 3/23 s earlier when a
// stream reorders frames (has_b_frames, the dts heuristic in fftools; the
// MP4 demuxer seeks by presentation time and gets no shift), so a seek to the
// cue's own time lands on the cue before it. When reorder says a stream
// may reorder (previewInputReorders), the seek goes 150 ms past the cue, or halfway to
// the next later cue when that is closer. Without reordering there is no
// shift and the cue's own time is used. Without an indexed keyframe at or
// before at, at itself is used.
func previewSeek(points []core.KeyframePoint, source core.KeyframeIndexSource, at, start time.Duration, reorder bool) time.Duration {
	if source == "" {
		start = 0
	}
	index, found := slices.BinarySearchFunc(points, at+start, func(p core.KeyframePoint, tm time.Duration) int {
		switch {
		case p.Time < tm:
			return -1
		case p.Time > tm:
			return 1
		default:
			return 0
		}
	})
	if !found {
		if index == 0 {
			return at
		}
		index--
	}
	key := points[index].Time
	seek := key - start
	if source == core.KeyframeIndexMKVCues && reorder {
		lead := previewSeekLead
		next := index + 1
		for next < len(points) && points[next].Time <= key {
			next++
		}
		if next < len(points) {
			lead = min(lead, (points[next].Time-key)/2)
		}
		seek += lead
	}
	return max(0, seek)
}

// previewInputReorders reports whether a stream may have a frame reorder
// delay, the condition for ffmpeg's dts heuristic. A reported delay decides.
// The native probe and older stored probes do not report it; then a video
// codec that can carry B-frames counts as reordering. Known limit: an
// intra-only stream in such a codec (all-intra H.264 or HEVC in Matroska)
// then gets the capped lead and can copy a frame up to the lead late.
func previewInputReorders(info core.MediaInfo) bool {
	for _, s := range info.Streams {
		if s.VideoDelay != nil {
			if *s.VideoDelay > 0 {
				return true
			}
			continue
		}
		if s.Type == "video" && previewReorderCodecs[strings.ToLower(s.Codec)] {
			return true
		}
	}
	return false
}

// previewReorderCodecs are the video codecs that can reorder frames.
var previewReorderCodecs = map[string]bool{
	"h264": true, "hevc": true, "vvc": true, "mpeg1video": true, "mpeg2video": true,
	"mpeg4": true, "vc1": true, "wmv3": true,
}

// previewSeekLead is how far past a Matroska cue a preview seeks: more than
// the 3/23 s by which ffmpeg moves an input seek on B-frame content, and well
// short of the next keyframe in ordinary GOPs.
const previewSeekLead = 150 * time.Millisecond

// extractPreviews first remuxes one keyframe per sparse input, then decodes
// the small, finite clips. Ending each input at its first packet flushes
// decoder reorder buffers immediately, even on HEVC sources with long GOPs.
func (t *Thumbnails) extractPreviews(ctx context.Context, src core.TrickplaySource, targets []time.Duration) ([][]byte, error) {
	if t.waitForPlayback != nil {
		ready, release, err := t.waitForPlayback(ctx)
		if err != nil {
			return nil, err
		}
		defer release()
		ctx = ready
	}
	ctx, cancel := context.WithTimeout(ctx, t.frameTimeout)
	defer cancel()
	dir, err := os.MkdirTemp("", "ether-seek-preview-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	const prefix = "keyframe-"
	copyArgs := []string{"-nostdin", "-hide_banner", "-loglevel", "error"}
	rangeArgs := []string{"-initial_request_size", "262144", "-request_size", "262144", "-multiple_requests", "1"}
	var rangeArgOffsets []int
	var start time.Duration
	if src.Info.FormatStartTime != nil {
		start = *src.Info.FormatStartTime
	}
	reorder := previewInputReorders(src.Info)
	for _, at := range targets {
		input := backgroundReadURL(src.InputURL)
		if t.previewInput != nil {
			scoped, closeInput, err := t.previewInput(ctx, src.InputURL)
			if err != nil {
				return nil, err
			}
			defer closeInput()
			input = scoped
		}
		copyArgs = append(copyArgs, inputSafetyArgs(input, false)...)
		if t.previewInput != nil && isNetworkURL(input) {
			// Leave the per-seek budget available for the container index
			// and target packet. An open-ended HTTP read can spend it all
			// while FFmpeg is still probing the header.
			rangeArgOffsets = append(rangeArgOffsets, len(copyArgs))
			copyArgs = append(copyArgs, rangeArgs...)
		}
		seek := previewSeek(src.Info.Keyframes, src.Info.KeyframesSource, at, start, reorder)
		copyArgs = append(copyArgs, "-threads", "1", "-probesize", "1048576", "-analyzeduration", "500000",
			"-ss", strconv.FormatFloat(seek.Seconds(), 'f', 6, 64), "-noaccurate_seek", "-i", input)
	}
	for index := range targets {
		name := filepath.Join(dir, prefix+strconv.Itoa(index)+".mkv")
		copyArgs = append(copyArgs, "-map", fmt.Sprintf("%d:v:0", index), "-c:v", "copy", "-frames:v", "1", "-f", "matroska", name)
	}
	var stderr tailWriter
	copyCmd := Command{Path: t.ffmpegPath(), Args: copyArgs, Stderr: &stderr, PreviewPriority: true}
	copyErr := t.runner.Run(ctx, copyCmd)
	if copyErr != nil && len(rangeArgOffsets) > 0 && unsupportedPreviewRangeOption(stderr.String()) {
		// Custom builds that predate bounded HTTP requests still get the
		// original extraction path. The option parser failed before opening input.
		for _, offset := range slices.Backward(rangeArgOffsets) {
			copyCmd.Args = slices.Delete(copyCmd.Args, offset, offset+len(rangeArgs))
		}
		copyErr = t.runner.Run(ctx, copyCmd)
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	var copied []int
	for index := range targets {
		name := filepath.Join(dir, prefix+strconv.Itoa(index)+".mkv")
		if info, err := os.Stat(name); err == nil && info.Size() > 0 && info.Size() <= 8<<20 {
			copied = append(copied, index)
		}
	}
	if len(copied) == 0 {
		if copyErr == nil {
			copyErr = errors.New("seek preview produced no keyframes")
		}
		return nil, copyErr
	}
	hardware := ""
	if t.hardware != nil {
		hardware = t.hardware()
	}
	jpegs, err := t.decodePreviews(ctx, dir, prefix, len(targets), copied, hardware)
	if err != nil && hardware != "" && ctx.Err() == nil {
		jpegs, err = t.decodePreviews(ctx, dir, prefix, len(targets), copied, "")
	}
	return jpegs, errors.Join(copyErr, err)
}

func unsupportedPreviewRangeOption(stderr string) bool {
	return strings.Contains(stderr, "Unrecognized option 'initial_request_size'") ||
		strings.Contains(stderr, "Unrecognized option 'request_size'")
}

func (t *Thumbnails) decodePreviews(ctx context.Context, dir, prefix string, count int, copied []int, hardware string) ([][]byte, error) {
	args := []string{"-y", "-nostdin", "-hide_banner", "-loglevel", "error", "-filter_threads", "1"}
	for _, index := range copied {
		args = append(args, "-threads", "1", "-skip_frame", "nokey")
		if hardware != "" {
			args = append(args, "-hwaccel", hardware)
		}
		args = append(args, "-i", filepath.Join(dir, prefix+strconv.Itoa(index)+".mkv"))
	}
	for input, index := range copied {
		args = append(args, "-map", fmt.Sprintf("%d:v:0", input), "-frames:v", "1", "-vf", previewScale(t.width),
			"-c:v", "mjpeg", "-threads", "1", "-q:v", strconv.Itoa(t.quality),
			"-f", "image2", "-update", "1", filepath.Join(dir, strconv.Itoa(index)+".jpg"))
	}
	err := t.runner.Run(ctx, Command{Path: t.ffmpegPath(), Args: args, PreviewPriority: true})
	var jpegs [][]byte
	for _, index := range copied {
		raw, readErr := os.ReadFile(filepath.Join(dir, strconv.Itoa(index)+".jpg"))
		if readErr != nil {
			continue
		}
		if frame := limitPreviewJPEG(raw); frame != nil {
			if jpegs == nil {
				jpegs = make([][]byte, count)
			}
			jpegs[index] = frame
		}
	}
	if jpegs == nil && err == nil {
		err = errors.New("seek preview decoded no frames")
	}
	return jpegs, err
}

func limitPreviewJPEG(raw []byte) []byte {
	if !IsJPEG(raw) {
		return nil
	}
	if len(raw) <= core.TrickplayMaxJPEGBytes {
		return raw
	}
	img, err := jpeg.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil
	}
	var smaller bytes.Buffer
	for _, quality := range []int{65, 45, 25} {
		smaller.Reset()
		if err := jpeg.Encode(&smaller, img, &jpeg.Options{Quality: quality}); err != nil {
			return nil
		}
		if smaller.Len() <= core.TrickplayMaxJPEGBytes {
			return smaller.Bytes()
		}
	}
	return nil
}

func previewScale(width int) string {
	return fmt.Sprintf("scale=%[1]d:%[2]d:force_original_aspect_ratio=decrease:force_divisible_by=2,pad=%[1]d:%[2]d:(ow-iw)/2:(oh-ih)/2,setsar=1,format=yuvj420p", width, core.TrickplayPreviewHeight)
}

// previewFileVersion is part of a stored preview's name. It changed when
// Matroska previews stopped copying the keyframe before the planned one, so
// files from before are not restored; they are rebuilt on next use, and the
// cache trim removes the old files oldest first.
const previewFileVersion = "seek-v2\x00"

func (t *Thumbnails) previewFile(key string) string {
	return filepath.Join(t.cacheDir, fmt.Sprintf("%x.bif", sha256.Sum256([]byte(previewFileVersion+key))))
}

func (t *Thumbnails) restorePreview(key string) {
	if t.cacheDir == "" {
		return
	}
	t.mu.Lock()
	entry := t.entries[key]
	have := len(entry.frames) != 0
	t.mu.Unlock()
	path := t.previewFile(key)
	if have {
		_ = os.Chtimes(path, time.Now(), time.Now())
		return
	}
	file, err := os.Open(path)
	if err != nil {
		return
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, t.maxBytes+1))
	if err != nil || int64(len(data)) > t.maxBytes {
		return
	}
	bif, err := ParseBIF(data)
	if err != nil {
		return
	}
	if err := os.Chtimes(path, time.Now(), time.Now()); err != nil {
		t.log.Debug("seek preview cache touch", "err", err)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for i := 0; i < bif.Len(); i++ {
		raw := bif.Frame(i)
		if IsJPEG(raw) {
			entry.frames[bif.Time(i)] = raw
			entry.bytes += int64(len(raw))
		}
	}
	t.bumpRevisionLocked(entry)
	t.evictLocked(key)
}

func (t *Thumbnails) persistPreview(key string) {
	if t.cacheDir == "" {
		return
	}
	t.mu.Lock()
	frames := t.entries[key].snapshotLocked()
	t.mu.Unlock()
	if err := t.writePreview(key, frames); err != nil {
		t.log.Warn("save seek preview cache", "err", err)
	}
}

func (t *Thumbnails) writePreview(key string, frames []BIFFrame) error {
	if err := os.MkdirAll(t.cacheDir, 0700); err != nil {
		return err
	}
	file, err := os.CreateTemp(t.cacheDir, ".preview-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	err = WriteBIF(file, frames)
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err := os.Rename(file.Name(), t.previewFile(key)); err != nil {
		return err
	}
	return t.trimPreviewCache()
}

func (t *Thumbnails) trimPreviewCache() error {
	entries, err := os.ReadDir(t.cacheDir)
	if err != nil {
		return err
	}
	var files []os.FileInfo
	var total int64
	for _, entry := range entries {
		if filepath.Ext(entry.Name()) != ".bif" {
			continue
		}
		info, err := entry.Info()
		if err == nil && info.Mode().IsRegular() {
			total += info.Size()
			files = append(files, info)
		}
	}
	slices.SortFunc(files, func(a, b os.FileInfo) int { return a.ModTime().Compare(b.ModTime()) })
	for index, file := range files {
		if total <= t.maxBytes && len(files)-index <= t.maxReleases {
			break
		}
		if err := os.Remove(filepath.Join(t.cacheDir, file.Name())); err != nil {
			return err
		}
		total -= file.Size()
	}
	return nil
}

// PreviewHardware uses the decoder associated with the probed encoder. FFmpeg
// transfers decoded frames to software for the small JPEG output.
func (m *Manager) PreviewHardware() string {
	m.mu.Lock()
	hwCfg := m.cfg.HWAccel
	m.mu.Unlock()
	if normalizeHWAccelMode(hwCfg) == AccelNone {
		return ""
	}
	st := m.hardware()
	switch st.hw.Name {
	case AccelNVENC:
		return "cuda"
	case AccelVideoToolbox:
		return "videotoolbox"
	case AccelVAAPI:
		return "vaapi"
	case AccelQSV, AccelAMF:
		if st.feat.hwaccels["d3d11va"] {
			return "d3d11va"
		}
		if st.feat.hwaccels["vaapi"] {
			return "vaapi"
		}
	}
	return ""
}
