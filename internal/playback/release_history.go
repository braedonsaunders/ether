package playback

import (
	"cmp"
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

// recordDeliveredRelease records source changes only after media reaches the
// client. Resolver picks and encoder input probes do not establish playback.
func (m *Manager) recordDeliveredRelease(s *session, g *generation) {
	history, ok := m.deps.Resolver.(interface {
		RecordDeliveredRelease(core.RatingKey, string, string, string, core.Release, bool, string)
	})
	if !ok || g == nil || g.historyRecorded.Load() || g.res == nil || g.releaseID() == "" || s.isKind() {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.preparedOnly || s.cur != g || g.historyRecorded.Swap(true) {
		return
	}
	m.recordVaultPlaybackHealth(g, nil)
	device := cmp.Or(s.caps.DeviceName, s.caps.Device, s.caps.Product, string(s.caps.Protocol))
	release := g.res.Release
	release.Size = core.VersionPayloadSize(release.Size, g.infoSnapshot())
	history.RecordDeliveredRelease(s.ident.key, s.titleName, profileName(s.profileKey), device, release, g.historyFailover, g.historyReason)
}

func (m *Manager) recordVaultPlaybackHealth(g *generation, err error) {
	if observer, ok := m.deps.Resolver.(interface {
		RecordVaultPlaybackHealth(context.Context, *core.Title, core.Release, []byte, error)
	}); ok && g.res != nil {
		ctx := m.ctx
		if g.sess.trials != nil {
			ctx = g.sess.trials.Context(ctx)
		}
		observer.RecordVaultPlaybackHealth(ctx, g.sess.title, g.res.Release, g.res.NZB, err)
	}
}
