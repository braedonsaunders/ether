package transcode

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

var (
	_ core.RecoveryBufferSource    = (*Session)(nil)
	_ core.BufferedInputSwapper    = (*Session)(nil)
	_ core.ReplacementOutputWaiter = (*Session)(nil)
	_ core.InputSwapState          = (*Session)(nil)
	_ core.DamagedSegmentSkipper   = (*Session)(nil)
)

func (s *Session) CurrentSwapInput() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.input
}

// WaitForReplacementOutput waits for the first segment at the handoff and
// for the published sequence from the current playhead to reach past it.
// This is server-side publication evidence, not client delivery or decode.
func (s *Session) WaitForReplacementOutput(ctx context.Context, input string) error {
	for {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return errors.New("transcode: session closed")
		}
		if s.input != input || s.recoverySeekAt != s.swapSeekAt {
			s.mu.Unlock()
			return core.ErrReplacementSuperseded
		}
		if s.inputFailed {
			cause := s.failErr
			s.mu.Unlock()
			if cause != nil {
				return fmt.Errorf("transcode: replacement input failed: %w", cause)
			}
			return errors.New("transcode: replacement input failed")
		}
		b := s.recoveryBufferLocked()
		track := min(max(0, s.wantTrack), len(s.completedDeliveries)-1)
		delivered := track >= 0 && b.Position > s.segStart(s.swapBoundary) && s.completedDeliveries[track][s.swapBoundary]
		if delivered || b.ReadyUntil > max(b.Position, s.segStart(s.swapBoundary)) {
			if s.inputRecoveryPending {
				s.inputRecoveryPending = false
				s.broadcastLocked()
			}
			s.mu.Unlock()
			return nil
		}
		changed := s.changed
		s.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (s *Session) RecoveryBuffer() core.RecoveryBuffer {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.recoveryBufferLocked()
}

func (s *Session) recoveryBufferLocked() core.RecoveryBuffer {
	return s.bufferFromLocked(max(0, s.lastReq), false)
}

// PreviewBuffer starts at the viewer, even when the player has already
// fetched and released segments well ahead of the picture.
func (s *Session) PreviewBuffer(at time.Duration) core.RecoveryBuffer {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bufferFromLocked(s.segForOffsetLocked(at), true)
}

func (s *Session) bufferFromLocked(start int, preview bool) core.RecoveryBuffer {
	b := core.RecoveryBuffer{Position: s.segStart(start), ReadyUntil: s.segStart(start), SeekAt: s.recoverySeekAt}
	if s.closed || len(s.done) == 0 {
		return b
	}
	track := min(max(0, s.wantTrack), len(s.done)-1)
	audio := s.audioTrackLocked()
	ready := func(t, n int) bool {
		return s.done[t][n] || preview && s.completedDeliveries[t][n]
	}
	for n := start; n < start+512 && (s.total <= 0 || n < s.total); n++ {
		if !ready(track, n) || audio >= 0 && audio < len(s.done) && !ready(audio, n) {
			break
		}
		b.ReadyUntil = s.segStart(n + 1)
	}
	if preview {
		return b
	}
	for n := start; n < start+512 && (s.total <= 0 || n < s.total); n++ {
		if !s.completedDeliveries[track][n] || audio >= 0 && audio < len(s.done) && !s.completedDeliveries[audio][n] {
			break
		}
		b.DeliveredUntil = s.segStart(n + 1)
	}
	return b
}

type stalledEncoderInput struct {
	url      string
	position time.Duration
	seekAt   time.Time
	pending  func() bool
}

// NoteStalledInput wakes requests waiting for unpublished media. Published
// segments remain usable while playback opens a replacement.
func (s *Session) NoteStalledInput(input string, position time.Duration, seekAt time.Time, pending func() bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed && input == s.input && seekAt == s.recoverySeekAt {
		s.stalledInput = stalledEncoderInput{input, position, seekAt, pending}
		if s.changed != nil {
			s.broadcastLocked()
		}
	}
}

func (s *Session) stalledInputLocked(segment int) bool {
	stall := s.stalledInput
	if stall.pending == nil || stall.url != s.input || stall.seekAt != s.recoverySeekAt {
		return false
	}
	if segment != InitSegment {
		at := s.segForOffsetLocked(stall.position)
		if segment < at-s.restartLimit() || segment > at+s.restartLimit() {
			return false // let an independent seek move the encoder
		}
	}
	return stall.pending()
}
