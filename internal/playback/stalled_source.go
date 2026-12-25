package playback

import (
	"context"
	"errors"
	"net"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

var errStalledPlaybackRead = errors.New("playback: source read made no progress")

type stalledReleaseKey struct {
	title   core.RatingKey
	release string
}

type stalledFileRange struct {
	name           string
	size           int64
	offset, length int64
}

func (m *Manager) recoverStalledRead(s *session, g *generation, hls core.HLSSession, seekSource core.RecoveryBufferSource, recovery core.RecoveryBuffer, read *sourceRead, now time.Time, realPlay bool) {
	if s.current() != g || !g.reads.contains(read) {
		return
	}
	previous := g.deadRead.Swap(read)
	if previous != read {
		m.rememberStalledRead(g, read)
		// A live read that made no progress is source evidence on its
		// own. Keep the verdict even if this client can't switch sources.
		if observer, ok := m.deps.Resolver.(core.PlaybackSourceSpeedObserver); ok && realPlay {
			g.observePlaybackSpeed(observer, s.ident.key, now, true)
		}
	}

	at := g.directFailureTime(read.offset)
	if position, ok := hls.(core.PlaybackPosition); ok {
		at = position.RequestedPosition()
	}
	if output, ok := hls.(interface {
		NoteStalledInput(string, time.Duration, time.Time, func() bool)
	}); ok && previous != read {
		output.NoteStalledInput(m.urlFor(g), at, recovery.SeekAt, func() bool { return g.reads.contains(read) })
	}

	attempted := g.deadReadAttempt.Load()
	sameRange := attempted != nil && attempted.offset == read.offset && attempted.length == read.length
	if !sameRange {
		if m.startDownFailover(s, g, at, failoverOpts{
			reason: "media source stalled", hardStall: true, followPlayer: true, preserveBuffer: true,
			stillNeeded: func() bool {
				s.mu.Lock()
				active := s.cur == g && !s.closed && s.viewerState != "paused" && s.viewerState != "stopped"
				s.mu.Unlock()
				return active && (seekSource == nil || seekSource.RecoveryBuffer().SeekAt == recovery.SeekAt)
			},
		}) {
			g.deadReadAttempt.Store(read)
		}
	}
	if read.interrupt != nil {
		read.interrupt(errStalledPlaybackRead)
	}
}

// noteUnansweredRead keeps the place of a read that its host never answered, so
// that the next play asks for that place before it takes the copy again. A play
// that has not begun, or whose copy may not be replaced, ends before the slower
// watch over a running play would notice.
func (m *Manager) noteUnansweredRead(g *generation, read *sourceRead) {
	if read != nil {
		m.rememberStalledRead(g, read)
	}
}

// unanswered reports an error that says only that the time to answer ran out.
func unanswered(err error) bool {
	var ne net.Error
	return errors.Is(err, errDirectReadDeadline) || errors.Is(err, context.DeadlineExceeded) || errors.As(err, &ne) && ne.Timeout()
}

// noteUnansweredStart sets a copy aside for the next automatic choice when a press of
// Play that was bound to it ran out of time and nothing of it arrived. The choice that
// follows would ask the same silent server again. When there is no other copy it is
// taken all the same.
func (m *Manager) noteUnansweredStart(ctx context.Context, s *session, err error) {
	var picked *core.PickedVersionError
	if errors.As(err, &picked) && picked.Cause != nil {
		err = picked.Cause
	}
	if !s.exact || s.prefer == "" || !core.ExplicitPlay(ctx) || errors.Is(ctx.Err(), context.Canceled) || m.ctx.Err() != nil ||
		startupArriving(ctx) || errors.Is(err, core.ErrPlaybackSourceArriving) || transientDatabaseOpen(err) ||
		!errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, core.ErrPlaybackSourceTimeout) {
		return
	}
	for _, other := range []error{core.ErrPreparing, core.ErrStreamLimit, core.ErrJobsBusy} {
		if errors.Is(err, other) {
			return // says nothing about the copy
		}
	}
	m.noteTransientAttemptFailure(s.ident.key, s.title, &core.Resolution{Release: core.Release{ID: s.prefer}}, err)
}

func (m *Manager) rememberStalledRead(g *generation, read *sourceRead) {
	if read.length <= 0 {
		return
	}
	key := stalledReleaseKey{g.sess.ident.key, g.releaseID()}
	span := stalledFileRange{g.src.Name(), g.src.Size(), read.offset, read.length}
	m.stalledMu.Lock()
	defer m.stalledMu.Unlock()
	if m.stalledRanges == nil {
		m.stalledRanges = make(map[stalledReleaseKey]map[stalledFileRange]uint64)
	}
	if m.stalledRanges[key] == nil {
		m.stalledRanges[key] = make(map[stalledFileRange]uint64)
	}
	m.stalledVersion++
	m.stalledRanges[key][span] = m.stalledVersion
}

func (m *Manager) releaseNeedsStallVerification(key core.RatingKey, id string) bool {
	m.stalledMu.Lock()
	defer m.stalledMu.Unlock()
	return len(m.stalledRanges[stalledReleaseKey{key, id}]) != 0
}

func (m *Manager) clearStalledRangeLocked(key stalledReleaseKey, span stalledFileRange) {
	delete(m.stalledRanges[key], span)
	if len(m.stalledRanges[key]) == 0 {
		delete(m.stalledRanges, key)
		delete(m.stalledChecked, key)
	}
}

// Only a successful read covering the failed range can repair its verdict.
func (m *Manager) noteStalledRangeRead(g *generation, offset, length int64) {
	if read := g.deadRead.Load(); read != nil && offset <= read.offset && offset+length >= read.offset+read.length {
		g.deadRead.CompareAndSwap(read, nil)
	}
	if read := g.deadReadAttempt.Load(); read != nil && offset <= read.offset && offset+length >= read.offset+read.length {
		g.deadReadAttempt.CompareAndSwap(read, nil)
	}
	key := stalledReleaseKey{g.sess.ident.key, g.releaseID()}
	m.stalledMu.Lock()
	defer m.stalledMu.Unlock()
	for span := range m.stalledRanges[key] {
		if offset <= span.offset && offset+length >= span.offset+span.length &&
			g.src.Name() == span.name && g.src.Size() == span.size {
			m.clearStalledRangeLocked(key, span)
		}
	}
}

func (m *Manager) verifyStalledRanges(parent context.Context, g *generation) error {
	key := stalledReleaseKey{g.sess.ident.key, g.releaseID()}
	m.stalledMu.Lock()
	pending := make(map[stalledFileRange]uint64, len(m.stalledRanges[key]))
	for span, version := range m.stalledRanges[key] {
		if g.src.Name() == span.name && g.src.Size() == span.size {
			pending[span] = version
		}
	}
	checked, failed := m.stalledChecked[key]
	m.stalledMu.Unlock()
	if len(pending) == 0 {
		return nil
	}
	// One start can come to the same copy twice: as the copy it was bound to, and
	// then as the best one there is. Its time is too short to wait twice.
	if failed && m.now().Sub(checked) < core.PlayStartBudget {
		return core.ErrSourceUnavailable
	}
	ctx, cancel := context.WithTimeout(parent, 3*time.Second)
	defer cancel()
	for span, version := range pending {
		if _, err := m.trialSourceRange(ctx, g, span.offset, span.length); err != nil {
			if parent.Err() == nil {
				m.stalledMu.Lock()
				if m.stalledChecked == nil {
					m.stalledChecked = make(map[stalledReleaseKey]time.Time)
				}
				m.stalledChecked[key] = m.now()
				m.stalledMu.Unlock()
				m.log.Info("a copy that stopped answering still doesn't answer", "release", g.releaseID(), "offset", span.offset)
			}
			return errors.Join(core.ErrSourceUnavailable, err)
		}
		m.stalledMu.Lock()
		if m.stalledRanges[key][span] == version {
			m.clearStalledRangeLocked(key, span)
		}
		m.stalledMu.Unlock()
	}
	return nil
}

// StalledSourceContinuation authorizes an existing encoder grant after its
// pinned tracks have been checked against a replacement for a stalled input.
func (m *Manager) StalledSourceContinuation(id, encoderID, requestedRevision, currentRevision string) bool {
	s := m.lookup(id)
	if s == nil || requestedRevision == "" || currentRevision == "" {
		return false
	}
	g := s.current()
	return g != nil && g.stalledFromRevision == requestedRevision && g.stalledEncoderID == encoderID &&
		core.SourceRevision(&core.PlaySession{Key: s.ident.key, Source: g.src}) == currentRevision
}
