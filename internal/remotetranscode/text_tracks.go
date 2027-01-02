package remotetranscode

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/subtitles"
)

// TextTracks are the embedded text tracks the converting server writes out
// beside the picture, for apps that fetch them on their own.
type TextTracks struct {
	Streams  []int
	Source   string // names the file for the cue cache; the release does when empty
	Seekable bool   // a window can be read from the file on its own
}

// textTracks is nil when r carries no track an app could ask for.
func textTracks(r core.HLSRequest) *TextTracks {
	if len(r.TextSubtitleStreams) == 0 {
		return nil
	}
	return &TextTracks{Streams: slices.Clone(r.TextSubtitleStreams), Source: r.TextSubtitleSource, Seekable: r.SeekableTextSubtitles}
}

func (t *TextTracks) valid(info core.MediaInfo) bool {
	return len(t.Streams) <= 128 && len(t.Source) <= 512 &&
		!slices.ContainsFunc(t.Streams, func(index int) bool { return !softSubtitle(info, index) })
}

// ApplyText puts the tracks s carries on a request rebuilt from it.
func (s Start) ApplyText(q *core.HLSRequest) {
	if t := s.Text; t != nil {
		q.TextSubtitleStreams, q.TextSubtitleSource, q.SeekableTextSubtitles = slices.Clone(t.Streams), t.Source, t.Seekable
	}
}

// textRenditions is what a converting session does with the tracks it carries.
type textRenditions interface {
	HasTextSubtitle(int) bool
	TextSubtitleCues(int, time.Duration, time.Duration) ([]subtitles.Cue, error)
	ServeTextSubtitlePlaylist(http.ResponseWriter, *http.Request, int)
	ServeTextSubtitleSegment(http.ResponseWriter, *http.Request, int, int)
}

func (s *Session) HasTextSubtitle(index int) bool {
	return s.adapter.Capabilities().TextRenditions && slices.Contains(s.text, index)
}

func (s *Session) ServeTextSubtitlePlaylist(w http.ResponseWriter, r *http.Request, index int) {
	if !s.HasTextSubtitle(index) {
		http.NotFound(w, r)
		return
	}
	s.serveRepresentation(w, r, message{Op: "text-playlist", Subtitle: index})
}

func (s *Session) ServeTextSubtitleSegment(w http.ResponseWriter, r *http.Request, index, n int) {
	if !s.HasTextSubtitle(index) || n < 0 {
		http.NotFound(w, r)
		return
	}
	s.serveRepresentation(w, r, message{Op: "text-segment", Subtitle: index, Segment: n})
}

type cueWindow struct {
	index    int
	from, to time.Duration
	read     time.Time
	cues     []subtitles.Cue
}

// TextSubtitleCues asks the converting server for a window of cues. A stream of
// text asks many times a second, so an answer serves the same window for one.
func (s *Session) TextSubtitleCues(index int, from, to time.Duration) ([]subtitles.Cue, error) {
	if !s.HasTextSubtitle(index) || from < 0 || to < from {
		return nil, ErrUnsupported
	}
	s.mu.Lock()
	last := s.cues
	s.mu.Unlock()
	if last.index == index && time.Since(last.read) < time.Second && (from-last.from).Abs() < 2*time.Second && (to-last.to).Abs() < 2*time.Second {
		return last.cues, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	response, err := s.adapter.call(ctx, message{Op: "text-cues", Identity: s.id, Subtitle: index, From: int64(from), To: int64(to)}, nil)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, ErrUncertain
	}
	var cues []subtitles.Cue
	if err := json.NewDecoder(io.LimitReader(response.Body, 4<<20)).Decode(&cues); err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.cues = cueWindow{index: index, from: from, to: to, read: time.Now(), cues: cues}
	s.mu.Unlock()
	return cues, nil
}

var _ textRenditions = (*Session)(nil)
