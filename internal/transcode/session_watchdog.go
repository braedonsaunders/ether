package transcode

import (
	"fmt"
	"time"
)

// runWatchdog observes actual encoder advancement, not periodic progress
// reports with the same values. A paused encoder is deliberately excluded.
// Its state belongs only to the watch goroutine.
type runWatchdog struct {
	at       time.Time
	frame    int64
	out      time.Duration
	segments int

	startupCheckedAt time.Time
	startupInputWait time.Duration
}

func (w *runWatchdog) check(s *Session, r *run) {
	s.mu.Lock()
	var stop Process
	defer func() {
		s.mu.Unlock()
		if stop != nil {
			stop.Stop()
		}
	}()
	// Reserve half the request budget for a replacement encoder. Progress frames
	// alone do not satisfy DASH startup: a driver may advance forever without
	// publishing a playable fragment. This applies only to the active,
	// unpaused hardware run. The session excludes each timed-out device.
	budget := min(s.m.opts.manifestWait, s.m.opts.segmentTimeout) / 2
	timeout := s.m.opts.stallTimeout
	now := time.Now()
	age := now.Sub(r.started)
	r.progressMu.Lock()
	progress := r.progress
	r.progressMu.Unlock()
	// The subtitle track is staged before launch. Keep the startup grace
	// for a text-burn encoder still consuming its input before frame 0.
	readTimeout := timeout
	if readTimeout <= 0 {
		readTimeout = budget // DASH startup still runs with stall detection disabled.
	}
	burnPreload := r.textBurn && readTimeout > 0 && progress.Frame == 0 && r.produced == 0 &&
		age < burnPreloadGrace && r.burnInput.flowing(now, r.started, readTimeout)
	decodeFlowing := r.decodeCorruption != nil && timeout > 0 && r.decodeInput.flowing(now, timeout)
	startup := s.isDASH() && !s.liveInput && !s.closed && s.cur == r && !r.finished && !r.stopped &&
		!r.stalled && !r.paused && r.hw && !s.forceCPU && !s.inputFailed && r.produced == 0 && budget > 0
	deviceFailed := false
	if startup {
		if w.startupCheckedAt.IsZero() {
			w.startupCheckedAt = r.started
		}
		var inputWaiting bool
		if r.inputWait != nil {
			inputWaiting = r.inputWait.EncoderInputWaitingForData()
		} else {
			inputWaiting = s.stalledInputLocked(r.startSeg)
		}
		if inputWaiting {
			// A response with no source bytes ready cannot feed FFmpeg.
			// Leave its encoder running and exclude the wait from its budget.
			w.startupInputWait += now.Sub(w.startupCheckedAt)
			deviceFailed = age >= budget && r.stderr != nil && r.hardwareInit.failed(r.stderr.String())
			if !deviceFailed {
				w.startupCheckedAt = now
				w.at = now
				return
			}
		}
	}
	w.startupCheckedAt = now
	if startup && (deviceFailed || !burnPreload && age-w.startupInputWait >= budget) {
		select {
		case <-r.proc.Done():
			return
		default:
		}
		err := fmt.Errorf("transcode: hardware DASH startup exceeded %s", budget)
		coolDownWatchdogDevice(r)
		if progress.Frame == 0 && decodeFlowing && s.fallbackDecodeLocked(r, stalledDecodeFallback, err.Error()) {
			stop = r.proc
			return
		}
		r.hardwareFailure = err.Error()
		r.stalled = true
		if !s.deferVAAPIRungLocked(r, "VAAPI DASH startup timed out", err) {
			s.gpuFailover.reject(r.spec.Accel, "hardware DASH startup timed out")
			s.log.Warn("hardware encoder startup timed out; retrying", "run", r.seq, "segment", r.startSeg)
		}
		r.proc = failedProc{Process: r.proc, err: err}
		stop = r.proc
		return
	}
	liveVideoCopy := s.liveInput && !s.archiveInput && r.spec.Decision.VideoCopy && r.spec.Info.Video() != nil
	if timeout <= 0 || (s.liveInput && !liveVideoCopy && r.decodeCorruption == nil) || s.closed || s.cur != r || r.finished || r.stopped || r.stalled {
		return
	}
	if liveVideoCopy {
		// Audio and muxer progress can continue while live video stops. Wait
		// for a positive frame counter before using it as a video clock.
		if w.at.IsZero() || r.paused || progress.Frame <= 0 || progress.Frame != w.frame {
			w.at, w.frame = now, progress.Frame
			return
		}
		if now.Sub(w.at) >= timeout {
			select {
			case <-r.proc.Done():
				return
			default:
			}
			err := fmt.Errorf("live video made no progress for %s", timeout)
			r.stalled = true
			s.log.Warn("stalled live video; reconnecting", "run", r.seq, "segment", r.next(), "timeout", timeout)
			r.proc = failedProc{Process: r.proc, err: err}
			stop = r.proc
		}
		return
	}
	if inputRefused(r.inputWait) {
		// The source's server refuses and the input waits for it. A new encoder would
		// get no more, and the wait has its own end.
		w.at = now
		return
	}
	// A subtitle request waiting on this run is a client waiting too.
	waiting := decodeFlowing || len(s.inflight) > 0 || s.subtitleDemandLocked(r.track) >= r.next()
	if w.at.IsZero() || !waiting || r.paused || progress.Frame > w.frame || (!decodeFlowing && progress.OutTime > w.out) || r.produced > w.segments {
		w.at = now
		w.frame = progress.Frame
		w.out = progress.OutTime
		w.segments = r.produced
		return
	}
	if !s.liveInput && !s.inputFailed && s.handoff == nil && now.Sub(w.at) >= min(goneRest, timeout) && inputGoneFor(r) && s.clientNearLocked(r.next()) {
		// FFmpeg asks for its input again and again before it ends. A player that asks for
		// the piece anew can replace the encoder each time before that, so that none ends.
		s.endGoneLocked(r)
		s.stopRunForLocked("the source did not come back")
		s.broadcastLocked()
		return
	}
	if burnPreload || now.Sub(w.at) < timeout {
		return
	}
	select {
	case <-r.proc.Done():
		return
	default:
	}
	err := fmt.Errorf("transcode: encoder made no progress for %s", timeout)
	if decodeFlowing && !inputGone(r.inputWait) && s.fallbackDecodeLocked(r, stalledDecodeFallback, err.Error()) {
		coolDownWatchdogDevice(r)
		stop = r.proc
		return
	}
	if s.liveInput {
		return
	}
	r.stalled = true
	s.log.Warn("stalled encoder; restarting", "run", r.seq, "segment", r.next(), "timeout", timeout)
	coolDownWatchdogDevice(r)
	r.proc = failedProc{Process: r.proc, err: err}
	stop = r.proc
}

// inputRefused reports an encoder input that waits for a refusing server.
func inputRefused(lease any) bool {
	input, ok := lease.(interface{ EncoderInputRefused() bool })
	return ok && input.EncoderInputRefused()
}

// inputGone reports an encoder input whose server didn't come back in time.
func inputGone(lease any) bool {
	input, ok := lease.(interface{ EncoderInputGone() bool })
	return ok && input.EncoderInputGone()
}

// inputGoneFor is inputGone, noticed by a run itself. One that was put off and begins
// later asks the server anew.
func inputGoneFor(r *run) bool {
	input, ok := r.inputWait.(interface{ EncoderInputGoneSince(time.Time) bool })
	return ok && input.EncoderInputGoneSince(r.started)
}

// goneRest is how long an encoder may still work on what it has read when its input is gone.
const goneRest = 3 * time.Second

// endGoneLocked ends the conversion with one error: the player needs what the film's
// server, which didn't come back, still has. That is no fault of the encoder, the graphics
// card or the title, and a new run would get no more. A player that is only near has some
// pieces left. When it leaves before the gap, it has missed nothing.
func (s *Session) endGoneLocked(r *run) {
	s.failErr, s.inputFailed, s.goneInput, s.goneAt = errInputExhausted, true, r.inputWait, r.next()
	asked := s.lastReq >= s.goneAt
	for n := range s.inflight {
		asked = asked || n >= s.goneAt
	}
	if asked {
		s.missedGoneLocked()
	}
	s.log.Warn("the film's source did not come back; ending the conversion", "run", r.seq, "segment", r.next(), "playhead", s.lastReq)
}

// missedGoneLocked tells once that the player asks for what a server that didn't come back
// still has.
func (s *Session) missedGoneLocked() {
	if lease := s.goneInput; lease != nil {
		s.goneInput = nil
		go inputMissed(lease) // it asks playback, which has locks of its own
	}
}

// askedForMoreLocked notes a request for the playlist. One that still grows never lists the
// missing piece, so a player that has asked for the last one asks for the list again instead.
func (s *Session) askedForMoreLocked() {
	grows := s.total == 0 || s.measuredMKV && !s.measuredMKVFull && !s.measuredMKVEOF
	if s.goneInput != nil && grows && s.lastReq >= s.goneAt-1 {
		s.missedGoneLocked()
	}
}

// inputMissed says that the player needs what such an input doesn't give any more.
func inputMissed(lease any) {
	if input, ok := lease.(interface{ EncoderInputMissed() }); ok && inputGone(lease) {
		input.EncoderInputMissed()
	}
}

// inputClock measures how long an encoder has given nothing. The time in which its
// source refused doesn't count, and afterwards the encoder has its whole time again.
type inputClock struct {
	lease any
	from  time.Time
}

func (c *inputClock) since(now time.Time) time.Duration {
	if inputRefused(c.lease) {
		c.from = now
	}
	return now.Sub(c.from)
}

// A timeout can come from the input, muxer or host. Keep the watchdog's
// playback recovery, but share a cooldown only with explicit device evidence.
func coolDownWatchdogDevice(r *run) {
	if r.stderr != nil && r.hardwareInit.failed(r.stderr.String()) {
		coolDownHardwareProcess(r.proc)
	}
}

// takeStallRetry caps even short-progress/repeated-stall cycles.
func (s *Session) takeStallRetry(now time.Time) bool {
	kept := s.stallRestarts[:0]
	for _, at := range s.stallRestarts {
		if now.Sub(at) < 2*time.Minute {
			kept = append(kept, at)
		}
	}
	s.stallRestarts = kept
	if len(kept) >= 3 {
		return false
	}
	s.stallRestarts = append(kept, now)
	return true
}

// burnPreloadGrace caps how long a text-burn run may stay frameless while its
// input is still being read.
const burnPreloadGrace = 4 * time.Minute
