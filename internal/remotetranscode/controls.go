package remotetranscode

import (
	"context"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func softSubtitle(info core.MediaInfo, index int) bool {
	if index < 0 || index > 100000 {
		return false
	}
	for _, s := range info.Streams {
		if s.Index == index && s.Type == "subtitle" && !s.External && s.ExternalURL == "" {
			switch strings.ToLower(s.Codec) {
			case "ass", "ssa", "subrip", "srt", "webvtt", "mov_text", "text":
				return true
			}
		}
	}
	return false
}

// Touch and PlaybackState use bounded explicit RPCs; there is no background loop.
// HTTP sessions support Touch but have no local PlaybackState contract.
func (s *Session) Touch() { s.control("touch", "") }
func (s *Session) PlaybackState(state string) {
	if state == "playing" || state == "paused" || state == "stopped" {
		s.control("playback-state", state)
	}
}
func (s *Session) control(op, state string) {
	if !s.adapter.Capabilities().Controls {
		return
	}
	s.mu.Lock()
	stopped := s.stopped
	s.mu.Unlock()
	if stopped {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r, err := s.adapter.call(ctx, message{Op: op, State: state, Identity: s.id}, nil)
	if err != nil {
		return
	}
	defer r.Body.Close()
	if s.observe(r) == nil {
		s.touch()
	}
}

// ServeSoftSubtitle attaches only to this execution's selected embedded ASS
// output. It never extracts via an additional URL, source reader or process.
func (s *Session) ServeSoftSubtitle(w http.ResponseWriter, r *http.Request, index int) bool {
	served, _ := s.RelaySoftSubtitle(w, r, index)
	return served
}

// RelaySoftSubtitle is ServeSoftSubtitle, and tells whether the other server
// was lost, before it answered or in the middle of the text.
func (s *Session) RelaySoftSubtitle(w http.ResponseWriter, r *http.Request, index int) (served, lost bool) {
	if r.Method != http.MethodGet || !s.adapter.Capabilities().SoftSubtitles || index < 0 || index > 100000 {
		return false, false
	}
	s.mu.Lock()
	stopped := s.stopped
	s.mu.Unlock()
	if stopped {
		return false, false
	}
	response, err := s.adapter.call(r.Context(), message{Op: "soft-subtitle", Identity: s.id, Subtitle: index, Head: r.Method == http.MethodHead}, r.Header)
	if err != nil {
		return false, r.Context().Err() == nil
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		switch response.StatusCode {
		case http.StatusNotFound, http.StatusConflict, http.StatusGone, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return false, true
		}
		return false, false
	}
	for _, h := range []string{"Content-Type", "Content-Length", "Cache-Control", "ETag", "Last-Modified"} {
		if v := response.Header.Values(h); len(v) > 0 {
			w.Header()[h] = v
		}
	}
	w.WriteHeader(response.StatusCode)
	s.touch()
	body := &readFailure{Reader: response.Body}
	_, _ = io.Copy(flushingWriter{w}, body)
	return true, body.failed && r.Context().Err() == nil
}

// readFailure tells a stream that broke from a reader that stopped taking it.
type readFailure struct {
	io.Reader
	failed bool
}

func (f *readFailure) Read(p []byte) (int, error) {
	n, err := f.Reader.Read(p)
	f.failed = f.failed || err != nil && err != io.EOF
	return n, err
}
