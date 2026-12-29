package livetv

import (
	"sync/atomic"
	"time"
)

// pausedPlace belongs to a viewer who had a picture and now only asks for the
// playlist, as many players do while they are paused. The channel stays until
// somebody else needs its place: the limits on streams stop counting it at once,
// and its connection to the provider and its encoder go to whoever asks for them.
type pausedPlace struct {
	asked   atomic.Int64 // when the playlist was last asked for with a picture already there
	yielded atomic.Bool  // the limits on streams no longer count this viewer
	reserve func() error // counts the viewer again; guarded by the session's lock
}

// pausedLocked reports a viewer whose player is there and fetches no media.
// Caller holds ss.mu.
func (s *Service) pausedLocked(ss *session, now time.Time) bool {
	return ss.ready && !ss.closed && ss.mediaStarted && ss.catchUp == nil &&
		now.Sub(time.Unix(0, ss.paused.asked.Load())) <= viewerIdle
}

// takePlaceBack counts a viewer who plays on. When the place has gone to
// somebody else meanwhile, the channel ends.
func (s *Service) takePlaceBack(ss *session) bool {
	limiter, ok := s.o.Playback.(channelLimiter)
	if !ok {
		return true
	}
	ss.mu.Lock()
	reserve, reserved := ss.paused.reserve, ss.reserved
	ss.mu.Unlock()
	if reserve == nil || reserved {
		return true
	}
	if err := reserve(); err != nil {
		if d, ok := limiter.(interface{ Draining() bool }); ok && d.Draining() {
			return true // before a restart it takes nobody new, and ends nobody
		}
		s.sessionLog(ss).Info("paused live session ended", "reason", "its place is taken", "error", err)
		s.endPaused(ss)
		return false
	}
	ss.mu.Lock()
	closed := ss.closed
	ss.reserved = !closed
	ss.mu.Unlock()
	if closed {
		limiter.EndChannel(ss.info.ID)
	}
	return !closed
}

func (s *Service) endPaused(ss *session) {
	s.mu.Lock()
	if s.sessions[ss.info.ID] == ss {
		delete(s.sessions, ss.info.ID)
	}
	s.mu.Unlock()
	ss.closeExpired(s)
	if s.o.SessionExpired != nil {
		s.o.SessionExpired(ss.info.ID)
	}
	s.notifySessionsChanged()
}

// yieldPaused ends the channel on this provider account that has been paused
// longest. It reports whether one ended, so that the caller can ask again. While
// somebody else watches the same channel its end would free nothing. A channel
// whose provider has brought no picture for iptvStartMax gives way like a paused
// one, but only to a viewer: another channel's recovery is no better off.
func (s *Service) yieldPaused(account, exceptChannel string, viewer bool) bool {
	if account == "" {
		return false
	}
	now := s.clockNow()
	type pause struct {
		ss    *session
		since time.Time
	}
	var paused []pause
	watched := map[string]bool{}
	s.mu.Lock()
	for _, ss := range s.sessions {
		if !ss.mu.TryLock() {
			watched[ss.info.Channel.ID] = true // it is starting or stopping
			continue
		}
		silent := viewer && ss.owned != nil && ss.info.Channel.ID != exceptChannel && ss.owned.tl.silentFor() >= iptvStartMax
		if !silent && (!s.pausedLocked(ss, now) || !s.sessionLivenessLocked(ss, now).Expired) {
			watched[ss.info.Channel.ID] = true
		} else if ss.holdsAccountLocked(account) {
			paused = append(paused, pause{ss, ss.last})
		}
		ss.mu.Unlock()
	}
	var longest *session
	var since time.Time
	for _, p := range paused {
		if !watched[p.ss.info.Channel.ID] && (longest == nil || p.since.Before(since)) {
			longest, since = p.ss, p.since
		}
	}
	if longest != nil {
		delete(s.sessions, longest.info.ID)
	}
	s.mu.Unlock()
	if longest == nil {
		return false
	}
	s.sessionLog(longest).Info("paused live session ended", "reason", "its provider connection is needed", "paused", now.Sub(since).Round(time.Second))
	s.endPaused(longest)
	s.preemptIdleProvider(account, exceptChannel)
	return true
}

// providerWanted reports a viewer who waits for a connection of this account.
func (s *Service) providerWanted(account string) bool {
	r := &s.inputRelay.taps
	r.mu.Lock()
	defer r.mu.Unlock()
	return account != "" && r.waitingViewers[account] > 0
}

func (ss *session) providerAccountLocked() string {
	if serving := ss.servingProviderLocked(); serving != nil && serving.active.loginKey.source != "" {
		return serving.active.loginKey.source
	}
	return providerSourceID(ss.info.Channel, ss.inputSource)
}

func (ss *session) holdsAccountLocked(account string) bool {
	if serving := ss.servingProviderLocked(); serving != nil && serving.active.loginKey.source == account {
		return true
	}
	return providerSourceID(ss.info.Channel, ss.inputSource) == account
}
