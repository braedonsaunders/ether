package plex

import (
	"errors"
	"net/http"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// forwardedOwnerPolicy only ADDS restrictions after original authentication and
// exact local owner/grant checks. The marker is not an auth/provenance assertion:
// a public spoof can force stricter checks, never grant access. The private
// receiver independently authenticates peer/owner/fence/hop and restores the
// original socket/proxy provenance before entering the original public handler.
//
// It answers the request itself when the owner doesn't serve it.
func (s *Server) forwardedOwnerPolicy(w http.ResponseWriter, r *http.Request, pr *Request) bool {
	reason, unanswered := s.forwardedOwnerRefusal(r, pr)
	switch {
	case unanswered:
		writePolicyUnanswered(w)
	case reason != "":
		writeHTTPError(w, http.StatusForbidden)
	default:
		return true
	}
	s.log.Warn("plex media from another server refused", "path", r.URL.Path, "reason", reason)
	return false
}

// forwardedOwnerRefusal is why the owner doesn't answer, "" when it does.
func (s *Server) forwardedOwnerRefusal(r *http.Request, pr *Request) (reason string, unanswered bool) {
	if s.currentPlexEncoder() == nil || r.Header.Get("X-Ether-Delivery-Hop") == "" {
		return "", false
	}
	id, media := strictPlexMediaID(r)
	if !media {
		return "", false
	} // Non-media behavior remains exactly the local path.
	if len(r.Header.Values("X-Ether-Delivery-Hop")) != 1 || r.Header.Get("X-Ether-Delivery-Hop") != "1" || pr.User == nil {
		return "no viewer", false
	}
	entry, ok := s.transcodes.get(id)
	recovering := pr.film != nil && pr.film.ID == id
	if recovering {
		entry, ok = filmEntry(pr.film), true
	}
	switch {
	case !ok:
		return "session unknown here", false
	case !entry.started || !recovering && entry.playID == "":
		return "session not started here", false
	case entry.userID != pr.User.ID:
		return "another viewer's session", false
	case s.catalog() == nil || s.playback() == nil:
		return "no playback here", false
	}
	viewer := s.activeViewer(r.Context(), pr.User.ID)
	if viewer == nil || viewer.ID != entry.userID {
		return "viewer not active", false
	}
	if policy, ok := s.policy().(frontend.UserPolicySource); ok {
		viewer = policy.UserPolicy(viewer)
	}
	if viewer == nil || viewer.ID != entry.userID {
		return "viewer's rules", false
	}
	// pr.Remote comes from restored original provenance, never a delivery peer's
	// LAN address or an unauthenticated caller-provided origin/user header.
	if policy, ok := s.policy().(frontend.PlaybackAccessPolicy); ok && !policy.CanPlay(viewer, pr.Remote, s.now()) {
		return "viewer may not play now", false
	}
	// The same look and the same rules as at the start of the play. A home video
	// or a film of a plugin is not in the catalogue, but in its own library.
	ctx, own := frontend.WithCatalogViewer(r.Context(), viewer), *pr
	own.User = viewer
	title, err := s.metadataTitle(ctx, &own, entry.key)
	if err != nil && !errors.Is(err, frontend.ErrNotFound) && !errors.Is(err, frontend.ErrUnauthorized) {
		return "title could not be looked up", true
	}
	if err != nil || title == nil || title.Key != entry.key || !s.pluginAwarePlayable(ctx, viewer, title) {
		return "title not playable for this viewer", false
	}
	// A drain forwards the first request before a source exists here.
	// ResumeFilm checks the sealed release and revision after the claim.
	if !recovering {
		source, ok := s.playback().Session(entry.playID)
		if !ok || source == nil || source.ID != entry.playID || source.UserID != entry.userID || source.Key != entry.key {
			return "playback of the session is gone", false
		}
	}
	switch err := s.acceptance(r); {
	case errors.Is(err, frontend.ErrUnauthorized), errors.Is(err, frontend.ErrNotFound):
		return "sign-in no longer valid", false
	case err != nil:
		return "sign-in could not be checked", true
	}
	pr.User = viewer
	return "", false
}
