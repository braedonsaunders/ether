package transcode

import (
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// endSlack is how long before its measured length a film's picture may end. Sound and
// credits often run on for some seconds.
const endSlack = time.Minute

// measuredEndLocked is the length of the source that plays now, or zero when nobody has
// measured it. A film is never ended at an estimate.
func (s *Session) measuredEndLocked() time.Duration {
	if s.liveInput || s.archiveInput || s.info.Estimated || s.info.DurationEstimated {
		return 0
	}
	return s.info.Duration
}

// pastEndLocked reports a segment that begins where the source has ended already. The
// segments were counted from the first copy; the one that took over can be shorter.
func (s *Session) pastEndLocked(n int) bool {
	end := s.measuredEndLocked()
	return end > 0 && n > 0 && s.segStart(n) >= end
}

// nearEndLocked reports a segment that begins in the last minute of the source.
func (s *Session) nearEndLocked(n int) bool {
	end := s.measuredEndLocked()
	return end > 0 && n > 0 && s.segStart(n) >= end-endSlack
}

// ranEmpty reports a run that found no picture where it began, and nothing else wrong.
// With E-AC-3 or AC-3 copied into fMP4, ffmpeg ends such a run with an error: the header
// waits for sound that never comes (#2041). DASH crashes on some processors, whatever the
// sound is. A card or a source that fails says so too.
func (r *run) ranEmpty(stderr string) bool {
	if r.stalled || r.produced > 0 || r.startSeg <= 0 || r.hardwareFailure != "" || r.decodeFallback != "" {
		return false
	}
	said := strings.ToLower(stderr)
	if !strings.Contains(said, "no filtered frames for output stream") || !strings.Contains(said, "output file is empty") && !strings.Contains(said, "cannot write moov atom") && !dividedByZero(r.err) {
		return false
	}
	for line := range strings.Lines(said) {
		has := func(word string) bool { return strings.Contains(line, word) }
		if slices.ContainsFunc([]string{"cannot write moov atom", "output file is empty", "error writing trailer", "error muxing a packet",
			"terminating thread with return code", "task finished with error code", "conversion failed", "no edit list to move"}, has) {
			continue
		}
		if slices.ContainsFunc([]string{"error", "fail", "invalid", "unable", "support", "impossible", "cannot", "could not", "corrupt",
			"missing", "not found", "no such", "no device", "timed out", "refused", "reset", "prematurely", "denied"}, has) {
			return false
		}
	}
	return true
}

// silentCard is a graphics card that found no picture at a segment and gave no reason,
// while the processor looks at the same place. A nil hw is none.
type silentCard struct {
	hw  *core.HWAccel
	seg int
}

// askProcessorLocked looks once with the processor where a card found no picture and gave
// no reason: the source can be over there, or the card can't read it. It returns false
// when the processor has looked, can't, or has nothing to look for.
func (s *Session) askProcessorLocked(r *run) bool {
	if !r.hw || s.forceCPU || s.emptyRuns > 0 || s.pastEndLocked(r.startSeg) || s.m.opts.hardwareOnly {
		return false
	}
	s.log.Info("the card found no picture here; looking with the processor", "run", r.seq, "segment", r.startSeg, "hwaccel", r.spec.Accel.Name)
	hw := r.spec.Accel
	s.silentCard, s.forceCPU = silentCard{&hw, r.startSeg}, true
	if err := s.retryRunHardwareLocked(r.startSeg, r.spec.BigProbe, "no picture from the card"); err != nil {
		s.failErr = err
	}
	return true
}

// judgeSilentCardLocked sets the card aside once the processor has made a picture where
// the card found none. A segment with nothing but sound is no picture. When the processor
// ends without one, or has begun at another place, the card was right.
func (s *Session) judgeSilentCardLocked(r *run, ended bool) {
	card := s.silentCard
	if card.hw == nil || r.hw || s.cur != r {
		return
	}
	r.progressMu.Lock()
	picture := r.progress.Frame > 0
	r.progressMu.Unlock()
	if !picture && !ended {
		return
	}
	s.silentCard = silentCard{}
	if !picture || r.startSeg != card.seg {
		s.forceCPU = false
		return
	}
	encoder, _ := r.spec.videoEncoder()
	s.emitTranscodeFallback(card.hw.Name, encoder, "hardware video reader delivered no picture")
	if s.m.recordHardwareFailure(*card.hw) {
		go s.m.notifyChange()
	}
}
