package clusterplayback

import (
	"context"
	"log/slog"
	"net/http"
	"sync/atomic"

	"github.com/braedonsaunders/ether/internal/core"
)

// continuousStream is what is known of a conversion that reaches the app as one
// response. Once the app has part of it, no other encoder can go on with it: a
// second one begins where the stream began, and the app would take that for the
// place it was at. So it breaks off, as a failure, and the app keeps its place.
type continuousStream struct {
	broken   context.Context // done once nothing more can come
	breakOff context.CancelFunc
	shown    atomic.Bool // the app has part of it
	whole    atomic.Bool // the app has all of it
}

func (r *Runtime) continuousStream(id string) *continuousStream {
	r.mu.Lock()
	defer r.mu.Unlock()
	x := r.executions[id]
	if x == nil || x.initial == nil || x.initial.request.Protocol != core.ProtocolHTTP {
		return nil
	}
	if x.stream == nil {
		ctx, cancel := context.WithCancel(context.Background())
		x.stream = &continuousStream{broken: ctx, breakOff: cancel}
	}
	return x.stream
}

func (c *continuousStream) lose(session string) {
	if c.broken.Err() != nil {
		return
	}
	c.breakOff()
	if !c.whole.Load() {
		slog.Warn("a film converted as one continuous stream has lost its converter; it can't go on with another one, and playing it again resumes from the saved position", "session", session)
	}
}

func (s *controlledSession) ServeHTTP(w http.ResponseWriter, q *http.Request) {
	stream := s.r.continuousStream(s.ID())
	if stream == nil || s.localFallbackSession() != nil {
		s.serveStream(w, q)
		return
	}
	if stream.broken.Err() != nil {
		http.Error(w, "stream ended", http.StatusGone)
		return
	}
	ctx, cancel := context.WithCancel(q.Context())
	defer cancel()
	defer context.AfterFunc(stream.broken, cancel)()
	defer func() {
		failed := recover()
		if failed != nil && failed != http.ErrAbortHandler {
			panic(failed)
		}
		if failed != nil && stream.shown.Load() && q.Context().Err() == nil {
			stream.lose(s.ID()) // the converter broke it off
		}
		if failed == nil && stream.broken.Err() == nil {
			if q.Context().Err() == nil && stream.shown.Load() {
				stream.whole.Store(true)
			}
			return
		}
		// A cut response must not read as the end of the film.
		if failed != nil || stream.shown.Load() {
			panic(http.ErrAbortHandler)
		}
	}()
	s.serveStream(&streamWriter{ResponseWriter: w, stream: stream, method: q.Method}, q.WithContext(ctx))
}

// ProgressiveFailed reports a continuous stream that broke off, so that where
// the app says it was stays the place, and the end of the stream is not taken
// for the end of the film.
func (s *controlledSession) ProgressiveFailed() bool {
	if local := s.localFallbackSession(); local != nil {
		failed, ok := local.(interface{ ProgressiveFailed() bool })
		return ok && failed.ProgressiveFailed()
	}
	stream := s.r.continuousStream(s.ID())
	return stream != nil && stream.broken.Err() != nil && !stream.whole.Load()
}

// streamWriter notes that the app has been given part of a stream.
type streamWriter struct {
	http.ResponseWriter
	stream *continuousStream
	method string
	status int
}

func (w *streamWriter) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *streamWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(p)
	if core.PlaybackMediaDelivered(w.method, true, w.status, int64(n)) {
		w.stream.shown.Store(true)
	}
	return n, err
}

func (w *streamWriter) Flush() { _ = http.NewResponseController(w.ResponseWriter).Flush() }

func (w *streamWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
