package plex

import (
	"crypto/sha256"
	"errors"
	"net/http"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/frontend"
	parts "github.com/braedonsaunders/ether/internal/frontend/kit/plexparts"
)

// partRead is one app that reads one original file by its part address.
type partRead struct {
	account      [32]byte
	client, path string
}

// partPlay is the play that such a read belongs to.
type partPlay struct {
	owner           playIdentityKey
	session, source string
	release         string // as the address names it
	admittedRelease string
	media           int64
}

// partPlays finds the play of the next read. An entry lasts as long as its play runs here.
type partPlays struct {
	mu sync.Mutex
	m  map[partRead]partPlay
}

func partReadOf(r *http.Request) (partRead, bool) {
	token := plexParam(r, "X-Plex-Token")
	if token == "" || r.Method != http.MethodGet || r.URL.RawPath != "" || !strings.HasPrefix(r.URL.Path, "/library/parts/") || r.URL.Query().Has("download") {
		return partRead{}, false
	}
	return partRead{sha256.Sum256([]byte(token)), plexParam(r, "X-Plex-Client-Identifier"), r.URL.Path}, true
}

// runningPart is the play that the request reads on, and what it keeps.
func (s *Server) runningPart(r *http.Request) (partPlay, *frontend.KeptAnswers) {
	read, ok := partReadOf(r)
	running, _ := s.broker().(frontend.RunningPartReader)
	if !ok || running == nil {
		return partPlay{}, nil
	}
	s.partPlays.mu.Lock()
	play, ok := s.partPlays.m[read]
	s.partPlays.mu.Unlock()
	if !ok || s.playIDs.admittedPlayID(play.owner) != play.source {
		return partPlay{}, nil
	}
	// It is still what the address stands for: no other play and no other copy.
	copy := ""
	if play.release != "" {
		copy = play.admittedRelease
	}
	now := s.plexSources().Part(play.owner.userID, play.owner.clientID, play.owner.key, copy)
	if !now.Matches || now.Session == nil || now.Session.ID != play.source {
		return partPlay{}, nil
	}
	return play, running.RunningPart(play.session, play.source)
}

// noteRunningPart remembers the play for the next read, and asks now what that one will:
// the database can be gone by then.
func (s *Server) noteRunningPart(r *http.Request, pr *Request, play partPlay) {
	read, ok := partReadOf(r)
	running, _ := s.broker().(frontend.RunningPartReader)
	if !ok || running == nil {
		return
	}
	if kept := frontend.KeptWith(r.Context()); kept != nil {
		running.KeepPart(play.session, play.source, kept)
		_ = running.PartRefusal(r.Context(), pr.User, play.session, play.source, pr.Remote)
	}
	p := &s.partPlays
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.m[read] == play {
		return
	}
	for other, old := range p.m {
		if running.RunningPart(old.session, old.source) == nil {
			delete(p.m, other)
		}
	}
	if p.m == nil {
		p.m = map[partRead]partPlay{}
	}
	p.m[read] = play
}

// serveRunningPart sends the next range of a file that this app is reading. It reports
// false where the whole way has to answer, a refusal among them.
func (s *Server) serveRunningPart(w http.ResponseWriter, r *http.Request, pr *Request) bool {
	play, kept := s.runningPart(r)
	if kept == nil || play.owner.userID != pr.User.ID || isReleaseChoice(play.release) && !s.canChooseRelease(pr.User) {
		return false
	}
	switch err := s.broker().(frontend.RunningPartReader).PartRefusal(r.Context(), pr.User, play.session, play.source, pr.Remote); {
	case errors.Is(err, frontend.PlaybackPolicyUnavailable):
		writePolicyUnanswered(w)
		return true
	case err != nil:
		return false
	}
	s.playIDs.admit(play.owner, play.media, play.source, play.admittedRelease, false, s.now())
	s.playbackOwners.Bind(play.owner.userID, play.owner.clientID, play.owner.key, pr.SessionID, play.source, false, s.now())
	if s.partDirectDelivery(w, r, play.source) {
		return true
	}
	access := s.plexAccess(pr)
	access.Device.ID = play.owner.clientID
	s.servePartRange(w, parts.Request(r), access, play)
	return true
}

// servePartRange sends the bytes and looks for another copy once the file is lost.
func (s *Server) servePartRange(w http.ResponseWriter, r *http.Request, access frontend.SessionAccess, play partPlay) {
	cw := s.newCountWriter(w, r)
	var recoverOriginal func()
	if reader, ok := s.broker().(frontend.OriginalRangeReader); ok && play.session != "" {
		request := reader.OriginalRange(r.Context(), access, play.session, play.release, r.URL.Query().Get("sourceRevision"))
		if lost := request.Lost; lost != nil {
			request.Lost = func() { recoverOriginal = lost }
			r = r.WithContext(frontend.WithOriginalRange(r.Context(), request))
		}
	}
	s.plexSources().ServePart(cw, r, play.source)
	cw.finish()
	if recoverOriginal != nil {
		recoverOriginal()
	}
}
