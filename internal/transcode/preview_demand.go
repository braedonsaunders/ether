package transcode

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
)

const (
	maxPreviewWindowSlots = core.TrickplayMaxWindowSlots
	maxSheetFailures      = 2
	maxPendingPreviews    = 32 // as in enqueuePreview
)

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
		t.ahead.leaveAllLocked()
	}
}

func (t *Thumbnails) RequestTrickplay(ctx context.Context, src core.TrickplaySource) {
	if src.Request != nil {
		t.EnsureTrickplay(ctx, src)
	}
}

// TrickplayPending implements core.TrickplayPending.
func (t *Thumbnails) TrickplayPending(releaseID string, slot int) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	job := t.running[releaseID]
	if job == nil {
		return false
	}
	at := time.Duration(slot) * t.interval
	covers := func(src core.TrickplaySource) bool {
		req := src.Request
		return req != nil && (req.Coarse && at%core.TrickplayCoarseInterval == 0 ||
			at >= req.Start-req.Start%t.interval && at < req.Start+time.Duration(req.Slots)*t.interval)
	}
	return !job.canceled && covers(job.source) || slices.ContainsFunc(job.pending, covers)
}

// previewAbandoned reports a frame request whose app has stopped waiting.
func previewAbandoned(src core.TrickplaySource) bool {
	return src.Viewer != nil && src.Viewer.Err() != nil
}

// pointedAt reports the one picture somebody waits for along the seek bar.
func pointedAt(src core.TrickplaySource) bool {
	if src.Viewer != nil {
		return src.Viewer.Err() == nil
	}
	return src.Request != nil && src.Request.Slots == 1 && (src.Request.Pointed || src.LocalLifetime != nil && !src.Request.Coarse)
}

func (t *Thumbnails) converts() bool { return t.converting != nil && t.converting() }

func (job *thumbJob) take(ctx context.Context, place chan struct{}) bool {
	select {
	case place <- struct{}{}:
		job.place = place
		job.wantedPlace = place
		return true
	case <-ctx.Done():
		return false
	}
}

func (job *thumbJob) leave() {
	if job.place != nil {
		<-job.place
		job.place = nil
	}
}

// A title has one worker. Give a new pointed request that worker when
// its current sheet is only waiting, and put the sheet back for later.
// The caller holds Thumbnails.mu.
func (job *thumbJob) yieldWaitingSheet() {
	if !job.waitingForPlayback || job.canceled || len(job.pending) == 0 || !pointedAt(job.pending[0]) {
		return
	}
	job.pending = append(job.pending, job.source)
	job.canceled = true
	job.cancel()
}

// An admission wait must not occupy a preview place. Reclaim the same
// place after playback capacity is granted, using its preemptible context.
func (t *Thumbnails) waitForPreviewPlayback(ctx context.Context, src core.TrickplaySource) (context.Context, func(), error) {
	t.mu.Lock()
	job := t.running[src.ReleaseID]
	if job != nil && !pointedAt(src) {
		job.waitingForPlayback = true
		job.yieldWaitingSheet()
		defer func() {
			t.mu.Lock()
			job.waitingForPlayback = false
			t.mu.Unlock()
		}()
	}
	t.mu.Unlock()
	var place chan struct{}
	if job != nil {
		place = job.wantedPlace
		job.leave()
	}

	// An abandoned hover can still finish an extraction already in progress.
	// There is no extraction to save while admission is waiting.
	wait, cancel := context.WithCancel(ctx)
	if src.Viewer != nil {
		stop := context.AfterFunc(src.Viewer, cancel)
		defer stop()
		if previewAbandoned(src) {
			cancel()
		}
	}
	ready, release, err := t.waitForPlayback(wait, pointedAt(src))
	if err != nil {
		cancel()
		return nil, nil, err
	}
	done := func() {
		release()
		cancel()
	}
	if (place != nil && !job.take(ready, place)) || !previewSourceCurrent(ready, src) || previewAbandoned(src) {
		if job != nil {
			job.leave()
		}
		done()
		return nil, nil, context.Canceled
	}
	return ready, done, nil
}

const convertingPoll = 100 * time.Millisecond

// maxEmptyPreviewRuns is when a request that is broken off again and again gives
// up. What it has made stays, and a later request makes the rest.
const maxEmptyPreviewRuns = 2

// awaitProcessor waits while the processor converts a film, and holds no place
// meanwhile. It's false when src isn't wanted any more, or went back into the
// queue behind a picture that somebody points at.
func (t *Thumbnails) awaitProcessor(ctx context.Context, src core.TrickplaySource) bool {
	if pointedAt(src) {
		return true
	}
	t.mu.Lock()
	job := t.running[src.ReleaseID]
	t.mu.Unlock()
	for t.converts() {
		job.leave()
		for t.converts() {
			select {
			case <-ctx.Done():
				return false
			case <-time.After(convertingPoll):
			}
			if !previewSourceCurrent(ctx, src) {
				return false
			}
			t.mu.Lock()
			behind := len(job.pending) > 0 && pointedAt(job.pending[0])
			if behind {
				job.pending = append(job.pending, src)
			}
			t.mu.Unlock()
			if behind {
				return false
			}
		}
		if !job.take(ctx, t.sem) {
			return false
		}
	}
	return true
}

// untilConverting ends ctx when the processor begins to convert a film.
func (t *Thumbnails) untilConverting(ctx context.Context, src core.TrickplaySource) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	if t.converting == nil || pointedAt(src) {
		return ctx, cancel
	}
	go func() {
		tick := time.NewTicker(convertingPoll)
		defer tick.Stop()
		for !t.converts() {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
		cancel()
	}()
	return ctx, cancel
}

// previewSuperseded reports whether src was abandoned while other work waits.
// An abandoned frame is still made when the queue is empty, for the next hover.
func (t *Thumbnails) previewSuperseded(src core.TrickplaySource) bool {
	if !previewAbandoned(src) {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	job := t.running[src.ReleaseID]
	return job != nil && len(job.pending) > 0
}

// Keep adjacent sheet requests in arrival order. Retrying one window
// should not displace other windows while FFmpeg works.
func (job *thumbJob) enqueuePreview(src core.TrickplaySource, interval time.Duration) {
	const maxPendingWindows = 32
	if src.Viewer != nil {
		// The spot under the pointer goes first; the ones it left are dropped.
		job.pending = slices.DeleteFunc(job.pending, previewAbandoned)
		if len(job.pending) < maxPendingWindows {
			job.pending = slices.Insert(job.pending, 0, src)
		}
		return
	}
	req := *src.Request
	end := req.Start + time.Duration(req.Slots)*interval
	contains := func(other core.TrickplaySource) bool {
		if src.InputURL != other.InputURL || src.Info.Duration != other.Info.Duration {
			return false
		}
		window := *other.Request
		return req == window || req.EarlyFrame && window.EarlyFrame && req.Start >= window.Start &&
			end <= window.Start+time.Duration(window.Slots)*interval
	}
	if (!job.canceled && contains(job.source)) || slices.ContainsFunc(job.pending, contains) {
		return
	}
	// Findroid reads the whole index in order. Group adjacent queued sheets
	// so the fast prefetch doesn't fill the queue before it reaches far tiles.
	if src.LocalLifetime == nil && req.EarlyFrame && len(job.pending) > 0 {
		last := &job.pending[len(job.pending)-1]
		window := *last.Request
		if last.InputURL == src.InputURL && last.Info.Duration == src.Info.Duration && window.EarlyFrame &&
			window.Start+time.Duration(window.Slots)*interval == req.Start {
			window.Slots += req.Slots
			last.Request = &window
			return
		}
	}
	if len(job.pending) < maxPendingWindows {
		if src.LocalLifetime != nil && !req.Coarse && req.Slots == 1 {
			job.pending = slices.Insert(job.pending, 0, src)
		} else {
			job.pending = append(job.pending, src)
		}
	}
}

// pointAt puts one cell before everything that waits. The rest of a sheet that
// somebody pointed at before is given up, also when it is in work: it would
// keep this one waiting for seconds. Of each play one such cell waits, the last.
func (job *thumbJob) pointAt(src core.TrickplaySource) {
	job.dropObsoletePoint(src)
	if len(job.pending) >= maxPendingPreviews ||
		(!job.canceled && job.source.InputURL == src.InputURL && *job.source.Request == *src.Request) {
		return
	}
	job.pending = slices.Insert(job.pending, 0, src)
}

func (job *thumbJob) dropObsoletePoint(src core.TrickplaySource) {
	job.pending = slices.DeleteFunc(job.pending, func(other core.TrickplaySource) bool {
		return other.Request.Pointed && other.InputURL == src.InputURL
	})
	old := job.source
	if !job.canceled && old.InputURL == src.InputURL && old.Request.Pointed && *old.Request != *src.Request &&
		(old.Request.Slots > 1 || !job.previewStarted) {
		job.canceled = true
		job.cancel()
	}
}

// takePreviewWindow drains a coalesced range without increasing the number
// of cells in one extraction or losing the remaining range.
func takePreviewWindow(pending []core.TrickplaySource, interval time.Duration) (core.TrickplaySource, []core.TrickplaySource) {
	next := pending[0]
	if next.Request.Slots <= maxPreviewWindowSlots {
		return next, pending[1:]
	}
	window, tail := *next.Request, *next.Request
	window.Slots = maxPreviewWindowSlots
	tail.Start += time.Duration(window.Slots) * interval
	tail.Slots -= window.Slots
	next.Request = &window
	pending[0].Request = &tail
	return next, pending
}

func (t *Thumbnails) previewSlots(duration time.Duration, req core.TrickplayRequest) []time.Duration {
	req, ok := core.BoundTrickplayRequest(duration, t.interval, req)
	if !ok {
		return nil
	}
	if req.Coarse {
		return intervalSlots(duration, core.TrickplayCoarseInterval)
	}
	start := req.Start - req.Start%t.interval
	if req.Pointed && req.Slots == 1 {
		return []time.Duration{start}
	}
	last := start + time.Duration(req.Slots-1)*t.interval
	end := last + min(t.interval, duration-last)
	// Publish one frame per coarse bucket first so a sheet can render
	// while its fine cells fill in.
	var slots []time.Duration
	for at := start - start%core.TrickplayCoarseInterval; at < end; at += core.TrickplayCoarseInterval {
		slots = append(slots, at)
	}
	for slot := range req.Slots {
		at := start + time.Duration(slot)*t.interval
		if at%core.TrickplayCoarseInterval != 0 {
			slots = append(slots, at)
		}
	}
	return slots
}

func (t *Thumbnails) requestedPreviewSlots(duration time.Duration, req core.TrickplayRequest, local bool) []time.Duration {
	if !local || req.Coarse {
		return t.previewSlots(duration, req)
	}
	req, ok := core.BoundTrickplayRequest(duration, t.interval, req)
	if !ok {
		return nil
	}
	return seekSheetTargets(req.Start, t.interval, req.Slots)
}

func (t *Thumbnails) generateRequested(ctx context.Context, src core.TrickplaySource) {
	if !previewSourceCurrent(ctx, src) {
		return
	}
	toneMapped := keepsHDR(src.Info.Video())
	t.restorePreview(src.ReleaseID, toneMapped)
	if src.Request.EarlyFrame && src.LocalLifetime == nil {
		t.generateSeekSheet(ctx, src, toneMapped)
		return
	}
	if t.TrickplayFailed(src.ReleaseID, src.Request) {
		return
	}
	local := src.LocalLifetime != nil
	slots := t.requestedPreviewSlots(src.Info.Duration, *src.Request, local)
	extractionFailed := false
	previewBatch := 4
	indexed := t.previewInput != nil && indexedPreviewVideo(src.Info) != nil
	if local {
		previewBatch = 1
	} else if indexed {
		previewBatch = 10
	}
	empty := 0 // runs in a row that were broken off without a picture
	for start := 0; start < len(slots); {
		if !previewSourceCurrent(ctx, src) || t.previewSuperseded(src) {
			return
		}
		// Publish the first coarse image independently. An indexed fine
		// window can share a decoder from its first requested frame.
		end := start + 1
		if start > 0 || indexed && !src.Request.Coarse {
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
		if !t.awaitProcessor(ctx, src) {
			return
		}
		started := time.Now()
		run, stop := t.untilConverting(ctx, src)
		jpegs, err := t.extractPreviews(run, src, targets)
		stop()
		if !previewSourceCurrent(ctx, src) {
			return
		}
		t.log.Debug("seek preview extraction finished", "key", src.ReleaseID, "slots", targets, "elapsed", time.Since(started), "err", err)
		preempted := errors.Is(err, context.Canceled) && !errors.Is(err, errPreviewSetup)
		hardFailure := !retryablePreviewError(err)
		t.mu.Lock()
		entry := t.entries[src.ReleaseID]
		if ctx.Err() != nil || t.disabled {
			t.mu.Unlock()
			return
		}
		for i, at := range targets {
			if i < len(jpegs) && len(jpegs[i]) > 0 {
				if t.publishPreviewLocked(src.ReleaseID, at, jpegs[i]) {
					empty = 0
				}
			} else if hardFailure && len(entry.frames[at]) == 0 {
				if entry.failedSlots == nil {
					entry.failedSlots = make(map[time.Duration]bool)
				}
				entry.failedSlots[at] = true
				extractionFailed = true
			}
		}
		t.mu.Unlock()
		if preempted {
			if empty++; empty >= maxEmptyPreviewRuns {
				return // Leave missing slots eligible for the next request.
			}
			continue
		}
		empty = 0
		if !hardFailure {
			break // A later request can retry the remaining work.
		}
		if src.Request.Coarse && extractionFailed && start > 0 {
			break // A complete index cannot be built from the remaining slots.
		}
		start = end
		if local && start < len(slots) && src.Request.Slots != 1 {
			t.mu.Lock()
			job := t.running[src.ReleaseID]
			yield := len(job.pending) > 0 && job.pending[0].LocalLifetime != nil && job.pending[0].Request.Slots == 1
			if yield {
				job.pending = append(job.pending, src)
			}
			t.mu.Unlock()
			if yield {
				return
			}
		}
	}
	if extractionFailed && !local && previewSourceCurrent(ctx, src) {
		t.mu.Lock()
		entry := t.entries[src.ReleaseID]
		if ctx.Err() == nil && len(t.running[src.ReleaseID].pending) == 0 &&
			len(entry.frames) == 0 && len(entry.fallback) == 0 {
			t.markPreviewFailedLocked(src.ReleaseID, entry, "Video frames could not be read")
		}
		t.mu.Unlock()
	}
}

// All three producers hand validated frames to the active job.
func (t *Thumbnails) publishPreviewLocked(key string, at time.Duration, frame []byte) bool {
	job, entry := t.running[key], t.entries[key]
	if t.disabled || job.canceled || job.previewDone || entry.dead {
		return false
	}
	delete(entry.ahead.pending, at)
	if !t.mergePreviewFrameLocked(key, at, frame) {
		return false
	}
	job.previewDirty = true
	return true
}

// mergePreviewFrameLocked inserts a validated cell, keeping any newer resident frame.
func (t *Thumbnails) mergePreviewFrameLocked(key string, at time.Duration, frame []byte) bool {
	entry := t.entries[key]
	if len(frame) == 0 || at < 0 || at >= entry.duration || len(entry.frames[at]) != 0 ||
		!t.reservePreviewBytesLocked(key, int64(len(frame))) {
		return false
	}
	delete(entry.failedSlots, at)
	delete(entry.sheetFailures, at)
	entry.frames[at] = frame
	entry.bytes += int64(len(frame))
	t.touchLocked(entry)
	t.bumpRevisionLocked(entry)
	return true
}

func (t *Thumbnails) finishPreviewJob(src core.TrickplaySource) {
	key := src.ReleaseID
	t.mu.Lock()
	job := t.running[key]
	// Seal publication before taking the disk snapshot. A late encoder may
	// still clean up its output, but cannot insert a frame into this job.
	job.previewDone = true
	dirty := job.previewDirty
	t.mu.Unlock()
	if dirty {
		toneMapped := keepsHDR(src.Info.Video())
		// A tap can publish before the worker acquires its permit.
		if t.restorePreview(key, toneMapped) {
			t.persistPreview(key, toneMapped)
		}
	}
}

var errPreviewSetup = errors.New("preview extraction setup")

func retryablePreviewError(err error) bool {
	return errors.Is(err, errPreviewSetup) || errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errInvalidPreviewJPEG)
}

func (t *Thumbnails) previewFrameReady(ctx context.Context, key string, at time.Duration) bool {
	t.mu.Lock()
	entry := t.entries[key]
	delete(entry.ahead.pending, at)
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
	index := previewKeyframeIndex(points, at+start)
	if index < 0 {
		return at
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

func previewKeyframeIndex(points []core.KeyframePoint, at time.Duration) int {
	index, found := slices.BinarySearchFunc(points, at, func(point core.KeyframePoint, target time.Duration) int {
		return cmp.Compare(point.Time, target)
	})
	if !found {
		index--
	}
	return index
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
	if src.LocalLifetime == nil && t.waitForPlayback != nil {
		ready, release, err := t.waitForPreviewPlayback(ctx, src)
		if err != nil {
			return nil, errors.Join(errPreviewSetup, err)
		}
		defer release()
		ctx = ready
	}
	if src.Request != nil && src.Request.Pointed {
		t.mu.Lock()
		if job := t.running[src.ReleaseID]; job != nil {
			job.previewStarted = true
		}
		t.mu.Unlock()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	if src.LocalLifetime != nil {
		return t.extractLocalPreview(ctx, src, targets[0])
	}
	ctx, cancel := context.WithTimeout(ctx, t.frameTimeout)
	defer cancel()
	dir, err := os.MkdirTemp("", "ether-seek-preview-")
	if err != nil {
		return nil, errors.Join(errPreviewSetup, err)
	}
	defer os.RemoveAll(dir)
	const prefix = "keyframe-"
	inputs, closeInputs, err := t.openPreviewInputs(ctx, src, len(targets))
	if err != nil {
		return nil, errors.Join(errPreviewSetup, err)
	}
	defer func() { closeInputs() }()
	if t.previewInput != nil {
		jpegs, err := t.extractPreviewPackets(ctx, src.Info, targets, inputs, dir)
		if jpegs != nil {
			return jpegs, errors.Join(err, ctx.Err())
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			t.log.Debug("indexed preview packet decode fell back to container seeks", "err", err)
			// The packets used up part of these inputs' read limit.
			closeInputs()
			if inputs, closeInputs, err = t.openPreviewInputs(ctx, src, len(targets)); err != nil {
				return nil, errors.Join(errPreviewSetup, err)
			}
		}
	}
	clips, seeks, closeClips, err := t.indexedPreviewSources(ctx, src, targets, inputs)
	defer closeClips()
	if err != nil {
		return nil, err
	}
	ranged := t.previewInput != nil
	headerSeek := previewCanSeekFromHeaders(src.Info)
	var stderr tailWriter
	runCopy := func(sources []previewSource, headerSeek bool) error {
		if len(sources) == 0 {
			return nil
		}
		if !previewSourceCurrent(ctx, src) {
			return context.Canceled
		}
		stderr = tailWriter{}
		return t.runner.Run(ctx, Command{
			Path: t.ffmpegPath(), Args: previewCopyArgs(src.Info, sources, dir, prefix, ranged, headerSeek),
			Stderr: &stderr, PreviewPriority: true,
		})
	}
	// A source that cannot be read ends the whole copy, and what it leaves
	// behind ends the whole decode. Clips are here already, so they get both
	// for themselves.
	clipHeaders := headerSeek
	clipErr := runCopy(clips, clipHeaders)
	if clipErr != nil && clipHeaders && ctx.Err() == nil {
		// Unusual headers need the ordinary probe. In memory that is free.
		clipHeaders = false
		clipErr = runCopy(clips, clipHeaders)
	}
	if clipErr != nil && ctx.Err() == nil {
		t.log.Debug("indexed preview clips fell back to container seeks", "err", clipErr)
		for _, clip := range clips {
			seeks = append(seeks, previewSource{slot: clip.slot, at: clip.at, url: inputs[clip.slot]})
		}
		clips = nil
	}
	copyErr := runCopy(seeks, headerSeek)
	if copyErr != nil && ranged && ctx.Err() == nil && unsupportedPreviewRangeOption(stderr.String()) {
		// The option parser failed before opening the input.
		ranged = false
		copyErr = runCopy(seeks, headerSeek)
	}
	if copyErr != nil && headerSeek && ctx.Err() == nil {
		// Preserve the ordinary probe for unusual headers and older builds.
		// Reuse scoped readers so both attempts share the original byte budget.
		headerSeek = false
		copyErr = runCopy(seeks, headerSeek)
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	jpegs := make([][]byte, len(targets))
	decoded := false
	decode := func(sources []previewSource, headerSeek bool) error {
		var copied []int
		var largePacket bool
		for _, source := range sources {
			name := filepath.Join(dir, prefix+strconv.Itoa(source.slot)+".mkv")
			if info, err := os.Stat(name); err == nil && info.Size() > 0 && info.Size() <= 8<<20 {
				copied = append(copied, source.slot)
				largePacket = largePacket || info.Size() > previewLargePacket
			}
		}
		if len(copied) == 0 {
			return nil
		}
		decoded = true
		hardware := t.previewDecoder(src.Info.Video())
		frames, err := t.decodePreviewClips(ctx, dir, prefix, len(targets), copied, hardware, headerSeek, largePacket, src.Info.Video())
		for i, frame := range frames {
			if frame != nil {
				jpegs[i] = frame
			}
		}
		return err
	}
	err = errors.Join(copyErr, decode(clips, clipHeaders), decode(seeks, headerSeek), ctx.Err())
	if !decoded {
		if copyErr == nil {
			err = errors.New("seek preview produced no keyframes")
		}
		return nil, err
	}
	return jpegs, err
}

// openPreviewInputs opens one input for each frame, with a read limit of its
// own. closeAll can always be called.
func (t *Thumbnails) openPreviewInputs(ctx context.Context, src core.TrickplaySource, count int) (inputs []string, closeAll func(), err error) {
	var closers []func()
	closeAll = func() {
		for _, closeInput := range closers {
			closeInput()
		}
	}
	for range count {
		input := backgroundReadURL(src.InputURL)
		if t.previewInput != nil {
			scoped, closeInput, err := t.previewInput(ctx, src.InputURL)
			if err != nil {
				closeAll()
				return nil, func() {}, err
			}
			closers = append(closers, closeInput)
			input = scoped
		}
		inputs = append(inputs, input)
	}
	return inputs, closeAll, nil
}

func previewCopyArgs(info core.MediaInfo, sources []previewSource, dir, prefix string, ranged, headerSeek bool) []string {
	args := []string{"-y", "-nostdin", "-hide_banner", "-loglevel", "error"}
	var start time.Duration
	if info.FormatStartTime != nil {
		start = *info.FormatStartTime
	}
	reorder := previewInputReorders(info)
	for _, source := range sources {
		input := source.url
		args = append(args, inputSafetyArgs(input, false)...)
		if source.clip {
			args = append(args, "-seekable", "0")
		} else if ranged && isNetworkURL(input) {
			// Leave budget for the container index and target packet.
			args = append(args, "-initial_request_size", "262144", "-request_size", "262144", "-multiple_requests", "1")
		}
		args = append(args, "-threads", "1", "-probesize", "1048576", "-analyzeduration", "500000")
		if headerSeek {
			args = append(args, "-nofind_stream_info")
		}
		if source.clip {
			args = append(args, "-i", input)
			continue
		}
		seek := previewSeek(info.Keyframes, info.KeyframesSource, source.at, start, reorder)
		if headerSeek && start != 0 {
			// Without discovery, the demuxer's start time can be unset.
			// The playback probe has already established the timestamp origin.
			args = append(args, "-seek_timestamp", "1")
			seek += start
		}
		args = append(args, "-ss", strconv.FormatFloat(seek.Seconds(), 'f', 6, 64), "-noaccurate_seek", "-i", input)
	}
	for i, source := range sources {
		name := filepath.Join(dir, prefix+strconv.Itoa(source.slot)+".mkv")
		args = append(args, "-map", fmt.Sprintf("%d:v:0", i), "-c:v", "copy", "-frames:v", "1", "-f", "matroska", name)
	}
	return args
}

// Indexed AVC and HEVC in these containers carry decoder configuration and
// seek information in their headers. Stream discovery would read packets at
// the start of the title again for each input, before the actual sparse seek.
func previewCanSeekFromHeaders(info core.MediaInfo) bool {
	video := info.Video()
	if video == nil || len(info.Keyframes) == 0 || (video.Codec != "h264" && video.Codec != "hevc") {
		return false
	}
	return info.KeyframesSource == core.KeyframeIndexMP4STSS || info.KeyframesSource == core.KeyframeIndexMKVCues
}

func unsupportedPreviewRangeOption(stderr string) bool {
	return strings.Contains(stderr, "Unrecognized option 'initial_request_size'") ||
		strings.Contains(stderr, "Unrecognized option 'request_size'")
}

func largePreviewVideo(video *core.StreamInfo) bool {
	return video == nil || video.Width > 1920 || video.Height > 1080
}

func (t *Thumbnails) decodePreviewClips(ctx context.Context, dir, prefix string, count int, copied []int, hardware previewDecoder, headerOnly, largePacket bool, video *core.StreamInfo) ([][]byte, error) {
	// Copied clips can carry presentation details (such as rotation).
	// Only the checked, indexed-packet path uses the VAAPI pre-scale.
	hardware.scale = ""
	filter, err := previewPictureFilter(t.width, video, filepath.Join(dir, "seek-preview-sdr.cube"))
	if err != nil {
		return nil, err
	}
	large := largePreviewVideo(video)
	if headerOnly && large && !largePacket && len(copied) > 1 {
		jpegs, err := t.decodePreviewBatch(ctx, dir, prefix, count, copied, hardware, filter)
		if err != nil && len(hardware.input) != 0 && ctx.Err() == nil {
			jpegs, err = t.decodePreviewBatch(ctx, dir, prefix, count, copied, hardware.software(), filter)
		}
		if err == nil || ctx.Err() != nil {
			return jpegs, err
		}
		// Open GOPs and repeated picture-order counts can require an
		// independent decoder. Release each decoder before opening the next.
	}
	step := len(copied)
	if large {
		step = 1
	}
	jpegs := make([][]byte, count)
	var decodeErr error
	for start := 0; start < len(copied) && ctx.Err() == nil; start += step {
		cells := copied[start:min(start+step, len(copied))]
		frames, err := t.decodePreviews(ctx, dir, prefix, count, cells, hardware, headerOnly, filter)
		if err != nil && (len(hardware.input) != 0 || headerOnly) && ctx.Err() == nil {
			frames, err = t.decodePreviews(ctx, dir, prefix, count, cells, hardware.software(), false, filter)
		}
		decodeErr = errors.Join(decodeErr, err)
		for _, i := range cells {
			if len(frames) > i {
				jpegs[i] = frames[i]
			}
		}
	}
	return jpegs, errors.Join(decodeErr, ctx.Err())
}

// Each clip contains one copied key packet. Timestamp each clip by its
// position in the list and require the corresponding output filename, so
// a dropped frame can never move later JPEGs into an earlier slot.
func (t *Thumbnails) decodePreviewBatch(ctx context.Context, dir, prefix string, count int, copied []int, hardware previewDecoder, filter string) ([][]byte, error) {
	var manifest strings.Builder
	manifest.WriteString("ffconcat version 1.0\n")
	for _, index := range copied {
		fmt.Fprintf(&manifest, "file %s%d.mkv\nduration 1\n", prefix, index)
	}
	list := filepath.Join(dir, "clips.ffconcat")
	if err := os.WriteFile(list, []byte(manifest.String()), 0600); err != nil {
		return nil, err
	}
	frames, err := t.decodePreviewTimeline(ctx, dir, "batch", len(copied), hardware, filter,
		[]string{"-protocol_whitelist", "file", "-f", "concat", "-safe", "1", "-auto_convert", "0", "-i", list})
	if err != nil {
		return nil, err
	}
	jpegs := make([][]byte, count)
	for i, index := range copied {
		jpegs[index] = frames[i]
	}
	return jpegs, nil
}

func (t *Thumbnails) decodePreviewTimeline(ctx context.Context, dir, prefix string, count int, hardware previewDecoder, filter string, inputArgs []string) ([][]byte, error) {
	args := []string{"-y", "-nostdin", "-hide_banner", "-loglevel", "error", "-xerror",
		"-copyts", "-filter_threads", "1", "-threads", "1", "-thread_type", "slice", "-skip_frame", "nokey", "-nofind_stream_info"}
	args = append(args, hardware.init...)
	args = append(args, hardware.input...)
	if hardware.scale != "" {
		args = append(args, "-hwaccel_output_format", "vaapi")
	}
	args = append(args, inputArgs...)
	args = append(args, "-map", "0:v:0", "-frames:v", strconv.Itoa(count), "-vf", hardware.filter(filter),
		"-c:v", "mjpeg", "-threads", "1", "-q:v", strconv.Itoa(t.quality), "-fps_mode", "passthrough",
		"-enc_time_base", "1:1000", "-f", "image2", "-frame_pts", "1", filepath.Join(dir, prefix+"-%d.jpg"))
	for i := range count {
		_ = os.Remove(filepath.Join(dir, fmt.Sprintf("%s-%d.jpg", prefix, i*1000)))
	}
	if err := t.runner.Run(ctx, Command{Path: t.ffmpegPath(), Args: args, PreviewPriority: true}); err != nil {
		return nil, err
	}
	jpegs := make([][]byte, count)
	for i := range count {
		raw, err := os.ReadFile(filepath.Join(dir, fmt.Sprintf("%s-%d.jpg", prefix, i*1000)))
		if err != nil {
			return nil, err
		}
		jpegs[i] = limitPreviewJPEG(raw)
		if jpegs[i] == nil {
			return nil, errInvalidPreviewJPEG
		}
	}
	return jpegs, nil
}

func (t *Thumbnails) decodePreviews(ctx context.Context, dir, prefix string, count int, copied []int, hardware previewDecoder, headerOnly bool, filter string) ([][]byte, error) {
	args := []string{"-y", "-nostdin", "-hide_banner", "-loglevel", "error", "-filter_threads", "1"}
	if hardware.strict {
		args = append(args, "-xerror")
	}
	args = append(args, hardware.init...)
	for _, index := range copied {
		args = append(args, "-threads", "1", "-thread_type", "slice", "-skip_frame", "nokey")
		if headerOnly {
			args = append(args, "-nofind_stream_info")
		}
		args = append(args, hardware.input...)
		args = append(args, "-i", filepath.Join(dir, prefix+strconv.Itoa(index)+".mkv"))
	}
	for input, index := range copied {
		args = append(args, "-map", fmt.Sprintf("%d:v:0", input), "-frames:v", "1", "-vf", hardware.filter(filter),
			"-c:v", "mjpeg", "-threads", "1", "-q:v", strconv.Itoa(t.quality),
			"-f", "image2", "-update", "1", filepath.Join(dir, strconv.Itoa(index)+".jpg"))
	}
	if hardware.strict {
		for _, index := range copied { // what an earlier decoder left
			_ = os.Remove(filepath.Join(dir, strconv.Itoa(index)+".jpg"))
		}
	}
	err := t.runner.Run(ctx, Command{Path: t.ffmpegPath(), Args: args, PreviewPriority: true})
	if hardware.strict && err != nil {
		return nil, err
	}
	var jpegs [][]byte
	found := 0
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
			found++
		} else {
			err = errors.Join(err, errInvalidPreviewJPEG)
		}
	}
	if jpegs == nil && err == nil {
		err = errors.New("seek preview decoded no frames")
	} else if headerOnly && found != len(copied) && err == nil {
		err = errors.New("seek preview did not decode every copied frame from headers")
	}
	return jpegs, err
}

var errInvalidPreviewJPEG = errors.New("seek preview produced an invalid JPEG")

func decodePreviewJPEG(raw []byte) image.Image {
	if !IsJPEG(raw) {
		return nil
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(raw))
	if err != nil || !kitimages.WithinRasterBudget(cfg) {
		return nil
	}
	img, err := jpeg.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil
	}
	return img
}

func limitPreviewJPEG(raw []byte) []byte {
	img := decodePreviewJPEG(raw)
	if img == nil {
		return nil
	}
	if len(raw) <= core.TrickplayMaxJPEGBytes {
		return raw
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

func previewGeometry(width int) string {
	return fmt.Sprintf("scale=%[1]d:%[2]d:flags=area:force_original_aspect_ratio=decrease:force_divisible_by=2,pad=%[1]d:%[2]d:(ow-iw)/2:(oh-ih)/2,setsar=1", width, core.TrickplayPreviewHeight)
}

// previewFileVersion is part of a stored preview's name. It changed when
// Matroska previews stopped copying the keyframe before the planned one, so
// files from before are not restored; they are rebuilt on next use, and the
// cache trim removes the old files oldest first.
const previewFileVersion = "seek-v2\x00"

func (t *Thumbnails) previewFile(key string, toneMapped bool) string {
	version := previewFileVersion
	if toneMapped {
		version = "seek-v3-hdr\x00" // Old HDR JPEGs were saved without tone mapping.
	}
	return filepath.Join(t.cacheDir, fmt.Sprintf("%x.bif", sha256.Sum256([]byte(version+key))))
}

// restorePreview reports whether it is safe to replace the file. A transient
// read error leaves the file alone so the next job can attempt the merge.
func (t *Thumbnails) restorePreview(key string, toneMapped bool) bool {
	return t.restorePreviewFrom(context.Background(), key, toneMapped, true, func(_ context.Context, path string) (*BIF, error) {
		bif, err := t.readPreview(path)
		if bif != nil {
			_ = os.Chtimes(path, time.Now(), time.Now())
		}
		return bif, err
	})
}

func (t *Thumbnails) restorePreviewFrom(ctx context.Context, key string, toneMapped, touchRestored bool, read func(context.Context, string) (*BIF, error)) bool {
	if t.cacheDir == "" {
		return true
	}
	t.mu.Lock()
	entry := t.entries[key]
	restored := entry.previewRestored
	t.mu.Unlock()
	path := t.previewFile(key, toneMapped)
	if restored {
		if touchRestored {
			_ = os.Chtimes(path, time.Now(), time.Now())
		}
		return true
	}
	bif, err := read(ctx, path)
	if ctx.Err() != nil {
		return false
	}
	if err != nil {
		t.log.Debug("read seek preview cache", "err", err)
		return false
	}
	if bif != nil {
		t.mu.Lock()
		local := entry.local
		t.mu.Unlock()
		for i := range bif.Len() {
			if ctx.Err() != nil {
				return false
			}
			// The saved file doesn't say how a frame of a whole minute was made.
			t.mergePreviewJPEG(key, bif.Time(i), bif.Frame(i), t.ahead.Own != nil && local && bif.Time(i)%core.TrickplayCoarseInterval == 0)
		}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if ctx.Err() != nil {
		return false
	}
	entry.previewRestored = true
	return true
}

// mergePreviewJPEG keeps a frame that is there, unless that one is rough and
// this one isn't.
func (t *Thumbnails) mergePreviewJPEG(key string, at time.Duration, raw []byte, rough bool) bool {
	if len(raw) > core.TrickplayMaxJPEGBytes || decodePreviewJPEG(raw) == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	entry := t.entries[key]
	if !rough && entry.ahead.rough[at] {
		entry.bytes -= int64(len(entry.frames[at]))
		delete(entry.frames, at)
		delete(entry.ahead.rough, at)
		delete(entry.ahead.pending, at)
	}
	// Copy each retained cell so it does not pin the file buffer.
	if !t.mergePreviewFrameLocked(key, at, bytes.Clone(raw)) {
		return false
	}
	if rough {
		entry.ahead.markRough(at)
	}
	return true
}

// storedPath is where another program would keep the preview of the file that
// one playback has open.
type storedPath struct {
	life context.Context // ends with that playback
	once sync.Once
	path string // with done guarded by mu
	done bool
}

// storedLife is how long src can have such a preview, or nil.
func storedLife(src core.TrickplaySource) context.Context {
	if src.StoredLifetime != nil {
		return src.StoredLifetime
	}
	return src.LocalLifetime
}

// storedPreviewPath asks for that place once per playback: the answer reads the
// beginning and the end of the film. Whether a preview is there by now is looked
// at each time, since it can still be made while the film plays. This never
// waits for the worker's question about the same playback.
func (t *Thumbnails) storedPreviewPath(src core.TrickplaySource) string {
	t.mu.Lock()
	known := t.storedPathLocked(src)
	done := known.done
	t.mu.Unlock()
	if !done {
		known.once.Do(func() { t.knowStoredPath(known, t.storedPreview(src.InputURL)) })
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return known.path
}

func (t *Thumbnails) knowStoredPath(known *storedPath, path string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	known.path, known.done = path, true
}

func (t *Thumbnails) storedPathLocked(src core.TrickplaySource) *storedPath {
	known, life := t.storedPaths[src.InputURL], storedLife(src)
	if known == nil || known.life != life {
		maps.DeleteFunc(t.storedPaths, func(_ string, p *storedPath) bool { return p.life.Err() != nil })
		if t.storedPaths == nil {
			t.storedPaths = make(map[string]*storedPath)
		}
		known = &storedPath{life: life}
		t.storedPaths[src.InputURL] = known
	}
	return known
}

// readStoredPreview returns the preview another program made for src. Only a
// file of the owner's folders has one; a missing or damaged file means Ether makes its own.
func (t *Thumbnails) readStoredPreview(src core.TrickplaySource) (string, *BIF) {
	life := storedLife(src)
	if t.storedPreview == nil || life == nil || life.Err() != nil {
		return "", nil
	}
	path := t.storedPreviewPath(src)
	if path == "" {
		return "", nil
	}
	bif, err := t.readPreview(path)
	if err != nil {
		t.log.Debug("read stored seek previews", "err", err)
		return "", nil
	}
	if bif == nil || bif.Len() == 0 {
		return "", nil
	}
	return path, bif
}

// loadStoredPreview fills the entry from a stored preview, so only frames it
// lacks are extracted.
func (t *Thumbnails) loadStoredPreview(src core.TrickplaySource) {
	t.mu.Lock()
	entry := t.entries[src.ReleaseID]
	done := entry == nil || entry.storedLoaded
	t.mu.Unlock()
	if done {
		return
	}
	_, bif := t.readStoredPreview(src)
	if bif == nil {
		return // It can still be made while this file plays.
	}
	if src.Current != nil && !src.Current() {
		return // The file has changed, and this preview can be the new one's.
	}
	t.useStoredPreview(src, bif)
}

func (t *Thumbnails) useStoredPreview(src core.TrickplaySource, bif *BIF) {
	frames := t.mergeStoredPreview(src.ReleaseID, src.Info.Duration, bif)
	t.mu.Lock()
	if entry := t.entries[src.ReleaseID]; entry != nil {
		entry.storedLoaded = true
	}
	t.mu.Unlock()
	t.log.Info("using stored seek previews", "key", src.ReleaseID, "stored", bif.Len(), "used", frames)
}

// mergeStoredPreview takes one frame for each of Ether's slots: the last one at
// or before it, if that is less than a slot old. The other program chooses its
// own interval, often far shorter than Ether's.
func (t *Thumbnails) mergeStoredPreview(key string, duration time.Duration, bif *BIF) (used int) {
	next := 0
	for _, slot := range intervalSlots(duration, t.interval) {
		for next < bif.Len() && bif.Time(next) <= slot {
			next++
		}
		if next == 0 || slot-bif.Time(next-1) >= t.interval {
			continue
		}
		if t.mergePreviewJPEG(key, slot, bif.Frame(next-1), false) {
			used++
		}
	}
	return used
}

// StoredTrickplayIndex finds a stored preview index with every frame it has.
func (t *Thumbnails) StoredTrickplayIndex(src core.TrickplaySource) string {
	if !t.TrickplayEnabled() {
		return ""
	}
	path, _ := t.readStoredPreview(src)
	return path
}

func (t *Thumbnails) readPreview(path string) (*BIF, error) {
	return t.readPreviewContext(context.Background(), path)
}

func (t *Thumbnails) readPreviewContext(ctx context.Context, path string) (*BIF, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if t.previewDisk != nil && filepath.Dir(path) == t.previewDisk.dir {
		release, ok := t.previewDisk.beginRead(path)
		if !ok {
			return nil, core.ErrNotAvailable
		}
		defer release()
	}
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(previewRestoreReader{ctx, file}, t.maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > t.maxBytes {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	bif, err := ParseBIF(data)
	if err != nil {
		return nil, nil
	}
	return bif, nil
}

type previewRestoreReader struct {
	context.Context
	io.Reader
}

func (r previewRestoreReader) Read(p []byte) (int, error) {
	if err := r.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}

func (t *Thumbnails) persistPreview(key string, toneMapped bool) {
	t.mu.Lock()
	entry := t.entries[key]
	t.mu.Unlock()
	t.persistEntry(key, entry, toneMapped, false)
}

func (t *Thumbnails) persistEntry(key string, entry *thumbEntry, toneMapped, ahead bool) {
	var maySave func() bool
	if ahead {
		maySave = t.ahead.MaySave
	}
	if t.cacheDir == "" || maySave != nil && !maySave() {
		return
	}
	// The last one to write has the latest frames.
	t.saveMu.Lock()
	defer t.saveMu.Unlock()
	t.mu.Lock()
	frames := make([]BIFFrame, 0, len(entry.frames))
	for at, frame := range entry.frames {
		// The ahead worker owns the first save of an unrequested frame.
		if ahead || !entry.ahead.pending[at] {
			frames = append(frames, BIFFrame{Time: at, JPEG: frame})
		}
	}
	t.mu.Unlock()
	// Fallback stills are for serving live requests. Saving them in the BIF
	// would duplicate a JPEG per empty slot and restore them as real frames.
	if len(frames) == 0 {
		return
	}
	saved, err := t.writePreview(t.previewFile(key, toneMapped), frames, maySave)
	if err != nil {
		t.log.Warn("save seek preview cache", "err", err)
	}
	if ahead && len(saved) != 0 {
		t.mu.Lock()
		for _, frame := range saved {
			if bytes.Equal(entry.frames[frame.Time], frame.JPEG) {
				delete(entry.ahead.pending, frame.Time)
			}
		}
		t.mu.Unlock()
	}
}

func (t *Thumbnails) writePreview(path string, frames []BIFFrame, maySave func() bool) ([]BIFFrame, error) {
	// The file budget includes the BIF header and index. Keep coarse
	// coverage first, then fill the remaining space with fine cells.
	slices.SortFunc(frames, func(a, b BIFFrame) int {
		aCoarse := a.Time%core.TrickplayCoarseInterval == 0
		bCoarse := b.Time%core.TrickplayCoarseInterval == 0
		if aCoarse != bCoarse {
			if aCoarse {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.Time, b.Time)
	})
	if t.previewDisk == nil {
		return nil, nil
	}
	budget := min(t.maxBytes, t.previewDisk.Budget())
	remaining := budget - bifHeaderSize - bifEntrySize
	kept := frames[:0]
	for _, frame := range frames {
		size := int64(len(frame.JPEG)) + bifEntrySize
		if size <= remaining {
			kept = append(kept, frame)
			remaining -= size
		}
	}
	if len(kept) == 0 {
		return nil, nil
	}
	committed, err := t.previewDisk.store(t.ctx, path, budget-remaining, maySave, func(w io.Writer) error {
		return WriteBIF(w, kept)
	})
	if !committed || err != nil {
		return nil, err
	}
	return kept, nil
}

// Existing staging files belong to an earlier worker. The store has not
// started writing yet, so its published BIFs can be left in place.
func removePreviewStagingFiles(dir string) {
	if dir == "" {
		return
	}
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".preview-") && entry.Type().IsRegular() {
			_ = os.Remove(filepath.Join(dir, entry.Name()))
		}
	}
}
