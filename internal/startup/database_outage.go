package startup

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const databaseUnavailableMessage = "Ether can't reach its database. Ether will keep trying."

type MediaGate func(http.Handler, http.ResponseWriter, *http.Request) bool

func (d *DatabaseOutage) SetMedia(g MediaGate) { d.media.Store(&g) }

// DatabaseOutage tracks the current period of database connectivity. The
// monitor cancels requests still waiting for their first response on loss of
// connectivity. Already-started responses keep their original lifetime.
//
// What somebody saves is neither refused nor cancelled at once (see saves): it waits
// saveWait for the database to come back, for a short halt is no reason to lose it.
type DatabaseOutage struct {
	MediaOnly bool // local database, no monitor to cancel requests
	media     atomic.Pointer[MediaGate]
	online    atomic.Pointer[databaseOnline]
	back      atomic.Pointer[databaseBack] // the end of the present outage, or of the last one
	kept      atomic.Int64                 // the saves that wait
}

type databaseBack struct {
	ch   chan struct{}
	once sync.Once
}

// saveWait is how long a save waits for a database that is out of reach. Its app has
// not given up by then.
const saveWait = 15 * time.Second

// savesKept is how many saves wait at a time. One above it is refused at once.
const savesKept = 256

// PlacesPath is where the servers of a cluster ask each other about their Live TV places
// while they can't reach the database. Such a question stores nothing and waits for none.
const PlacesPath = "/ether/api/cluster/places"

// Probe reports a question about this server itself: whether it lives, and whether a
// balancer may send it apps. It knows both without the database, and what plays goes on
// without it. An answer of the outage would have a balancer empty itself and a server
// restarted in the middle of its plays.
func Probe(r *http.Request) bool {
	return (r.Method == http.MethodGet || r.Method == http.MethodHead) &&
		(r.URL.Path == "/ether/api/ready" || r.URL.Path == "/ether/api/health")
}

// saves reports whether a request stores something. Plex's apps do that with GET, too.
func saves(r *http.Request) bool {
	if r.URL.Path == PlacesPath {
		return false
	}
	switch r.Method {
	case http.MethodGet:
		return repeatable(r) || r.URL.Path == "/:/scrobble" || r.URL.Path == "/:/unscrobble" || r.URL.Path == "/:/rate"
	case http.MethodHead, http.MethodOptions:
		return false
	}
	return true
}

// repeatBody is how large the body of a position may be to be kept and sent again. Those
// of all apps are far smaller.
const repeatBody = 64 << 10

// repeatable reports a save that may be done twice: the position of a play, and its end.
func repeatable(r *http.Request) bool {
	path := strings.ToLower(r.URL.Path)
	switch r.Method {
	case http.MethodGet: // Plex
		return path == "/:/timeline" || path == "/:/progress"
	case http.MethodPost:
		return r.ContentLength >= 0 && r.ContentLength <= repeatBody &&
			(strings.HasSuffix(path, "/sessions/playing/progress") || strings.HasSuffix(path, "/sessions/playing/stopped") || // Jellyfin, Emby
				strings.Contains(path, "/api/v2/playback/") && strings.HasSuffix(path, "/progress") || // Silo
				strings.Contains(path, "/sessions/") && strings.HasSuffix(path, "/observations")) // Vela
	}
	return false
}

// await keeps a save until the database is back, for saveWait at most, and reports
// whether it is.
func (d *DatabaseOutage) await(ctx context.Context, wait time.Duration) bool {
	if !d.Down() {
		return true
	}
	defer d.kept.Add(-1)
	if d.kept.Add(1) > savesKept {
		return false
	}
	limit := time.NewTimer(wait)
	defer limit.Stop()
	for d.Down() {
		back := d.back.Load()
		if back == nil {
			return false
		}
		select {
		case <-back.ch:
		case <-limit.C:
			return !d.Down()
		case <-ctx.Done():
			return false
		}
	}
	return true
}

type databaseOnline struct {
	context.Context
	cancel context.CancelFunc
}

func NewDatabaseOutage() *DatabaseOutage {
	d := &DatabaseOutage{}
	d.SetReachable(true)
	return d
}

// SetReachable is called by the single database monitor.
func (d *DatabaseOutage) SetReachable(reachable bool) {
	if reachable {
		if d.online.Load() == nil {
			ctx, cancel := context.WithCancel(context.Background())
			d.online.Store(&databaseOnline{Context: ctx, cancel: cancel})
			if back := d.back.Load(); back != nil {
				back.once.Do(func() { close(back.ch) })
			}
		}
	} else if d.online.Load() != nil {
		d.back.Store(&databaseBack{ch: make(chan struct{})}) // before anybody sees the outage
		d.online.Swap(nil).cancel()
	}
}

func (d *DatabaseOutage) Down() bool {
	return d != nil && d.online.Load() == nil
}

func (d *DatabaseOutage) Serve(next http.Handler, w http.ResponseWriter, r *http.Request) {
	if d == nil || Probe(r) {
		next.ServeHTTP(w, r)
		return
	}
	if g := d.media.Load(); g != nil && (*g)(next, w, r) {
		return
	}
	if d.MediaOnly {
		next.ServeHTTP(w, r)
		return
	}
	consoleAPI := strings.HasPrefix(r.URL.Path, "/ether/api/")
	save := saves(r)
	if save {
		d.await(r.Context(), saveWait)
	}
	again := repeatable(r)
	var body []byte
	if again && r.Method == http.MethodPost {
		var err error
		if body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, repeatBody)); err != nil {
			return // its app has gone
		}
	}
	for ; ; again = false {
		if body != nil {
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
		online := d.online.Load()
		if online == nil {
			writeDatabaseUnavailable(w, consoleAPI)
			return
		}
		ctx, cancel := context.WithCancel(r.Context())
		lost := cancel
		var waited atomic.Bool
		if save {
			lost = func() {
				if !d.await(ctx, saveWait) && ctx.Err() == nil {
					waited.Store(true)
					cancel()
				}
			}
		}
		stop := context.AfterFunc(online, lost)
		response := &databaseResponse{ResponseWriter: w, online: online, stop: stop, consoleAPI: consoleAPI, save: save, again: again}
		next.ServeHTTP(response, r.WithContext(ctx))
		stop()
		cancel()
		if !response.started && online.Err() != nil {
			response.WriteHeader(http.StatusServiceUnavailable) // it ended without a word
		}
		if response.repeat && r.Context().Err() == nil {
			// It can have waited saveWait until it was cancelled. It doesn't wait again then:
			// an answer takes saveWait at most, and what the handler takes.
			if !waited.Load() {
				d.await(r.Context(), saveWait)
			}
			continue
		}
		return
	}
}

func writeDatabaseUnavailable(w http.ResponseWriter, consoleAPI bool) {
	w.Header().Set("Retry-After", "2")
	w.Header().Set("Cache-Control", "no-store")
	if consoleAPI {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{
			"code": "starting", "message": databaseUnavailableMessage, "phase": string(PhaseWaitingDatabase),
		}})
		return
	}
	http.Error(w, databaseUnavailableMessage, http.StatusServiceUnavailable)
}

type databaseResponse struct {
	http.ResponseWriter
	online     *databaseOnline
	stop       func() bool
	started    bool
	rejected   bool
	consoleAPI bool
	save       bool
	again      bool // the request may be done once more
	repeat     bool // and is to be: the outage made it fail
}

func (w *databaseResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *databaseResponse) WriteHeader(code int) {
	if w.started {
		return
	}
	if code >= 100 && code < 200 && code != http.StatusSwitchingProtocols && w.online.Err() == nil {
		w.ResponseWriter.WriteHeader(code)
		return
	}
	w.started = true
	w.stop()
	if w.online.Err() != nil && !(w.save && code < http.StatusBadRequest) {
		w.rejected = true
		clear(w.Header())
		if w.repeat = w.again; w.repeat {
			return
		}
		writeDatabaseUnavailable(w.ResponseWriter, w.consoleAPI)
		return
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *databaseResponse) Write(p []byte) (int, error) {
	if !w.started {
		w.WriteHeader(http.StatusOK)
	}
	if w.rejected {
		return 0, context.Canceled
	}
	return w.ResponseWriter.Write(p)
}

func (w *databaseResponse) Flush() {
	_ = w.FlushError()
}

func (w *databaseResponse) FlushError() error {
	if !w.started {
		w.WriteHeader(http.StatusOK)
	}
	if w.rejected {
		return context.Canceled
	}
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *databaseResponse) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	w.stop()
	if w.online.Err() != nil {
		return nil, nil, context.Canceled
	}
	conn, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	w.started = err == nil
	return conn, rw, err
}
