package plex

import (
	"net/http"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// forwardedOwnerPolicy only ADDS restrictions after original authentication and
// exact local owner/grant checks. The marker is not an auth/provenance assertion:
// a public spoof can force stricter checks, never grant access. The private
// receiver independently authenticates peer/owner/fence/hop and restores the
// original socket/proxy provenance before entering the original public handler.
func (s *Server) forwardedOwnerPolicy(r *http.Request, pr *Request) bool {
	reason := s.forwardedOwnerRefusal(r, pr)
	if reason != "" {
		s.log.Warn("plex media from another server refused", "path", r.URL.Path, "reason", reason)
	}
	return reason == ""
}

// forwardedOwnerRefusal is why the owner doesn't answer, "" when it does.
func (s *Server) forwardedOwnerRefusal(r *http.Request, pr *Request) string {
	if s.currentPlexEncoder() == nil || r.Header.Get("X-Ether-Delivery-Hop") == "" {
		return ""
	}
	id, media := strictPlexMediaID(r)
	if !media {
		return ""
	} // Non-media behavior remains exactly the local path.
	if len(r.Header.Values("X-Ether-Delivery-Hop")) != 1 || r.Header.Get("X-Ether-Delivery-Hop") != "1" || pr.User == nil {
		return "no viewer"
	}
	entry, ok := s.transcodes.get(id)
	switch {
	case !ok:
		return "session unknown here"
	case !entry.started || entry.playID == "":
		return "session not started here"
	case entry.userID != pr.User.ID:
		return "another viewer's session"
	case s.catalog() == nil || s.playback() == nil:
		return "no playback here"
	}
	viewer := s.activeViewer(r.Context(), pr.User.ID)
	if viewer == nil || viewer.ID != entry.userID {
		return "viewer not active"
	}
	if policy, ok := s.policy().(frontend.UserPolicySource); ok {
		viewer = policy.UserPolicy(viewer)
	}
	if viewer == nil || viewer.ID != entry.userID {
		return "viewer's rules"
	}
	// pr.Remote comes from restored original provenance, never a delivery peer's
	// LAN address or an unauthenticated caller-provided origin/user header.
	if policy, ok := s.policy().(frontend.PlaybackAccessPolicy); ok && !policy.CanPlay(viewer, pr.Remote, s.now()) {
		return "viewer may not play now"
	}
	// The same look and the same rules as at the start of the play. A home video
	// or a film of a plugin is not in the catalogue, but in its own library.
	ctx, own := frontend.WithCatalogViewer(r.Context(), viewer), *pr
	own.User = viewer
	title, err := s.metadataTitle(ctx, &own, entry.key)
	if err != nil || title == nil || title.Key != entry.key || !s.pluginAwarePlayable(ctx, viewer, title) {
		return "title not playable for this viewer"
	}
	source, ok := s.playback().Session(entry.playID)
	if !ok || source == nil || source.ID != entry.playID || source.UserID != entry.userID || source.Key != entry.key {
		return "playback of the session is gone"
	}
	if !s.acceptanceCurrent(r) {
		return "sign-in no longer valid"
	}
	pr.User = viewer
	return ""
}
