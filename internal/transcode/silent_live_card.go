package transcode

import (
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// silentLiveCard is how long a card may work on a live channel, and how much of its
// film it may have been given, before the first picture comes out.
const silentLiveCard = 3 * time.Second

var errSilentLiveCard = errors.New("transcode: the card gave no picture of the channel back")

// cardIsSilent reports a card that was given that much of a channel since from and has
// not made a picture of it. A provider that sends nothing never counts against it.
func cardIsSilent(given func(time.Time) (time.Duration, time.Time), from time.Time) bool {
	if given == nil {
		return false
	}
	media, first := given(from)
	return media >= silentLiveCard && !first.IsZero() && time.Since(first) >= silentLiveCard
}

// leaveSilentCard lets the processor go on with a live channel whose card takes every
// picture in and gives none back. Such an encoder doesn't end, so nothing else notices.
// It holds for this stream only and happens once: nothing is remembered about the card,
// and the next start takes it again. The processor's run begins where the card's began.
func (s *Session) leaveSilentCard(r *run) bool {
	s.mu.Lock()
	waits := s.awaitsLiveCardLocked(r)
	s.mu.Unlock()
	if !waits || !cardIsSilent(s.liveInputGiven, r.requested) {
		return false
	}
	s.mu.Lock()
	if !s.awaitsLiveCardLocked(r) {
		s.mu.Unlock()
		return false
	}
	proc := r.proc
	encoder, _ := videoEncoder(r.spec.Decision.VideoCodec, core.HWAccel{}, r.spec.Features)
	s.forceCPU, s.leftCard, r.leftCard, r.stalled = true, true, true, true
	r.proc = failedProc{Process: proc, err: errSilentLiveCard}
	s.log.Warn("the card gives no picture of this channel back; the processor goes on with it", "run", r.seq, "segment", r.next(), "hwaccel", r.spec.Accel.Name)
	s.emitTranscodeFallback(r.spec.Accel.Name, encoder, "the card gave no picture of the channel back")
	s.mu.Unlock()
	proc.Stop()
	return true
}

// awaitsLiveCardLocked reports a card's run on a live channel that has made no picture.
func (s *Session) awaitsLiveCardLocked(r *run) bool {
	if !s.liveInput || s.archiveInput || s.liveInputGiven == nil || !r.hw || r.produced > 0 || s.forceCPU || s.m.opts.hardwareOnly ||
		s.closed || s.cur != r || r.finished || r.stopped || r.stalled || r.paused || !r.spec.Decision.EncodesVideo(r.spec.Info) {
		return false
	}
	select {
	case <-r.proc.Done():
		return false
	default:
	}
	r.progressMu.Lock()
	defer r.progressMu.Unlock()
	return r.progress.Frame == 0
}

// LeftCard reports a session that has gone from a silent card to the processor.
func (s *Session) LeftCard() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.leftCard
}
