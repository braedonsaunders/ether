package playback

import "github.com/braedonsaunders/ether/internal/core"

// recordDeliveredRelease records source changes only after media reaches the
// client. Resolver picks and encoder input probes do not establish playback.
func (m *Manager) recordDeliveredRelease(s *session, g *generation) {
	history, ok := m.deps.Resolver.(interface {
		RecordDeliveredRelease(core.RatingKey, string, string, core.Release, bool, string)
	})
	if !ok || g == nil || g.historyRecorded.Load() || g.res == nil || g.releaseID() == "" || s.isKind() {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.preparedOnly || s.cur != g || g.historyRecorded.Swap(true) {
		return
	}
	history.RecordDeliveredRelease(s.ident.key, s.titleName, profileName(s.profileKey), g.res.Release, g.historyFailover, g.historyReason)
}
