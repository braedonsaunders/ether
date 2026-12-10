package playback

import (
	"context"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/logredact"
)

// Staged health (usenet.stagedHealth): the resolver may answer a Play's
// Usenet check after its first stage while the rest of the same sample is
// checked in the background (core.StagedHealth). Playback is where the
// background verdict must land before the viewer could be hurt by it.
//
// Only a session Ether will transcode can move to another release mid-play
// without the viewer seeing an error: its HLS output restarts at a segment
// boundary through the ordinary failover. A direct-play (or direct-stream)
// client holds the original file's bytes and size, and a replacement file
// ends its response. So every other session waits, after its release is
// opened and probed (which overlaps the background stage), for the
// background verdict before Play answers; a damaged release then fails like
// any release that cannot open, and the next candidate is tried.

// allowStagedHealth marks the Play's resolution context when the session can
// replace its release: an automatic choice, not a picked or exact version,
// a download or a Live TV/kind session.
func allowStagedHealth(ctx context.Context, s *session) context.Context {
	if s.exact || s.isKind() || s.offlineOriginal != nil || s.caps.Download || s.caps.OriginalDownload {
		return ctx
	}
	return core.AllowStagedHealth(ctx)
}

// stagedMidPlay reports whether g may start before its background health
// verdict: the session can replace its release and the probed file needs a
// video transcode for this client, so it cannot be played directly.
func (m *Manager) stagedMidPlay(s *session, g *generation) bool {
	if s.exact || s.isKind() || s.offlineOriginal != nil || s.caps.Download || s.caps.OriginalDownload || g == nil {
		return false
	}
	_, needs := m.probedNeedsVideoTranscode(g.infoSnapshot(), s.caps)
	return needs
}

func (m *Manager) stagedHealthWaiter() core.StagedHealthWaiter {
	w, _ := m.deps.Engine.(core.StagedHealthWaiter)
	return w
}

// stagedHealthGate waits for the background verdict of g's release before
// the session may use it, unless stagedMidPlay lets it start now. An error
// wrapping core.ErrArticleMissing means the background stage found damage.
func (m *Manager) stagedHealthGate(ctx context.Context, s *session, g *generation) error {
	w := m.stagedHealthWaiter()
	if w == nil || g == nil || g.releaseID() == "" || m.stagedMidPlay(s, g) {
		return nil
	}
	err := w.AwaitStagedHealth(ctx, g.releaseID())
	if errors.Is(err, core.ErrArticleMissing) {
		m.log.Warn("release health stage 2 found damage before play; trying next candidate",
			"session", s.id, "release", logredact.String(g.res.Release.Name), "err", err)
	}
	return err
}

// watchStagedHealth follows the background verdict of a session that
// started before it (stagedMidPlay). Damage fails the session over through
// the ordinary path, as a failed read of that release would, at the
// viewer's position so the switch lands at a segment boundary before the
// damaged part is reached.
func (m *Manager) watchStagedHealth(s *session, g *generation) {
	w := m.stagedHealthWaiter()
	if w == nil || g == nil || g.releaseID() == "" || !m.stagedMidPlay(s, g) {
		return
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.wg.Add(1)
	m.mu.Unlock()
	go func() {
		defer m.wg.Done()
		ctx := g.ctx
		if ctx == nil {
			ctx = s.stopCtx
		}
		err := w.AwaitStagedHealth(ctx, g.releaseID())
		if !errors.Is(err, core.ErrArticleMissing) {
			return
		}
		release := logredact.String(g.res.Release.Name)
		if s.isClosed() || s.current() != g {
			m.log.Info("release health stage 2 found damage after play started; session already moved on", "session", s.id, "release", release)
			return
		}
		g.noteReadFailure(err)
		position, _, known := m.repairHorizon(g, core.RepairEvent{Offset: -1})
		if !known {
			s.mu.Lock()
			position = s.viewerPosition
			s.mu.Unlock()
		}
		fctx, cancel := context.WithTimeout(s.stopCtx, m.opts.FailoverTimeout)
		started := time.Now()
		ng, ferr := m.failoverWith(fctx, s, g, position, failoverOpts{
			reason:       "background health check found missing articles",
			followPlayer: true, preserveBuffer: true, quietFailure: true,
		})
		cancel()
		switched := ferr == nil && ng != nil && ng != g
		m.log.Warn("release health stage 2 found damage after play started", "session", s.id, "release", release,
			"at", position, "failover", switched, "failover_ms", time.Since(started).Milliseconds(), "err", ferr)
	}()
}
