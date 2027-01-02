package plex

import (
	"context"
	"errors"
	"net/http"
	"sync"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/lru"
)

func (s *Server) plexStreamAccess(u *frontend.Viewer) frontend.SessionAccess {
	return frontend.SessionAccess{Viewer: u, Protocol: "plex"}
}

func (s *Server) assignStream(ctx context.Context, u *frontend.Viewer, binding frontend.StreamBinding) int64 {
	rt := s.streams()
	if s == nil || rt == nil {
		return 0
	}
	id, err := rt.BindStream(ctx, s.plexStreamAccess(u), binding)
	if err != nil {
		return 0
	}
	return id
}

func (s *Server) resolveStream(ctx context.Context, u *frontend.Viewer, id int64) (frontend.StreamBinding, error) {
	rt := s.streams()
	if s == nil || rt == nil {
		return frontend.StreamBinding{}, frontend.ErrNotFound
	}
	return rt.ResolveStream(ctx, s.plexStreamAccess(u), id)
}

// resolveIssuedStream resolves a stream id a client sent back. The broker
// authorizes it and names the title; when a probe or failover moved that
// id onto another track for this client, the track it names now is
// returned instead of the title-wide binding.
func (s *Server) resolveIssuedStream(ctx context.Context, u *frontend.Viewer, clientID string, id int64) (frontend.StreamBinding, error) {
	binding, err := s.resolveStream(ctx, u, id)
	if err != nil || u == nil || s.playIDs == nil {
		return binding, err
	}
	if t, remapped, known, issuedEst := s.playIDs.resolve(playIdentityKey{userID: u.ID, clientID: clientID, key: binding.Key}, id); remapped {
		binding.Index, binding.Info, binding.Estimated = t.index, t.info, t.estimated
	} else if known {
		binding.Estimated = issuedEst
	}
	return binding, nil
}

// listedTitles are the titles, by viewer, whose probed tracks this server has
// listed or has tried to list for a choice.
type listedTitles struct {
	mu   sync.Mutex
	seen *lru.Cache[listedTitle, struct{}]
}

type listedTitle struct {
	viewer int64
	key    frontend.RatingKey
}

// add reports whether the title was not noted for the viewer before.
func (l *listedTitles) add(viewer int64, key frontend.RatingKey) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.seen == nil {
		l.seen = lru.New(lru.Options[listedTitle, struct{}]{MaxEntries: 8192})
	}
	id := listedTitle{viewer, key}
	if _, ok := l.seen.Get(id); ok {
		return false
	}
	l.seen.Add(id, struct{}{})
	return true
}

// resolveTitleStream resolves a stream id a client names for one title. The id
// is the track's own, so another server of the cluster, or this one before a
// restart, may have handed it out: an unknown one is looked up again once the
// title's tracks have been listed here. Where they have been, it is unknown:
// apps send stale ids often, and those must not cost a probe each.
func (s *Server) resolveTitleStream(ctx context.Context, pr *Request, key frontend.RatingKey, id int64) (frontend.StreamBinding, error) {
	binding, err := s.resolveIssuedStream(ctx, pr.User, pr.ClientID, id)
	if pr.User == nil || !errors.Is(err, frontend.ErrNotFound) {
		return binding, err
	}
	t, terr := s.metadataTitle(ctx, pr, key)
	if terr != nil || t == nil || !s.visibleOrWatchlistTitle(ctx, pr, t) || !s.listed.add(pr.User.ID, key) {
		return binding, err
	}
	// A server that never opened the title has not read its tracks either. A
	// choice is made to play, so it waits for the probe Play uses.
	if prober, ok := s.playback().(frontend.PlayMetadataProber); ok {
		probe, cancel := context.WithTimeout(ctx, detailProbeBudget)
		defer cancel()
		if perr := prober.ProbePlayMetadata(probe, pr.User, t.Key, s.clientCapsForKey(pr, t.Key)); perr != nil {
			s.log.Debug("list tracks for a stream choice", "error", perr)
		}
	}
	s.detail(ctx, pr, t, false, false, false, false, "")
	return s.resolveIssuedStream(ctx, pr.User, pr.ClientID, id)
}

// writeStreamRefusal answers for a stream id the broker did not resolve. Only
// ErrUnauthorized is a refusal; anything else is a lookup that failed.
func writeStreamRefusal(w http.ResponseWriter, err error) {
	if errors.Is(err, frontend.ErrUnauthorized) {
		writeHTTPError(w, http.StatusUnauthorized)
		return
	}
	writePolicyUnanswered(w)
}

func streamMiss(err error) bool {
	return err == nil || errors.Is(err, frontend.ErrNotFound)
}
