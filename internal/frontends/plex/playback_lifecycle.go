package plex

import (
	"context"
	"fmt"
	"net/http"
	"slices"

	"github.com/braedonsaunders/ether/internal/frontend"
)

func (s *Server) lockPlaybackOwner(ctx context.Context, user int64, client string) (func(), error) {
	return s.playbackLifecycle.Acquire(ctx, fmt.Sprintf("owner/%d/%s", user, client))
}
func (s *Server) lockPlaybackRequest(w http.ResponseWriter, r *http.Request) (func(), bool) {
	pr := FromContext(r.Context())
	if pr.User == nil {
		writeHTTPError(w, http.StatusUnauthorized)
		return nil, false
	}
	unlock, err := s.lockPlaybackOwner(r.Context(), pr.User.ID, pr.ClientID)
	if err != nil {
		return nil, false
	}
	return unlock, true
}
func (s *Server) lockEncoder(ctx context.Context, id string) (func(), error) {
	return s.playbackLifecycle.Acquire(ctx, "encoder/"+id)
}

// A tab left open and the one opened after it are two plays of one client and
// title. What one of them reports, its end above all, is for its own encoders.
// An identifier that never started a play here names none: apps may leave it
// out, or use another one on their timeline than for their media.
func (s *Server) playTranscodes(user int64, client string, key frontend.RatingKey, playbackID string) []string {
	ids := s.transcodes.forClient(user, client, key)
	if !s.playbackOwners.Known(user, client, key, playbackID) {
		return ids
	}
	return slices.DeleteFunc(ids, func(id string) bool {
		e, ok := s.transcodes.get(id)
		return ok && e.playbackID != "" && e.playbackID != playbackID
	})
}

// anotherPlay reports that this client also has the title open as a play other
// than the one named. The two read one source, so ending one leaves it.
func (s *Server) anotherPlay(user int64, client string, key frontend.RatingKey, playbackID string) bool {
	if !s.playbackOwners.Known(user, client, key, playbackID) {
		return false
	}
	if len(s.playTranscodes(user, client, key, playbackID)) < len(s.transcodes.forClient(user, client, key)) {
		return true
	}
	return slices.ContainsFunc(s.sessions.list(), func(e playEntry) bool {
		return e.user.ID == user && e.client.ClientID == client && e.key == key && e.client.SessionID != "" && e.client.SessionID != playbackID
	})
}

// The caller holds the owner gate. Never release the shared playback source.
func (s *Server) cleanSupersededEncoders(ctx context.Context, user int64, client string, key frontend.RatingKey, playbackID string) {
	for _, id := range s.transcodes.forClient(user, client, key) {
		unlock, err := s.lockEncoder(ctx, id)
		if err != nil {
			return
		}
		e, ok := s.transcodes.get(id)
		if ok && e.userID == user && e.clientID == client && e.key == key &&
			e.playbackID == playbackID && s.playbackOwners.Stale(user, client, key, playbackID) {
			if s.transcoder() != nil {
				s.stopPlexHLS(id)
			}
			s.dropTranscode(id)
		}
		unlock()
	}
}
