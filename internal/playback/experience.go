package playback

import (
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Viewer-experience accounting: how long a play took to show a picture and
// how often it stalled afterwards. It runs only where client timelines are
// already handled and costs a few comparisons per report.
const (
	// stallMinimum is the shortest inferred stall counted for clients that
	// report positions but no buffering state.
	stallMinimum = 3 * time.Second
	// stallSeekSlack tolerates position jitter before an interval reads
	// as a seek rather than playback.
	stallSeekSlack = 2 * time.Second
	// Jellyfin can echo a small position correction while the decoder opens.
	startupPositionAdvance = 250 * time.Millisecond
	// stallMaxInterval bounds the report gap an inferred stall may span; a
	// longer silence is a missing client, not buffering.
	stallMaxInterval = 2 * time.Minute
	// bufferingCap bounds one explicit buffering spell so a client that
	// vanished mid-buffer cannot add hours.
	bufferingCap = 10 * time.Minute
)

type experienceState struct {
	requestedAt time.Time // earliest play request; zero for a prepared-only source
	reported    bool      // a client timeline arrived
	clientStart time.Time // Jellyfin start can arrive before media delivery
	pictureAt   time.Time
	pausedAt    time.Time
	pausedOpen  bool
	startPaused time.Duration
	failure     string

	startupStillSince time.Time
	startupLastReport time.Time
	startupPosition   time.Duration
	startupAdvanced   bool
	startupStalled    bool

	// First report, the baseline for clients that only report positions.
	baseAt  time.Time
	basePos time.Duration

	// Explicit buffering (Plex timelines). A spell that began with a
	// position jump is a seek, not a stall.
	bufferingSince time.Time
	bufferingSeek  bool
	// Inferred stalls (Jellyfin, Emby, Silo).
	lastAt  time.Time
	lastPos time.Duration
	stalled bool

	events   int
	buffered time.Duration
}

// noteRequest records a play request; the earliest one wins.
func (e *experienceState) noteRequest(at time.Time) {
	if !at.IsZero() && (e.requestedAt.IsZero() || at.Before(e.requestedAt)) {
		e.requestedAt = at
	}
}

// observe accounts one client timeline report.
func (e *experienceState) observe(now time.Time, explicit bool, pos time.Duration, state string) {
	e.reported = true
	if e.pictureAt.IsZero() {
		e.observeStart(now, explicit, pos, state)
		if !e.pictureAt.IsZero() {
			e.observeStartupStill(now, pos, state)
		}
		return
	}
	e.observeStartupStill(now, pos, state)
	if explicit {
		if !e.bufferingSince.IsZero() && state != "buffering" {
			if d, ok := e.explicitStall(now); ok {
				e.events++
				e.buffered += d
			}
			e.bufferingSince, e.bufferingSeek = time.Time{}, false
		}
		if state == "buffering" && e.bufferingSince.IsZero() {
			e.bufferingSince = now
			// Players rebuffer after every seek or scrub: a buffering
			// report whose position left the playback line is the seek.
			e.bufferingSeek = !e.lastAt.IsZero() && (pos < e.lastPos-time.Second || pos-e.lastPos > now.Sub(e.lastAt)+stallSeekSlack)
		}
		if state == "playing" || state == "paused" {
			e.lastAt, e.lastPos = now, pos
		}
		return
	}
	if state != "playing" {
		e.lastAt, e.stalled = time.Time{}, false
		return
	}
	if e.lastAt.IsZero() {
		e.lastAt, e.lastPos = now, pos
		return
	}
	dt, dp := now.Sub(e.lastAt), pos-e.lastPos
	e.lastAt, e.lastPos = now, pos
	if dt <= 0 || dt > stallMaxInterval || dp < -time.Second || dp > dt+stallSeekSlack {
		// A seek, a clock step or a silent client: not evidence of a stall.
		e.stalled = false
		return
	}
	stall := dt - max(0, dp)
	if stall >= stallMinimum {
		e.buffered += stall
		if !e.stalled {
			e.events++
		}
	}
	e.stalled = stall >= stallMinimum && dp < time.Second
}

// A first picture followed by silence is not a stall. Require playing reports
// spanning the minimum duration while the initial playhead stays still.
func (e *experienceState) observeStartupStill(now time.Time, pos time.Duration, state string) {
	if e.startupAdvanced || e.startupStalled {
		return
	}
	if state != "playing" {
		e.startupStillSince = time.Time{}
		return
	}
	if e.startupLastReport.IsZero() {
		e.startupPosition = pos
	}
	if delta := pos - e.startupPosition; delta >= startupPositionAdvance || delta <= -startupPositionAdvance {
		e.startupAdvanced = true
		return
	}
	if gap := now.Sub(e.startupLastReport); e.startupStillSince.IsZero() || gap < 0 || gap > stallMaxInterval {
		e.startupStillSince = now
	}
	e.startupLastReport = now
	e.startupStalled = now.Sub(e.startupStillSince) >= stallMinimum
}

// observeJellyfinStart accepts the player's start event once its source has
// delivered media. Without a start event, even a final stop can confirm
// that the position advanced from the preceding playing sample.
func (e *experienceState) observeJellyfinStart(now time.Time, pos time.Duration, state string, started, delivered, wasPlaying bool) {
	if !e.pictureAt.IsZero() {
		return
	}
	if started && e.clientStart.IsZero() {
		e.clientStart = now
	}
	if delivered && !e.clientStart.IsZero() {
		e.pictureAt, e.failure = e.clientStart, ""
		return
	}
	if state == "stopped" && wasPlaying && pos > 0 {
		e.observeStart(now, false, pos, "playing")
	}
}

// observeStart waits for the first picture. Plex reports "playing" once it
// shows one; other clients report positions, so the first report whose
// position advanced proves a picture and dates it back by the advance.
func (e *experienceState) observeStart(now time.Time, explicit bool, pos time.Duration, state string) {
	if explicit {
		if state == "paused" {
			e.pausedOpen = true
			if e.pausedAt.IsZero() {
				e.pausedAt = now
			}
			return
		}
		if state == "playing" || state == "buffering" {
			e.pausedOpen = false
		}
		if !e.pausedAt.IsZero() {
			e.startPaused += max(0, now.Sub(e.pausedAt))
			e.pausedAt = time.Time{}
		}
		if state == "playing" {
			e.pictureAt = now
			e.lastAt, e.lastPos = now, pos
		}
		return
	}
	if e.baseAt.IsZero() || state == "paused" || state == "buffering" {
		e.baseAt, e.basePos = now, pos
		return
	}
	elapsed, advance := now.Sub(e.baseAt), pos-e.basePos
	if state == "playing" && elapsed > 0 && elapsed <= stallMaxInterval &&
		advance >= 0 && advance < startupPositionAdvance {
		// Keep the baseline so small, genuine advances can accumulate.
		return
	}
	e.baseAt, e.basePos = now, pos
	// Resume seeks and resets during a player retry are not evidence that
	// the decoder showed a frame. Use the new position as the next baseline.
	if state != "playing" || elapsed <= 0 ||
		elapsed > stallMaxInterval || advance <= 0 || advance > elapsed+stallSeekSlack {
		return
	}
	at := now.Add(-min(elapsed, advance))
	e.pictureAt, e.failure = at, ""
	if state == "playing" {
		e.lastAt, e.lastPos = now, pos
	}
}

// snapshot reports the accounting; nil until a play request or timeline.
func (e *experienceState) snapshot(now time.Time) *core.PlayExperience {
	if e.requestedAt.IsZero() && !e.reported {
		return nil
	}
	out := &core.PlayExperience{Requested: true, PausedOpen: e.pausedOpen && e.pictureAt.IsZero(), StartTime: -1, RequestedAt: e.requestedAt, StartFailure: e.failure, StartupStalled: e.startupStalled, BufferEvents: e.events, Buffering: e.buffered}
	if !e.pictureAt.IsZero() && e.failure == "" {
		out.Pictured, out.PicturedAt, out.StartPaused = true, e.pictureAt, e.startPaused
		if !e.requestedAt.IsZero() {
			out.StartTime = max(0, e.pictureAt.Sub(e.requestedAt)-e.startPaused)
		}
	}
	if d, ok := e.explicitStall(now); ok {
		out.BufferEvents++
		out.Buffering += d
	}
	return out
}

// stallCount returns the number of mid-play stalls observed so far, including
// an active explicit buffering spell once it crosses stallMinimum.
func (e *experienceState) stallCount(now time.Time) int {
	n := e.events
	if _, ok := e.explicitStall(now); ok {
		n++
	}
	return n
}

// explicitStall reports a Plex buffering spell as a stall: one that began
// mid-play (not with a seek) and lasted at least stallMinimum, the same
// floor inferred stalls use. Shorter blips and post-seek rebuffering are not
// counted.
func (e *experienceState) explicitStall(now time.Time) (time.Duration, bool) {
	if e.bufferingSince.IsZero() || e.bufferingSeek {
		return 0, false
	}
	d := min(max(0, now.Sub(e.bufferingSince)), bufferingCap)
	return d, d >= stallMinimum
}

// NotePlayRequest records when a frontend's play request for a prepared
// source arrived (for example a Jellyfin PlaybackInfo that planned and
// opened it). The earliest request wins.
func (m *Manager) NotePlayRequest(id string, at time.Time) {
	if s := m.lookup(id); s != nil {
		s.mu.Lock()
		s.exp.noteRequest(at)
		s.mu.Unlock()
	}
}

// NotePrerollHandoff keeps the elapsed feature setup before and after the
// preroll. A new feature request starts a fresh clock on the reused source.
func (m *Manager) NotePrerollHandoff(id string, clipAt, featureAt time.Time) {
	if s := m.lookup(id); s != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		e := &s.exp
		if !e.pictureAt.IsZero() || featureAt.IsZero() {
			return
		}
		if clipAt.IsZero() {
			e.requestedAt = featureAt
			e.startPaused = 0
			e.pausedAt = time.Time{}
		} else if !e.requestedAt.IsZero() && featureAt.After(e.requestedAt) {
			if e.requestedAt.After(clipAt) {
				clipAt = e.requestedAt
			}
			e.startPaused += max(0, featureAt.Sub(clipAt))
		}
		if e.clientStart.Before(featureAt) {
			e.clientStart = time.Time{}
		}
	}
}

// NotePlaybackInfoRead credits a broker file read to its PlaybackInfo request.
func (m *Manager) NotePlaybackInfoRead(id string) {
	if s := m.lookup(id); s != nil {
		s.mu.Lock()
		s.playbackInfoRead = true
		s.mu.Unlock()
	}
}

// NoteFailedStart marks a play whose client never showed a picture although
// it reported playing (a stalled start the server ended).
func (m *Manager) NoteFailedStart(id, reason string) {
	m.noteFailedStart(id, "Playback failed before first frame", reason, false)
}

// NotePlayerFailure records an error explicitly reported by the player.
// A failure after the first picture preserves the time already watched.
func (m *Manager) NotePlayerFailure(id string) {
	s := m.lookup(id)
	if s == nil {
		return
	}
	s.mu.Lock()
	started := !s.exp.pictureAt.IsZero() || s.startupMediaDeliveredLocked()
	existing := s.exp.failure
	if !started && existing == "" {
		s.exp.noteRequest(s.startedAt)
	}
	s.mu.Unlock()
	if existing != "" {
		return
	}
	const reason = "Playback failed"
	if started {
		m.emitEvent("error", s, errors.New(reason))
		return
	}
	m.NoteFailedStart(id, reason)
}

// NoteStalledStart handles a Plex guard that observed delivery but no picture.
// A provisional "playing" report can precede this diagnosis.
func (m *Manager) NoteStalledStart(id string) {
	s := m.lookup(id)
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.closed || s.caps.NoPlaybackTelemetry || s.viewing.watched > 0 || s.startupMediaDeliveredLocked() {
		s.mu.Unlock()
		return
	}
	s.exp.pictureAt = time.Time{}
	s.viewing.reached = 0
	s.mu.Unlock()
	m.NotePlayerFailure(id)
}

// NoteAdmissionRefusal records a capacity refusal on a prepared session.
func (m *Manager) NoteAdmissionRefusal(id, reason string) {
	m.noteFailedStart(id, "Refused: "+reason, reason, true)
}

func (m *Manager) noteFailedStart(id, message, reason string, refusal bool) {
	if s := m.lookup(id); s != nil && reason != "" {
		clean := OwnerError(errors.New(reason))
		s.mu.Lock()
		if s.closed || s.caps.NoPlaybackTelemetry || !s.exp.pictureAt.IsZero() ||
			(!refusal && s.startupMediaDeliveredLocked()) {
			s.mu.Unlock()
			return
		}
		if refusal {
			s.exp.noteRequest(s.startedAt)
		}
		s.exp.failure = clean
		s.mu.Unlock()
		m.log.Warn("playback start failed", "session", s.id, "reason", clean)
		m.recordTimeline(s, TimelineEvent{
			Kind:    "error",
			Level:   "error",
			Failing: true,
			Message: OwnerError(errors.New(message)),
			Detail:  clean,
		})
		snap := s.snapshot(m.now())
		m.emitSessionFailed(s, snap, "start", errors.New(clean))
		if refusal {
			snap.Source, snap.Resolution = nil, nil
			m.publishEvent(Event{Kind: "error", At: m.now(), Session: snap, Error: clean})
		}
	}
}
