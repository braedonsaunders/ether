package frontend

import (
	"context"
	"net/http"

	"github.com/braedonsaunders/ether/internal/core"
)

type HLSCopyDelivery = core.HLSCopyDelivery

var WithHLSCopyDelivery = core.WithHLSCopyDelivery

// TrackEncodedResponse meters the media response against its source playback ID.
func TrackEncodedResponse(w http.ResponseWriter, r *http.Request, playback Playback, playID string) (http.ResponseWriter, func()) {
	if r.Method == http.MethodGet && playID != "" {
		if tracker, ok := playback.(interface {
			TrackEncodedDeliveryContext(context.Context, string) (func(int), func())
		}); ok {
			record, finish := tracker.TrackEncodedDeliveryContext(r.Context(), playID)
			return MeterMediaResponse(w, record), finish
		}
		if tracker, ok := playback.(interface {
			TrackEncodedDelivery(string) (func(int), func())
		}); ok {
			record, finish := tracker.TrackEncodedDelivery(playID)
			return MeterMediaResponse(w, record), finish
		}
	}
	return w, func() {}
}

// startupStreamBytes is more than the header of a converted film that is one long
// response: what comes after it is picture and sound.
const startupStreamBytes = 1 << 20

// TrackEncodedStream is TrackEncodedResponse for a converted film that is one long
// response. It has no pieces to complete, so its start is delivered with the first bytes
// after the header.
func TrackEncodedStream(w http.ResponseWriter, r *http.Request, playback Playback, playID string) (http.ResponseWriter, func()) {
	w, finish := TrackEncodedResponse(w, r.WithContext(core.WithOneFile(r.Context())), playback, playID)
	if films, ok := playback.(interface {
		FilmWrites(string) (func(), func(int))
	}); ok && r.Method == http.MethodGet && playID != "" {
		if offer, took := films.FilmWrites(playID); offer != nil {
			w = &filmWriter{w, offer, took}
		}
	}
	r = ObserveStartupSegment(r, playback, playID, true)
	left := startupStreamBytes
	return MeterMediaResponse(w, func(n int) {
		if left > 0 {
			if left -= n; left <= 0 {
				core.NoteStartupSegmentDelivered(r.Context())
			}
		}
	}), finish
}

// filmWriter tells when the app of a film takes something.
type filmWriter struct {
	http.ResponseWriter
	offer func()
	took  func(int)
}

func (w *filmWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *filmWriter) Write(p []byte) (n int, err error) {
	return core.WriteParts(p, func(part []byte) (n int, err error) {
		w.offer()
		defer func() { w.took(n) }()
		return w.ResponseWriter.Write(part)
	})
}

// ObserveStartupSegment binds a video segment response to its source playback.
func ObserveStartupSegment(r *http.Request, playback Playback, playID string, videoSegment bool) *http.Request {
	if r.Method == http.MethodGet && videoSegment {
		if tracker, ok := playback.(interface{ TrackStartupSegment(string) func() }); ok {
			return r.WithContext(core.WithStartupSegment(r.Context(), tracker.TrackStartupSegment(playID)))
		}
	}
	return r
}

// TrackExtraResponse meters an authenticated clip when the host supports it.
func TrackExtraResponse(source any, w http.ResponseWriter, r *http.Request, row PlaySession) (http.ResponseWriter, *http.Request, func()) {
	if tracker, ok := source.(interface {
		TrackExtraMedia(http.ResponseWriter, *http.Request, PlaySession) (http.ResponseWriter, *http.Request, func())
	}); ok {
		return tracker.TrackExtraMedia(w, r, row)
	}
	return w, r, func() {}
}

// MeterMediaResponse observes the bytes written in a successful media response.
func MeterMediaResponse(w http.ResponseWriter, record func(int)) http.ResponseWriter {
	return &mediaDeliveryWriter{ResponseWriter: w, record: record}
}

// mediaDeliveryWriter counts media accepted by the HTTP response,
// excluding error bodies and redirects. Unwrap preserves response control
// (including flush and write deadlines) for streaming encoders.
type mediaDeliveryWriter struct {
	http.ResponseWriter
	record func(int)
	status int
}

func (w *mediaDeliveryWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *mediaDeliveryWriter) Flush() { _ = w.FlushError() }

func (w *mediaDeliveryWriter) FlushError() error {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *mediaDeliveryWriter) WriteHeader(status int) {
	if w.status == 0 && status >= 200 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *mediaDeliveryWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(p)
	if n > 0 && (w.status == http.StatusOK || w.status == http.StatusPartialContent) {
		w.record(n)
	}
	return n, err
}

// WithPressed and Pressed carry when a request to play came in.
var (
	WithPressed = core.WithPressed
	Pressed     = core.Pressed
)
