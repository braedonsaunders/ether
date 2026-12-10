package resolver

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

// ForgetReleasePicks drops every remembered pick that points at a release
// the owner marked bad: viewers' remembered version choices, recent warm
// picks and, for the title (movie or episode) it belongs to, the cached
// search results, so the next Play of that title searches afresh. Nothing is
// searched or downloaded here.
func (s *Service) ForgetReleasePicks(ctx context.Context, releaseID string, title *core.Title) error {
	if releaseID == "" {
		return nil
	}
	s.con.mu.Lock()
	var cleared []viewerChoiceKey
	for k, vc := range s.con.viewerChoices {
		if vc.Release.ID == releaseID {
			cleared = append(cleared, k)
			delete(s.con.viewerChoices, k)
		}
	}
	s.con.mu.Unlock()
	if s.db != nil {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM resolver_viewer_choices WHERE release_id=?`, releaseID); err != nil {
			return err
		}
	}
	for _, k := range cleared {
		s.notifyViewerChoice(k.userID, k.key)
	}
	s.mu.Lock()
	for k, pick := range s.recentWarmPicks {
		if pick.release.ID == releaseID {
			delete(s.recentWarmPicks, k)
		}
	}
	s.mu.Unlock()
	if title != nil {
		return s.Forget(ctx, title)
	}
	s.InvalidateDetailVariants()
	return nil
}
