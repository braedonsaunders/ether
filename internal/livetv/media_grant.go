package livetv

import (
	"cmp"
	"context"
	"net/http"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/mediacheck"
	"github.com/braedonsaunders/ether/internal/streamgrant"
)

func (s *Service) ForgetPieces(id int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ss := range s.sessions {
		if ss.info.UserID == id {
			ss.piece.Forget()
			ss.grantPiece.Forget()
		}
	}
}
func (s *Service) Piece(r *http.Request) (*mediacheck.Play, string) {
	id, credential := MediaCredential(r)
	if credential == "" {
		return nil, ""
	}
	s.mu.Lock()
	ss := s.sessions[id]
	s.mu.Unlock()
	if ss == nil {
		return nil, ""
	}
	ss.mu.Lock()
	defer ss.mu.Unlock()
	if !ss.ready || ss.closed || !strings.HasPrefix(credential, accountCredential) && credential != ss.streamGrant {
		return nil, ""
	}
	return &ss.piece, credential
}

const accountCredential = "account:"

// MediaCredential is the live session whose media is asked for, and what the app shows
// for it: its account's token or a stream grant. Nothing for any other request.
func MediaCredential(r *http.Request) (id, credential string) {
	id, ok := liveMediaSessionID(r.URL.Path)
	if !ok {
		return "", ""
	}
	if token := cmp.Or(r.Header.Get("X-Plex-Token"), r.URL.Query().Get("X-Plex-Token")); token != "" {
		return id, accountCredential + token
	}
	return id, r.URL.Query().Get(streamgrant.StreamGrantParam)
}

// RelayedPiece is Piece for a request that another server passes on for its viewer, and
// whether that viewer is away from home. About a stream grant it asks before the piece.
func (s *Service) RelayedPiece(path, id string, viewer int64, grant bool) (*mediacheck.Play, bool) {
	if grant {
		id, _ = liveMediaSessionID(path)
	}
	s.mu.Lock()
	ss := s.sessions[id]
	s.mu.Unlock()
	if ss == nil {
		return nil, false
	}
	ss.mu.Lock()
	defer ss.mu.Unlock()
	switch {
	case !ss.ready || ss.closed:
	case grant:
		return &ss.grantPiece, ss.caps.Remote
	case ss.info.UserID == viewer:
		return &ss.piece, ss.caps.Remote
	}
	return nil, false
}

// liveMediaSessionID is a playback path under one live session. Session
// metadata and stop routes are not media.
func liveMediaSessionID(path string) (string, bool) {
	rest, ok := strings.CutPrefix(path, "/livetv/sessions/")
	if !ok {
		return "", false
	}
	id, tail, ok := strings.Cut(rest, "/")
	if !ok || id == "" || strings.Contains(id, "/") {
		return "", false
	}
	_, media, ok := strings.Cut(tail, "/")
	if !ok || media == "" {
		return "", false
	}
	switch {
	case media == "index.m3u8":
	case strings.HasPrefix(media, "relay/"), strings.HasPrefix(media, "resource/"), strings.HasPrefix(media, "program/"), strings.HasPrefix(media, "dash/"):
	default:
		return "", false
	}
	return id, true
}

// AuthenticateMediaGrant authorizes GET and HEAD media for the session that
// minted the stream grant. It does not accept account tokens and it does not
// authorize session control.
func (s *Service) AuthenticateMediaGrant(r *http.Request, active func(context.Context, int64) *core.User) (*core.User, bool) {
	if s == nil || r == nil || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		return nil, false
	}
	id, ok := liveMediaSessionID(r.URL.Path)
	if !ok {
		return nil, false
	}
	s.mu.Lock()
	ss := s.sessions[id]
	s.mu.Unlock()
	if ss == nil {
		return nil, false
	}
	ss.mu.Lock()
	grant, userID, closed := ss.streamGrant, ss.info.UserID, ss.closed
	ss.mu.Unlock()
	if closed || grant == "" {
		return nil, false
	}
	return streamgrant.AuthenticateGrant(r.Context(), r.Method, r.URL.Query().Get(streamgrant.StreamGrantParam), streamgrant.GrantBinding{Token: grant, ViewerID: userID, Started: true}, active)
}

// Local playback authenticates every media request on the local listener.
func newMediaGrant(ctx context.Context) string {
	if frontend.LocalPlayback(ctx) {
		return ""
	}
	return randomID()
}
