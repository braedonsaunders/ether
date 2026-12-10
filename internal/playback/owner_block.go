package playback

import (
	"context"
	"errors"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
)

// ReleaseSwitchOutcome is what an owner's "bad release" block did to one
// live stream that was playing the release.
type ReleaseSwitchOutcome string

const (
	// ReleaseSwitched: the stream moved to another release at the same
	// position.
	ReleaseSwitched ReleaseSwitchOutcome = "switched"
	// ReleaseKeptCannotSwitch: the stream's app cannot follow a source
	// change mid-play (a non-restartable direct-play byte-range client, or
	// a client holding metadata bound to this exact source). It keeps
	// playing and gets another version from its next Play.
	ReleaseKeptCannotSwitch ReleaseSwitchOutcome = "kept_cannot_switch"
	// ReleaseKeptNoAlternate: no other release was ready and a fresh search
	// found nothing playable. The stream keeps playing the blocked release.
	ReleaseKeptNoAlternate ReleaseSwitchOutcome = "kept_no_alternate"
)

// ReleaseSwitchResult reports one stream.
type ReleaseSwitchResult struct {
	SessionID string               `json:"sessionId"`
	Outcome   ReleaseSwitchOutcome `json:"outcome"`
	// Release names the release the stream switched to.
	Release string `json:"release,omitempty"`
}

// SwitchOffRelease moves every local stream playing releaseID to the next
// ready release at its current position, through the same failover path a
// broken release takes; with no ready alternate that path searches afresh,
// and the caller has already blocked the release so the search skips it.
// A stream is never stopped: when it cannot switch, or nothing else is
// playable, it keeps playing and the block applies from its next Play.
func (m *Manager) SwitchOffRelease(ctx context.Context, releaseID, reason string) []ReleaseSwitchResult {
	if m == nil || releaseID == "" {
		return nil
	}
	m.mu.Lock()
	var targets []*session
	for _, s := range m.sessions {
		targets = append(targets, s)
	}
	m.mu.Unlock()
	playing := targets[:0]
	for _, s := range targets {
		if g := s.current(); g != nil && g.releaseID() == releaseID {
			playing = append(playing, s)
		}
	}
	results := make([]ReleaseSwitchResult, len(playing))
	var wg sync.WaitGroup
	for i, s := range playing {
		wg.Go(func() { results[i] = m.switchOffRelease(ctx, s, releaseID, reason) })
	}
	wg.Wait()
	return results
}

func (m *Manager) switchOffRelease(ctx context.Context, s *session, releaseID, reason string) ReleaseSwitchResult {
	out := ReleaseSwitchResult{SessionID: s.id, Outcome: ReleaseKeptNoAlternate}
	cur := s.current()
	if cur == nil || cur.releaseID() != releaseID {
		out.Outcome = ReleaseSwitched
		if cur != nil && cur.res != nil {
			out.Release = cur.res.Release.Name
		}
		return out
	}
	var hls core.HLSSession
	if m.deps.HLSLookup != nil {
		if h, ok := m.deps.HLSLookup(s.id); ok && h != nil {
			hls = h
		}
	}
	s.mu.Lock()
	closed := s.closed
	at := s.viewerPosition
	directPlay := s.decision == core.DecisionDirectPlay && !spliceable(s.container, s.name)
	revisionPinned := s.sourcePins > 0 || s.originalRevision != ""
	if !closed && !revisionPinned {
		// The viewer's pick, or the remembered release, is the one the
		// owner blocked: continue as an Auto session.
		if s.exact {
			s.exact = false
			s.binding = core.SourceBindingAuto
			if !core.IsExplicitVersionSlotSelector(s.prefer) && !isAutoVersionSelector(s.prefer) {
				s.prefer = ""
			}
		} else if s.prefer == releaseID {
			s.prefer = ""
		}
	}
	s.mu.Unlock()
	if closed {
		out.Outcome = ReleaseSwitched
		return out
	}
	// The rule upstream applies to down-failover: a byte-range client that
	// cannot restart onto a remux keeps its current representation.
	if revisionPinned || s.isKind() || (hls == nil && directPlay && !s.canRestartDirectPlay()) {
		out.Outcome = ReleaseKeptCannotSwitch
		m.recordTimeline(s, TimelineEvent{
			Kind:    "failover",
			Level:   "info",
			Message: "The owner blocked this version; this app can't switch mid-play, so it keeps playing",
			Detail:  reason,
		})
		return out
	}
	if hls != nil {
		if position, ok := hls.(core.PlaybackPosition); ok && at <= 0 {
			at = position.RequestedPosition()
		}
	}
	g, err := m.failoverWith(ctx, s, cur, at, failoverOpts{
		reason:       reason,
		ownerBlocked: true,
		followPlayer: true,
		quietFailure: true,
	})
	if (err == nil || errors.Is(err, errRequireRemux)) && g != nil && g.releaseID() != releaseID {
		out.Outcome = ReleaseSwitched
		if g.res != nil {
			out.Release = g.res.Release.Name
		}
		return out
	}
	if now := s.current(); now != nil && now.releaseID() != releaseID {
		out.Outcome = ReleaseSwitched
		if now.res != nil {
			out.Release = now.res.Release.Name
		}
		return out
	}
	m.log.Info("blocked release kept playing: no other version", "session", s.id, "release", releaseID, "err", err)
	m.recordTimeline(s, TimelineEvent{
		Kind:    "failover",
		Level:   "warn",
		Message: "The owner blocked this version; no other version is ready yet, so it keeps playing",
		Detail:  reason,
	})
	return out
}
