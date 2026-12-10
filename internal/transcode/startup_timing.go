package transcode

import (
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// openingNote records how a session's HLS opening was planned, for the one
// "first segment sent" line.
type openingNote struct {
	plan      string // which opening the segment plan uses
	shortened bool   // the shortened copy opening applied
	skipped   string // the first condition that kept the shortened copy opening off
}

// Opening plans, as logged.
const (
	openingSteady        = "steady"
	openingRemux         = "short remux segments"
	openingRamp          = "fast-start ramp"
	openingOneClockRamp  = "fast-start ramp on one encoder run"
	openingContinuous    = "continuous opening"
	openingShortenedCopy = "shortened copy opening"
)

// shortCopyOpeningSkipped names the first unmet condition of the shortened
// copy opening (manager.go, shortenOpening), or "" when all hold. The
// shortened opening only exists for clients that hold their first media
// response for several leading segments (Plex for Roku): a player that
// starts on the first short segment would need the next, longer one sooner
// than a copy produced at little above real time can finish it.
func shortCopyOpeningSkipped(req core.HLSRequest, d core.Decision, fastStart bool, offset, span time.Duration) string {
	switch {
	case !d.VideoCopy:
		return "video is encoded"
	case req.StartupSegments <= 1:
		return "client starts on the first segment"
	case req.StartupSegments > replayOpeningCount:
		return "startup lead too long"
	case d.Container != ContainerMPEGTS:
		return "container " + d.Container
	case fastStart:
		return "encoded TS fast-start ramp"
	case req.AdaptiveHLS:
		return "adaptive HLS"
	case req.Resume != nil:
		return "authored-timeline resume"
	case req.SegmentDuration > 0:
		return "client segment duration"
	case req.FirstSegmentAt != 0 || offset != 0:
		return "starts mid-title"
	case span <= 0:
		return "unknown duration"
	case req.LiveInput || req.ArchiveInput:
		return "live or archive input"
	}
	return ""
}

// firstSegmentTiming is the startup summary of one session, taken under s.mu
// when its first media segment is ready and logged once it was sent.
type firstSegmentTiming struct {
	attrs []any
}

func (s *Session) firstSegmentTimingLocked(t, n int, waited time.Duration) *firstSegmentTiming {
	if s.firstSentLogged {
		return nil
	}
	now := time.Now()
	hw := false
	if s.cur != nil {
		hw = s.cur.hw
	}
	attrs := []any{"segment", n, "track", t,
		"sinceSessionStartMs", now.Sub(s.created).Milliseconds(),
		"waitedMs", waited.Milliseconds(),
		"kind", s.decision.Kind, "videoCopy", s.decision.VideoCopy, "hw", hw, "container", s.container,
		"ffmpegStarts", s.runSeq,
		"opening", s.openingNote.plan, "shortenedOpening", s.openingNote.shortened}
	if s.openingNote.skipped != "" {
		attrs = append(attrs, "shortenedOpeningSkipped", s.openingNote.skipped)
	}
	if !s.firstFFmpegAt.IsZero() {
		attrs = append(attrs, "sessionToFFmpegMs", s.firstFFmpegAt.Sub(s.created).Milliseconds(),
			"ffmpegToReadyMs", now.Sub(s.firstFFmpegAt).Milliseconds())
	}
	if !s.playbackStartedAt.IsZero() {
		attrs = append(attrs, "sincePlaybackStartMs", now.Sub(s.playbackStartedAt).Milliseconds())
	}
	return &firstSegmentTiming{attrs: attrs}
}

// logFirstSegmentSent writes the summary once, after the segment was sent.
func (s *Session) logFirstSegmentSent(timing *firstSegmentTiming) {
	if timing == nil {
		return
	}
	s.mu.Lock()
	if s.firstSentLogged {
		s.mu.Unlock()
		return
	}
	s.firstSentLogged = true
	s.mu.Unlock()
	s.log.Info("first segment sent", timing.attrs...)
}
