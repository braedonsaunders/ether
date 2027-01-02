package plex

import (
	"context"
	"errors"
	"net/http"
	"path"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	parts "github.com/braedonsaunders/ether/internal/frontend/kit/plexparts"
)

func (s *Server) films() frontend.Films {
	films, _ := s.broker().(frontend.Films)
	return films
}

// Publish the actual output after binding the encoder and minting both media
// credentials, before the player can ask a different server for a segment.
func (s *Server) saveFilm(ctx context.Context, e *transcodeEntry, q frontend.HLSRequest, hs frontend.HLSSession) {
	films := s.films()
	if films == nil || e.localOnly || e.clientID == "" || q.LiveInput {
		return
	}
	q.Decision = e.decision
	plan := frontend.FilmPlan{StreamToken: e.streamToken, ReadToken: s.readCaps.token(e.id), Subtitle: e.subtitle, ManualSubtitle: e.requested.manualSubtitle, SubtitleSet: e.requested.subSet, MDE: e.requested.mde}
	if err := films.SaveFilm(ctx, e.id, e.playID, plan, q, hs); err != nil {
		s.log.Warn("save Plex film for recovery", "session", e.id, "err", err)
	}
}

// Reading authentication facts must never claim a play or open a source.
// Keep them on this request until normal Plex authentication has succeeded.
func (s *Server) lookupFilm(r *http.Request, pr *Request) {
	id, ok := strictPlexMediaID(r)
	if !ok {
		return
	}
	films := s.films()
	if films == nil {
		return
	}
	// A started entry answers for itself while its encoder runs or this
	// server holds the play. Otherwise it is what a play left behind here
	// when another server took it over, and the record counts.
	if e, ok := s.transcodes.table.Get(id); ok && e.Started {
		if _, running := s.plexHLSSession(id); running {
			return
		}
		if held, _ := films.FilmHere(r.Context(), id, ""); held {
			return
		}
	}
	p, err := films.Film(r.Context(), id, 0, "", "", "")
	if err != nil || p.StreamToken == "" || p.ClientID == "" {
		return
	}
	pr.film = &p
}

func filmEntry(p *frontend.Film) *transcodeEntry {
	b := restartHLSBinding{ID: p.ID, PlaybackID: p.PlaybackID, ClientID: p.ClientID, ViewerID: p.ViewerID, Item: p.Item, Caps: p.Caps, Options: p.Options, Subtitle: p.Subtitle, Offset: p.Request.StartOffset, StreamToken: p.StreamToken, Request: p.Request}
	e := b.entry()
	if p.Format == frontend.StreamDASH {
		e.requested.protocol = frontend.ProtocolDASH
	}
	e.requested.manualSubtitle, e.requested.subSet, e.requested.mde = p.ManualSubtitle, p.SubtitleSet, p.MDE
	return e
}

// The private hop replays the original authorized URL at a healthy owner.
// Only the request that could not reach it needs the claim path.
func (s *Server) resumeFilm(w http.ResponseWriter, r *http.Request, p *frontend.Film) bool {
	pr := FromContext(r.Context())
	if pr.User == nil || pr.User.ID != p.ViewerID || !pr.Capability && pr.ClientID != p.ClientID {
		writeHTTPError(w, http.StatusForbidden)
		return true
	}
	name := path.Base(r.URL.Path)
	if strings.HasPrefix(name, "g-") && !strings.HasPrefix(name, "g-"+p.Request.MediaGeneration+"-") {
		writeHTTPError(w, http.StatusNotFound)
		return true
	}
	if s.answeredByOwner(w, r, p.ID) {
		return true
	}
	ctx := r.Context()
	unlock, err := s.lockPlaybackOwner(ctx, p.ViewerID, p.ClientID)
	if err != nil {
		s.writeErr(w, r, err)
		return true
	}
	defer unlock()
	unlockEncoder, err := s.lockEncoder(ctx, p.ID)
	if err != nil {
		s.writeErr(w, r, err)
		return true
	}
	defer unlockEncoder()
	access := s.plexAccess(pr)
	access.Device.ID = p.ClientID
	ps, err := s.films().ResumeFilm(ctx, access, *p, r.URL.Path, 0)
	if err != nil {
		if !s.answeredByOwner(w, r, p.ID) {
			s.writeErr(w, r, err)
		}
		return true
	}
	e := filmEntry(p)
	e.playID, e.info, e.updatedAt = ps.ID, ps.Info, s.now()
	s.transcodes.put(e)
	s.readCaps.restore(p.ReadToken, p.ID, p.ClientID, p.ViewerID, p.Item)
	s.playbackOwners.Bind(p.ViewerID, p.ClientID, p.Item, p.PlaybackID, ps.ID, true, s.now())
	s.rebindSessionTranscode(e)
	return false
}

// A range retains the exact original Part, including an issued version whose
// picker state lived only on the lost server. Downloads are separate.
func (s *Server) resumePart(w http.ResponseWriter, r *http.Request, pr *Request) bool {
	films := s.films()
	if films == nil || pr.ClientID == "" || r.Header.Get("Range") == "" {
		return false
	}
	if _, ok := partReadOf(r); !ok {
		return false
	}
	ctx := r.Context()
	p, err := films.Film(ctx, "", pr.User.ID, pr.ClientID, pr.SessionID, r.URL.Path)
	if errors.Is(err, frontend.ErrNotFound) {
		return false
	}
	if err != nil {
		s.writeErr(w, r, err)
		return true
	}
	if isReleaseChoice(p.Selector) && !s.canChooseRelease(pr.User) {
		writeHTTPError(w, http.StatusForbidden)
		return true
	}
	if s.answeredByOwner(w, r, p.ID) {
		return true
	}
	access := s.plexAccess(pr)
	ps, err := films.ResumeFilm(ctx, access, p, "", restartRangeStart(r.Header.Get("Range")))
	if err != nil {
		if !s.answeredByOwner(w, r, p.ID) {
			s.writeErr(w, r, err)
		}
		return true
	}
	play := partPlay{owner: s.playIdentityFor(pr, p.Item), session: p.ID, source: ps.ID, release: p.Selector, media: p.Media, admittedRelease: p.Release}
	s.playIDs.admit(play.owner, play.media, ps.ID, p.Release, false, s.now())
	s.noteRunningPart(r, pr, play)
	s.playbackOwners.Bind(pr.User.ID, p.ClientID, p.Item, p.PlaybackID, ps.ID, false, s.now())
	if !s.partDirectDelivery(w, r, ps.ID) {
		s.servePartRange(w, parts.Request(r), access, play)
	}
	return true
}

// The key allocated at admission belongs to the play, on every server,
// whether or not this one holds it or its holder still runs.
func (s *Server) filmSessionKey(ctx context.Context, pr *Request, id string) int {
	if id != "" {
		var key int
		if s.cl.db.QueryRowContext(ctx, "SELECT session_key FROM plex_sessions WHERE id=? AND surface='plex' AND user_id=? AND device_id=? AND active=1 AND session_key>0", id, pr.User.ID, pr.ClientID).Scan(&key) == nil {
			return key
		}
	}
	return s.cl.allocSessionKey()
}
