package playback

import (
	"context"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func (g *generation) usesUsenet() bool {
	if g == nil || g.res == nil {
		return false
	}
	if g.tracksUsenetReads() {
		return g.usenetUsed.Load()
	}
	return strings.EqualFold(sourceOrigin(g.src, g.res.Release), "usenet")
}

func (g *generation) tracksUsenetReads() bool {
	src, ok := g.from().(core.UsenetArticleSource)
	return ok && src.UsesUsenetReadCallback()
}

type usenetOpenKey struct{}

func observeUsenetOpen(ctx context.Context) context.Context {
	used := new(atomic.Bool)
	return core.WithUsenetRead(context.WithValue(ctx, usenetOpenKey{}, used), func(context.Context) error {
		used.Store(true)
		return nil
	})
}

func (m *Manager) withUsenetRead(ctx context.Context, g *generation) context.Context {
	if !g.tracksUsenetReads() {
		return ctx
	}
	probe := core.IsPlaybackProbe(ctx)
	ctx = core.WithUsenetReadAhead(ctx, g.usenetUsed.Load)
	return core.WithUsenetRead(ctx, func(ctx context.Context) error {
		if g.sess.current() != g {
			g.usenetUsed.Store(true)
			return nil
		}
		if probe {
			return nil
		}
		g.usenetAdmission.Lock()
		defer g.usenetAdmission.Unlock()
		now := m.now()
		if g.usenetUsed.Load() && m.sessionCountsForLimit(g.sess, now) {
			return nil
		}
		release, err := m.claimUsenetSlot(ctx, g.sess)
		if err != nil {
			return err
		}
		g.usenetReadUntil.Store(now.Add(core.StartupGraceWindow).UnixNano())
		g.usenetUsed.Store(true)
		release()
		return nil
	})
}

func (m *Manager) usenetCountLocked(id identity) int {
	active := len(m.usenetClaims)
	now := m.now()
	for _, s := range m.sessions {
		if _, claimed := m.usenetClaims[s]; claimed || replacesViewingUnit(id, s.ident) {
			continue
		}
		if m.sessionCountsForLimit(s, now) && s.current().usesUsenet() {
			active++
		}
	}
	return active
}

// claimUsenetStream admits the selected source before it becomes visible to
// clients. Preparations and probes can try any transport while the NNTP pool
// enforces the actual socket ceiling.
func (m *Manager) claimUsenetStream(ctx context.Context, s *session, g *generation) (func(), error) {
	if !g.usesUsenet() || s.current().usesUsenet() {
		return func() {}, nil
	}
	return m.claimUsenetSlot(ctx, s)
}

func (m *Manager) claimUsenetSlot(ctx context.Context, s *session) (func(), error) {
	noop := func() {}
	cfg := m.config()
	if cfg.Server.MaxStreams > 0 {
		return noop, nil
	}
	limit := ServerStreamLimit(cfg, m.opts.ConnectionsPerStream)
	if limit == 0 {
		return noop, nil
	}
	if m.reg != nil {
		m.reg.usenetMu.Lock()
		defer m.reg.usenetMu.Unlock()
	}
	m.mu.Lock()
	existing := m.usenetClaims[s] > 0
	active := m.usenetCountLocked(s.ident)
	if !existing && active >= limit {
		m.mu.Unlock()
		m.emitConcurrencyExceeded(&s.user, s.caps, s.ident.key, limit, active)
		return nil, &core.ServerStreamLimitError{Limit: limit, UsenetConnectionsPerStream: m.opts.ConnectionsPerStream}
	}
	if s.ident.decisionHead {
		m.mu.Unlock()
		if m.reg != nil {
			return noop, m.reg.admit(ctx, &s.user, s.ident, usenetClaim(s), 0, active, 0, limit)
		}
		return noop, nil
	}
	if m.usenetClaims == nil {
		m.usenetClaims = make(map[*session]int)
	}
	m.usenetClaims[s]++
	m.mu.Unlock()
	release := sync.OnceFunc(func() {
		m.mu.Lock()
		m.usenetClaims[s]--
		if m.usenetClaims[s] == 0 {
			delete(m.usenetClaims, s)
		}
		m.mu.Unlock()
		m.reg.poke()
	})
	if m.reg != nil && !existing {
		if err := m.reg.admit(ctx, &s.user, s.ident, usenetClaim(s), 0, active, 0, limit); err != nil {
			release()
			m.emitConcurrencyExceeded(&s.user, s.caps, s.ident.key, limit, active)
			return nil, err
		}
	}
	return release, nil
}

func usenetClaim(s *session) unitRow {
	ps := startingUsenetSnapshot(s)
	return unitRow{id: "usenet/" + s.id, user: s.ident.userID, client: clusterClientID(s.ident),
		kind: unitUsenetClaim, data: sharedSnapshot(ps), started: ps.StartedAt.UnixMilli()}
}

func startingUsenetSnapshot(s *session) *core.PlaySession {
	return &core.PlaySession{ID: s.id, Key: s.ident.key, UserID: s.ident.userID, Username: s.user.Username,
		ClientID: s.caps.ClientID, Client: s.caps, StartedAt: s.startedAt, TitleName: displayTitle(s.title),
		Liveness: core.SessionLivenessStarting, PreparedOnly: true,
		IndependentRead: s.ident.staticRead || s.ident.discNavigation, PlaybackGroup: s.playbackGroup}
}

// playsElsewhere reports whether s has a copy left that needs no news server and that
// the switch would try.
func (m *Manager) playsElsewhere(s *session) bool {
	s.mu.Lock()
	alternates, tried := slices.Clone(s.alternates), slices.Clone(s.tried)
	s.mu.Unlock()
	if g := s.current(); g != nil {
		tried = append(tried, g.releaseID())
	}
	gate := m.failoverPreferenceGate(m.ctx, s, tried)
	return slices.ContainsFunc(alternates, func(alt core.Release) bool {
		return alt.Protocol != core.ProtocolUsenet && m.mayTakeOver(m.ctx, s, alt, gate, tried)
	})
}

// withUsenetPlaybackDemand tags actual viewer and encoder reads. It uses
// source bitrate at real time until the encoder reports a faster input pace.
func (m *Manager) withUsenetPlaybackDemand(ctx context.Context, g *generation, encoder bool, off int64, interrupt context.CancelCauseFunc, waiting *atomic.Pointer[int64]) (context.Context, func()) {
	if !g.tracksUsenetReads() || g.sess.current() != g || g.sess.caps.Download || core.IsPlaybackProbe(ctx) {
		return ctx, nil
	}
	// Fetches can outlive the read that supplied this callback. A
	// departed reader cannot decide for those still waiting.
	var finished atomic.Bool
	done := func() { finished.Store(true) }
	active := func() bool { return !finished.Load() && ctx.Err() == nil && g.sess.current() == g }
	demand := core.UsenetPlaybackDemand{
		Report: func(ev core.UsenetThroughputEvent) {
			if g.sess.current() == g {
				m.noteUsenetThroughput(g.sess, ev)
			}
		},
		Elsewhere: func() bool { return active() && m.playsElsewhere(g.sess) },
	}
	if !encoder && g.ctx != nil {
		// A listed torrent may be missing at the service. Keep the live
		// read and its original deadline while trying the other copy.
		// A successful switch retires g and wakes this range immediately.
		var once sync.Once
		done = func() {
			finished.Store(true)
			once.Do(func() {}) // no late callback can register a finished read
			waiting.CompareAndSwap(&off, nil)
		}
		demand.Elsewhere = func() bool {
			if !active() {
				// Another range may have switched before this first refusal.
				if !finished.Load() && g.sess.current() != g {
					interrupt(errRetired)
				}
				return false
			}
			if m.playsElsewhere(g.sess) {
				once.Do(func() {
					waiting.Store(&off)
					stop := context.AfterFunc(g.ctx, func() { interrupt(errRetired) })
					context.AfterFunc(ctx, func() { stop() })
					opts := failoverOpts{
						reason: "news server unavailable", hardStall: true, strictDirect: true, quietFailure: true,
						newsOffset:  waiting.Load,
						stillNeeded: func() bool { return waiting.Load() != nil && ctx.Err() == nil && g.sess.current() == g },
					}
					// Let an earlier attempt supply this GET first. Only a real
					// start counts for the concurrent watch over stalled reads.
					go func() {
						for attempt := 0; attempt < 2 && active(); attempt++ {
							if m.startDownFailover(g.sess, g, g.directFailureTime(off), opts) {
								if r := g.reads.oldest(m.now().Add(time.Nanosecond)); r != nil && r.offset == off {
									g.deadReadAttempt.Store(r)
								}
								return
							}
							for attempt == 0 && g.backgroundFailover.Load() && active() && sleepWithin(ctx, nil, 20*time.Millisecond) == nil {
							}
						}
					}()
				})
			}
			return false
		}
	}
	if encoder && m.deps.HLSLookup != nil {
		demand.EncoderSpeed = func() float64 {
			hls, _ := m.deps.HLSLookup(g.sess.id)
			if source, ok := hls.(encoderStatusSource); ok {
				now := m.now()
				if st := source.EncoderStatus(); st != nil && !st.Decision.VideoCopy &&
					st.Phase == "running" && now.Sub(st.UpdatedAt) <= 8*time.Second && !now.Before(st.UpdatedAt) {
					return st.Speed
				}
			}
			return 1
		}
	}
	return core.WithUsenetPlaybackDemand(ctx, demand), done
}
