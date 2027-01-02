package livetv

import (
	"context"
	"net/http"
	"sync/atomic"
	"time"
)

const (
	// goneAfter is how long an app may stay silent before somebody else can have its
	// line. A player asks for its playlist or the next piece every few seconds, also
	// while it is paused.
	goneAfter = 15 * time.Second
	// leftFor is how long a channel waits for an app whose one long answer broke off.
	// It can come back and goes on. Whoever needs the line has it at once.
	leftFor = 10 * time.Second
)

// viewerSigns are what the connection of a viewer tells about them.
type viewerSigns struct {
	writing atomic.Int32 // answers in the middle of a write
	moved   atomic.Int64 // when a write last got on
	left    atomic.Int64 // when their one long answer broke off, 0 while there is one
}

// goneLocked reports a viewer whose app is no longer there: it asks for nothing, or
// takes nothing of what it is sent. An app that waits for Ether is there, and so is a
// recording: it keeps its line until it ends.
// Caller holds ss.mu.
func (s *Service) goneLocked(ss *session, now time.Time) bool {
	if ss.closed || !ss.ready || ss.recorder != nil || ss.catchUp != nil || ss.pendingDeliveries.Load() > 0 {
		return false
	}
	return ss.signs.left.Load() != 0 && ss.activeReads.Load() == 0 || s.silentLocked(ss, now)
}

// silentLocked is goneLocked by the silence alone. Whoever broke off a long answer a moment
// ago may be coming back. Caller holds ss.mu.
func (s *Service) silentLocked(ss *session, now time.Time) bool {
	return s.silenceLocked(ss, now) >= goneAfter
}

// silenceLocked is how long an app has asked for nothing, and taken nothing of what it is
// sent. Caller holds ss.mu.
func (s *Service) silenceLocked(ss *session, now time.Time) time.Duration {
	if ss.closed || !ss.ready || ss.recorder != nil || ss.catchUp != nil || ss.pendingDeliveries.Load() > 0 || ss.activeReads.Load() > ss.signs.writing.Load() {
		return 0
	}
	heard := maxTime(maxTime(ss.last, ss.lastControl), ss.readyAt)
	heard = maxTime(heard, maxTime(time.Unix(0, ss.paused.asked.Load()), time.Unix(0, ss.signs.moved.Load())))
	// While the database was away Ether couldn't answer anybody.
	return now.Sub(maxTime(heard, s.o.Database.HeardFrom()))
}

// goneSoon is how long until somebody's app that has gone quiet counts as gone, and its end
// would give n: at least a millisecond, and zero if there is none.
func (s *Service) goneSoon(n need) (in time.Duration) {
	now := s.clockNow()
	quiet, watched := map[string]time.Duration{}, map[string]bool{}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ss := range s.sessions {
		id := ss.info.Channel.ID
		if !ss.mu.TryLock() {
			watched[id] = true
			continue
		}
		if silent := s.silenceLocked(ss, now); silent < quietLeast || id == n.channel {
			watched[id] = true
		} else if n.hasLocked(ss) {
			quiet[id] = max(quiet[id], goneAfter-silent, time.Millisecond)
		}
		ss.mu.Unlock()
	}
	for id, wait := range quiet {
		if !watched[id] && (in == 0 || wait < in) {
			in = wait
		}
	}
	return in
}

// leave keeps the channel of an app whose long answer broke off for a moment. It counts
// for no limit meanwhile.
func (s *Service) leave(ss *session) {
	at := s.clockNow().UnixNano()
	s.mu.Lock()
	if s.sessions[ss.info.ID] != ss || ss.activeReads.Load() > 0 {
		s.mu.Unlock()
		return
	}
	ss.signs.left.Store(at)
	s.mu.Unlock()
	ss.mu.Lock()
	free := !ss.closed && !ss.paused.yielded.Swap(true) && ss.reserved
	if free {
		ss.reserved = false
	}
	ss.mu.Unlock()
	if limiter, ok := s.o.Playback.(channelLimiter); ok && free {
		ss.endGroup(limiter)
	}
	s.sessionLog(ss).Info("live continuous reader disconnected")
	time.AfterFunc(leftFor, func() { s.endLeft(context.Background(), ss, at) })
}

// endLeft ends the channel of an app that has not come back since at.
func (s *Service) endLeft(ctx context.Context, ss *session, at int64) bool {
	s.mu.Lock()
	if s.sessions[ss.info.ID] != ss || ss.signs.left.Load() != at || ss.activeReads.Load() > 0 || s.takeLocked(ctx, ss.info.ID) == nil {
		s.mu.Unlock()
		return false
	}
	s.mu.Unlock()
	patienceOf(ctx).ends(ctx, func() { ss.close(s) })
	if s.o.SessionExpired != nil {
		s.o.SessionExpired(ss.info.ID)
	}
	s.notifySessionsChanged()
	return true
}

// endLeftOn ends the channels on a provider account whose apps broke off, before
// somebody opens another one there. A provider that names no limit would refuse first.
func (s *Service) endLeftOn(ctx context.Context, account, exceptChannel string) {
	if account == "" {
		return
	}
	left := map[*session]int64{}
	s.mu.Lock()
	for _, ss := range s.sessions {
		at := ss.signs.left.Load()
		if at == 0 || !ss.mu.TryLock() {
			continue
		}
		if ss.info.Channel.ID != exceptChannel && ss.holdsAccountLocked(account) {
			left[ss] = at
		}
		ss.mu.Unlock()
	}
	s.mu.Unlock()
	ended := false
	for ss, at := range left {
		ended = s.endLeft(ctx, ss, at) || ended
	}
	if ended {
		s.preemptIdleProvider(ctx, account, exceptChannel)
	}
}

// back takes a reader of the one long answer in, also one that broke off before.
func (s *Service) back(ctx context.Context, ss *session) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessions[ss.info.ID] != ss {
		return false
	}
	ss.activeReads.Add(1)
	ss.signs.left.Store(0)
	ss.askedFrom(ctx)
	return true
}

// writePart is how much of a long answer is written at a time. A slow app that still
// takes something is told apart from one that takes nothing.
const writePart = 64 << 10

// writeParts writes a long answer in parts, each with the full time to get through, and
// stops when the channel has ended.
func (w *mediaObservation) writeParts(p []byte) (n int, err error) {
	for len(p) > 0 {
		if err := w.ss.ctx.Err(); err != nil {
			return n, err
		}
		armWriteDeadline(w.ResponseWriter)
		if w.ss.ctx.Err() != nil { // the channel ended as this was set
			w.stopWriting()
		}
		part := p[:min(len(p), writePart)]
		m, err := w.ResponseWriter.Write(part)
		n += m
		if err != nil {
			return n, err
		}
		w.ss.signs.moved.Store(w.s.clockNow().UnixNano())
		p = p[len(part):]
	}
	return n, nil
}

func (w *mediaObservation) stopWriting() {
	_ = http.NewResponseController(w.ResponseWriter).SetWriteDeadline(time.Now())
}
