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

// waitsForConnection reports that g's news server can't be reached and its reads wait
// for that.
func (g *generation) waitsForConnection() bool {
	if g == nil {
		return false
	}
	src, ok := g.from().(core.ConnectionWaiter)
	return ok && src.WaitsForConnection()
}

func (m *Manager) recoverStalledRead(s *session, g *generation, hls core.HLSSession, seekSource core.RecoveryBufferSource, recovery core.RecoveryBuffer, read *sourceRead, now time.Time, realPlay bool) {
	if s.current() != g || !g.reads.contains(read) {
		return
	}
	// While the news server can't be reached the copy is not to blame. Once it is
	// connected again, the read has as long as any other to bring something.
	away := g.waitsForConnection()
	noted := &g.deadRead
	if away {
		noted = &g.awayRead
		g.awayAt.Store(now.UnixNano())
	} else if now.Sub(time.Unix(0, g.awayAt.Load())) < deadSourceReadTime {
		return
	} else if waited := g.awayRead.Swap(nil); waited != nil {
		g.deadReadAttempt.CompareAndSwap(waited, nil) // silence is another reason to look
	}
	first := noted.Swap(read) != read
	attempted := g.deadReadAttempt.Load()
	sameRange := attempted != nil && attempted.offset == read.offset && attempted.length == read.length
	// Without a copy from elsewhere, or when none of them has opened, an end would only show
	// the viewer an error. The read waits for the connection, until the switch below finds
	// a copy after all.
	waits := away && read.interrupt != nil && (hls != nil || sameRange && !g.backgroundFailover.Load() || !m.playsElsewhere(s))
	if first && !away {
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
	}); ok && first && !away {
		output.NoteStalledInput(m.urlFor(g), at, recovery.SeekAt, func() bool { return g.reads.contains(read) })
	}

	if !sameRange {
		if m.startDownFailover(s, g, at, failoverOpts{
			reason: "media source stalled", hardStall: true, followPlayer: true, preserveBuffer: true, quietFailure: waits,
			stillNeeded: func() bool {
				s.mu.Lock()
				active := s.cur == g && !s.closed && s.viewerState != "paused" && s.viewerState != "stopped"
				s.mu.Unlock()
				return active && (!waits || g.reads.contains(read)) && (seekSource == nil || seekSource.RecoveryBuffer().SeekAt == recovery.SeekAt)
			},
		}) {
			g.deadReadAttempt.Store(read)
		}
	}
	if waits {
		if g.ctx != nil && first {
			context.AfterFunc(g.ctx, func() { read.interrupt(errRetired) })
		}
	} else if read.interrupt != nil {
		read.interrupt(errStalledPlaybackRead)
	}
}

// silentServerSwitch is when a film that plays as it is leaves a server that has gone
// silent. Until then a new link, which the source asks for after 15 seconds, can bring
// it back without the player noticing. Players give up after 30 to 45 seconds.
const silentServerSwitch = 17 * time.Second

// watchSilentServer keeps the place where a server that was asked sends nothing, so that
// the next press of Play asks there first, also when this player gives up and leaves. For
// a film that plays as it is, it opens another copy meanwhile and changes over when the
// silence lasts. Without another copy the read waits on. A converted film has its own
// watch, and so has a source that doesn't tell when it is silent.
func (m *Manager) watchSilentServer(s *session, g *generation, direct bool, read *sourceRead, blocked time.Duration) {
	src, ok := g.from().(core.SilentSource)
	if !ok || read == nil || blocked < deadSourceReadTime || src.SilentFor() < deadSourceReadTime {
		return
	}
	if g.deadRead.Swap(read) != read {
		m.rememberStalledRead(g, read)
		m.log.Info("the server of this copy has gone silent", "session", s.id, "release", g.releaseID(), "offset", read.offset, "silentMs", src.SilentFor().Milliseconds())
	}
	if tried := g.deadReadAttempt.Load(); !direct || tried != nil && tried.offset == read.offset && tried.length == read.length {
		return
	}
	silent := func() bool {
		s.mu.Lock()
		active := s.cur == g && !s.closed && s.viewerState != "paused" && s.viewerState != "stopped"
		s.mu.Unlock()
		return active && g.reads.contains(read) && src.SilentFor() >= deadSourceReadTime
	}
	if m.startDownFailover(s, g, g.directFailureTime(read.offset), failoverOpts{
		reason: "media source stalled", hardStall: true, strictDirect: true, quietFailure: true, stillNeeded: silent,
		lasts: func(ctx context.Context) bool {
			for silent() && src.SilentFor() < silentServerSwitch {
				if sleepWithin(ctx, nil, 100*time.Millisecond) != nil {
					return false
				}
			}
			return silent()
		},
	}) {
		g.deadReadAttempt.Store(read)
		if g.ctx != nil && read.interrupt != nil {
			context.AfterFunc(g.ctx, func() { read.interrupt(errRetired) })
		}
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
	m.noteFailedAttempt(ctx, s.ident.key, &core.Resolution{Release: core.Release{ID: s.prefer}}, err)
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
		g.noteLeftOut()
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
				g.noteLeftOut()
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

// noteLeftOut notes that this start does without the copy because its server is silent.
func (g *generation) noteLeftOut() {
	if _, ok := g.from().(core.SilentSource); ok {
		g.sess.mu.Lock()
		g.sess.silentCopies = append(g.sess.silentCopies, g.releaseID())
		g.sess.mu.Unlock()
	}
}

// takeSilentCopies reports whether a start that found nothing else to play looks once
// more, now also at the copies it left out because their server sent nothing: a server
// that needs longer than that check plays the film all the same.
func (m *Manager) takeSilentCopies(ctx context.Context, s *session, err error) bool {
	s.mu.Lock()
	copies := s.silentCopies
	s.silentCopies = nil
	s.mu.Unlock()
	if err == nil || ctx.Err() != nil || s.exact || len(copies) == 0 {
		return false
	}
	m.stalledMu.Lock()
	for _, id := range copies {
		key := stalledReleaseKey{s.ident.key, id}
		delete(m.stalledRanges, key)
		delete(m.stalledChecked, key)
	}
	m.stalledMu.Unlock()
	m.log.InfoContext(ctx, "there is no other copy; taking the one whose server is silent", "session", s.id, "releases", copies)
	return true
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
