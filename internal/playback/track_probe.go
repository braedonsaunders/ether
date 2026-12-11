package playback

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

// startTrackProbe gives a playable Plex source whose first probe ran out of
// facts one more chance to enumerate its tracks. Its media URL and generation
// stay valid while later metadata and decisions read the refreshed snapshot.
func (m *Manager) startTrackProbe(parent context.Context, g *generation) {
	if parent.Err() != nil || core.IsBackgroundAnalysis(parent) || !g.acquire() {
		return
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		g.release()
		return
	}
	m.wg.Add(1)
	m.mu.Unlock()
	go func() {
		defer g.release()
		defer m.wg.Done()
		ctx, cancel := context.WithTimeout(parent, m.opts.ProbeTimeout)
		defer cancel()
		info, _, err := m.probeMedia(ctx, g, g.src, true)
		if err != nil || ctx.Err() != nil || info == nil || info.Estimated ||
			info.StreamListIncomplete || !info.HasPlayableMedia() {
			return
		}
		s := g.sess
		info = new(core.CloneMediaInfo(*info))
		info.PreferredAudioLanguage = s.profileAudioLanguage
		info.FileSize = g.src.Size()
		if info.Size <= 0 {
			info.Size = info.FileSize
		}
		correctReversedSubtitleDispositions(info.Streams)
		if m.deps.AugmentMedia != nil {
			m.deps.AugmentMedia(ctx, s.title, &s.user, g.res, g.src, info)
		}

		g.mu.Lock()
		if g.retired || ctx.Err() != nil {
			g.mu.Unlock()
			return
		}
		// Preserve the opened source's seek index and playback timeline.
		if g.info.Duration > 0 && !g.info.DurationEstimated {
			info.Duration, info.DurationEstimated = g.info.Duration, false
		}
		info.Keyframes, info.KeyframesSource = g.info.Keyframes, g.info.KeyframesSource
		g.info = core.CloneMediaInfo(*info)
		g.mu.Unlock()
		m.persistReleaseProbe(ctx, g.res.Release, g.res.NZB, *info)
	}()
}
