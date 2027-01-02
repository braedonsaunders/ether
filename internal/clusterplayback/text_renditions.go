package clusterplayback

import (
	"net/http"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/subtitles"
)

type textRenditions interface {
	HasTextSubtitle(int) bool
	TextSubtitleCues(int, time.Duration, time.Duration) ([]subtitles.Cue, error)
	ServeTextSubtitlePlaylist(http.ResponseWriter, *http.Request, int)
	ServeTextSubtitleSegment(http.ResponseWriter, *http.Request, int, int)
}

func (s *controlledSession) HasTextSubtitle(index int) bool {
	if local, ok := s.localFallbackSession().(textRenditions); ok {
		return local.HasTextSubtitle(index)
	}
	return s.Session != nil && s.Session.HasTextSubtitle(index)
}

// TextSubtitleCues has no cues, rather than an error that would end the
// stream of text, while the converting server does not answer: the takeover
// that the player's next request brings serves them from here.
func (s *controlledSession) TextSubtitleCues(index int, from, to time.Duration) ([]subtitles.Cue, error) {
	if local, ok := s.localFallbackSession().(textRenditions); ok {
		return local.TextSubtitleCues(index, from, to)
	}
	if s.Session == nil {
		return nil, nil
	}
	cues, err := s.Session.TextSubtitleCues(index, from, to)
	if err != nil {
		return nil, nil
	}
	return cues, nil
}

func (s *controlledSession) ServeTextSubtitlePlaylist(w http.ResponseWriter, q *http.Request, index int) {
	s.serveText(w, q,
		func(rw http.ResponseWriter, r *http.Request) { s.Session.ServeTextSubtitlePlaylist(rw, r, index) },
		func(local textRenditions, rw http.ResponseWriter, r *http.Request) {
			local.ServeTextSubtitlePlaylist(rw, r, index)
		},
	)
}

func (s *controlledSession) ServeTextSubtitleSegment(w http.ResponseWriter, q *http.Request, index, n int) {
	s.serveText(w, q,
		func(rw http.ResponseWriter, r *http.Request) { s.Session.ServeTextSubtitleSegment(rw, r, index, n) },
		func(local textRenditions, rw http.ResponseWriter, r *http.Request) {
			local.ServeTextSubtitleSegment(rw, r, index, n)
		},
	)
}

// serveText takes the film over only when the converting server is out of
// reach: "not yet" and "no such piece" are answers a healthy one gives about
// text.
func (s *controlledSession) serveText(w http.ResponseWriter, q *http.Request, remote func(http.ResponseWriter, *http.Request), local func(textRenditions, http.ResponseWriter, *http.Request)) {
	s.serveFallback(w, q, true, remote, func(session core.HLSSession, rw http.ResponseWriter, r *http.Request) {
		tracks, ok := session.(textRenditions)
		if !ok {
			http.NotFound(rw, r)
			return
		}
		local(tracks, rw, r)
	})
}
