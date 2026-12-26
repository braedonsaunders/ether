package transcode

import (
	"slices"
	"strings"
	"time"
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
// waits for sound that never comes (#2041). A card or a source that fails says so too.
func (r *run) ranEmpty(stderr string) bool {
	if r.stalled || r.produced > 0 || r.startSeg <= 0 || r.hardwareFailure != "" || r.decodeFallback != "" {
		return false
	}
	said := strings.ToLower(stderr)
	if !strings.Contains(said, "no filtered frames for output stream") || !strings.Contains(said, "output file is empty") && !strings.Contains(said, "cannot write moov atom") {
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
