package debrid

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// spareRig is a film that somebody watches, with its spare reads answered by
// the test.
type spareRig struct {
	*engineRig
	src    *httpSource
	answer http.HandlerFunc // of spare reads, nil: as the film's own reads
	host   string           // where spare reads go instead
	other  string           // another host of the service
	link   string           // of the film at the test's server, if it has another one
	spare  atomic.Int64
	viewer atomic.Int64
	play   func(w http.ResponseWriter, req *http.Request) (answered bool) // sees the film's own requests
}

func newSpareRig(t *testing.T, provider string, more ...string) *spareRig {
	t.Helper()
	h := newHarness(t, 64*testBlock, append([]string{provider}, more...)...)
	h.cacheEverywhere(testHash)
	r := &spareRig{engineRig: &engineRig{harness: h, inner: &fakeInner{}, rel: torrentRelease("rel-e")}}
	r.media.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Spare") != "" {
			r.spare.Add(1)
			if r.answer != nil {
				r.answer(w, req)
				return
			}
		} else {
			r.viewer.Add(1)
			if r.play != nil && r.play(w, req) {
				return
			}
		}
		r.media.serve(w, req)
	})
	cfg := r.svc.Config()
	cfg.ReadAheadChunks = -1
	if provider == config.DebridDebridge {
		cfg.Providers[0].BaseURL = "https://debridge.example"
	}
	r.svc.UpdateConfig(cfg)
	payload, err := r.svc.Acquire(t.Context(), r.rel)
	if err != nil {
		t.Fatal(err)
	}
	eng := newFixtureEngine(r.svc, EngineOptions{Inner: r.inner, Cache: newMemCache(), HedgeDelay: -1, BlockSize: testBlock, Logger: r.svc.log,
		WrapMediaTransport: func(next http.RoundTripper) http.RoundTripper {
			return roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if isSpareRead(req.Context()) {
					req = req.Clone(req.Context())
					req.Header.Set("Spare", "1")
				}
				if req.URL.Host == "debrider.app" { // its links have this host and form alone
					req = req.Clone(req.Context())
					req.URL, _ = url.Parse(r.link)
				}
				if isSpareRead(req.Context()) {
					req.URL.Host = cmp.Or(r.host, req.URL.Host)
				}
				return next.RoundTrip(req)
			})
		}})
	t.Cleanup(func() { eng.Close() })
	opened, err := eng.Open(t.Context(), r.rel.ID, payload)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { opened.Close() })
	r.eng, r.src = eng, opened.(*httpSource)
	if provider == config.DebridDebrider {
		r.link = r.src.f.pl.URL
		r.src.f.pl.URL = "https://debrider.app" + debriderPath + testHash + "/Movie.mp4"
	}
	return r
}

// rest waits until no read of the film is in work.
func (r *spareRig) rest(t *testing.T) {
	t.Helper()
	if !waitUntil(10*time.Second, func() bool {
		f := r.src.f
		f.bmu.Lock()
		runs := f.runCount
		f.bmu.Unlock()
		return runs == 0 && len(f.conns) == 0 && r.eng.mediaGate.idle() && r.eng.gate.idle()
	}) {
		t.Fatal("the film does not come to rest")
	}
}

func (g *hostGate) idle() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.busy) == 0
}

func (r *spareRig) watch(t *testing.T, block int64) {
	t.Helper()
	buf := make([]byte, 100)
	if _, err := r.src.ReadAtContext(core.WithPlaybackRead(t.Context(), core.PlaybackRead{PlayID: "play"}), buf, block*testBlock); err != nil {
		t.Fatalf("the film stops at block %d: %v", block, err)
	}
	if !bytes.Equal(buf, r.media.data[block*testBlock:block*testBlock+100]) {
		t.Fatalf("wrong bytes at block %d", block)
	}
}

// state is everything that the engine, the account and the film remember, but
// for what a spare read may leave: its own notes and counts.
func (r *spareRig) state(t *testing.T) string {
	t.Helper()
	p, _ := r.src.f.payload()
	e, f, account := r.eng, r.src.f, r.eng.svc.entryByID(p.Provider)
	for _, mu := range []*sync.Mutex{&f.bmu, &e.mu, &f.mu, &e.gate.mu, &e.mediaGate.mu, &e.limit.mu, &e.providerMedia.mu, &e.torBoxMedia.mu, &e.backoff.mu, &e.mediaPauseMu, &account.mu} {
		mu.Lock()
		defer mu.Unlock()
	}
	_ = r.src.SourceDelivery() // what a read of the film noted last under its own lock
	var out strings.Builder
	dump := dumper{out: &out, seen: map[uintptr]bool{}}
	dump.write("engine", reflect.ValueOf(e).Elem())
	dump.write("account", reflect.ValueOf(account).Elem())
	return out.String()
}

// dumper writes values as text, whatever package their types are from.
type dumper struct {
	out  *strings.Builder
	seen map[uintptr]bool
}

func (d dumper) write(name string, v reflect.Value) {
	switch v.Type() {
	case reflect.TypeFor[spareReads](), reflect.TypeFor[Service](), reflect.TypeFor[http.Client](), reflect.TypeFor[slog.Logger](), reflect.TypeFor[sync.WaitGroup](), reflect.TypeFor[memCache](), reflect.TypeFor[fakeProvider](), reflect.TypeFor[fakeInner]():
		return
	case reflect.TypeFor[sync.Mutex](), reflect.TypeFor[sync.RWMutex](), reflect.TypeFor[sync.Once]():
		return
	}
	if v.Type() == reflect.TypeFor[time.Time]() { // its fields but for the time zone
		if !v.Field(0).IsZero() || !v.Field(1).IsZero() {
			fmt.Fprintf(d.out, "%s: %d %d\n", name, v.Field(0).Uint(), v.Field(1).Int())
		}
		return
	}
	switch v.Kind() {
	case reflect.Func, reflect.Chan, reflect.UnsafePointer:
		if v.Kind() == reflect.Chan && v.Len() != 0 {
			fmt.Fprintf(d.out, "%s holds %d\n", name, v.Len())
		}
	case reflect.Pointer:
		if v.IsNil() || d.seen[v.Pointer()] {
			return
		}
		d.seen[v.Pointer()] = true
		d.write(name, v.Elem())
	case reflect.Interface:
		if !v.IsNil() && !v.Elem().Type().Implements(reflect.TypeFor[context.Context]()) {
			d.write(name, v.Elem())
		}
	case reflect.Struct:
		for i := range v.NumField() {
			d.write(name+"."+v.Type().Field(i).Name, v.Field(i))
		}
	case reflect.Map:
		var lines []string
		for it := v.MapRange(); it.Next(); {
			var key, one strings.Builder
			dumper{&key, map[uintptr]bool{}}.write("", it.Key())
			dumper{&one, d.seen}.write(name+"["+strings.TrimSpace(key.String())+"]", it.Value())
			if one.Len() == 0 {
				fmt.Fprintf(&one, "%s[%s]\n", name, strings.TrimSpace(key.String()))
			}
			lines = append(lines, one.String())
		}
		slices.Sort(lines)
		d.out.WriteString(strings.Join(lines, ""))
	case reflect.Slice, reflect.Array:
		if v.Kind() == reflect.Slice && v.Type().Elem().Kind() == reflect.Uint8 {
			fmt.Fprintf(d.out, "%s: %d bytes\n", name, v.Len())
			return
		}
		for i := range v.Len() {
			d.write(fmt.Sprintf("%s[%d]", name, i), v.Index(i))
		}
	default:
		if !v.IsZero() {
			fmt.Fprintf(d.out, "%s: %v\n", name, v)
		}
	}
}

// without drops what a spare read is allowed to leave in the state.
func without(state string, names ...string) string {
	return strings.Join(slices.DeleteFunc(strings.Split(state, "\n"), func(line string) bool {
		return slices.ContainsFunc(names, func(name string) bool { return strings.Contains(line, name) })
	}), "\n")
}

func answerWith(status int, body string, header ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "video/x-matroska")
		for i := 0; i < len(header); i += 2 {
			w.Header().Set(header[i], header[i+1])
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

// answerFirst sends the first bytes of the range and then goes on with next.
func answerFirst(next func(http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		var start, end int64
		_, _ = fmt.Sscanf(req.Header.Get("Range"), "bytes=%d-%d", &start, &end)
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, 64*testBlock))
		w.Header().Set("Content-Length", fmt.Sprint(end-start+1))
		w.Header().Set("Content-Type", "video/x-matroska")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = io.WriteString(w, "xxxx")
		w.(http.Flusher).Flush()
		next(w, req)
	}
}

func abort(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }

func reset(w http.ResponseWriter, _ *http.Request) {
	conn, _, err := w.(http.Hijacker).Hijack()
	if err == nil {
		_ = conn.(*net.TCPConn).SetLinger(0)
		conn.Close()
	}
}

// Whatever a service answers to a spare read, and whatever happens to its
// connection, the film beside it goes on as if nothing had been asked.
func TestSpareReadChangesNothingForThePlay(t *testing.T) {
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	nobody := closed.Addr().String()
	closed.Close()
	for _, provider := range []string{config.DebridRealDebrid, config.DebridTorBox, config.DebridTorrin, config.DebridAllDebrid, config.DebridPremiumize,
		config.DebridDebridLink, config.DebridOffcloud, config.DebridDebridge, config.DebridEasyDebrid, config.DebridDebrider} {
		for _, c := range []struct {
			name   string
			answer http.HandlerFunc
			host   string
			pause  time.Duration // for spare reads
		}{
			{name: "served"},
			{name: "too many requests", answer: answerWith(429, ""), pause: sparePause},
			{name: "too many requests, with a short time", answer: answerWith(429, "", "Retry-After", "1"), pause: sparePause},
			{name: "too many requests, with a time", answer: answerWith(429, "", "Retry-After", "3600"), pause: time.Hour},
			{name: "unavailable", answer: answerWith(503, "busy"), pause: sparePause},
			{name: "unavailable, with a time", answer: answerWith(503, "", "Retry-After", "3600"), pause: time.Hour},
			{name: "server error", answer: answerWith(500, ""), pause: spareRetry},
			{name: "nothing", answer: answerWith(204, ""), pause: spareRetry},
			{name: "forbidden", answer: answerWith(403, "no"), pause: spareRetry},
			{name: "not found", answer: answerWith(404, ""), pause: spareRetry},
			{name: "a page", answer: answerWith(200, "<html>", "Content-Type", "text/html"), pause: spareRetry},
			{name: "another range", answer: answerWith(206, strings.Repeat("x", testBlock), "Content-Range", fmt.Sprintf("bytes 0-%d/%d", testBlock-1, 64*testBlock)), pause: spareRetry},
			{name: "cut off", answer: answerFirst(abort), pause: spareRetry},
			{name: "a time beside another answer", answer: answerWith(403, "", "Retry-After", "600"), pause: 10 * time.Minute},
			{name: "connection reset", answer: reset, pause: spareRetry},
			{name: "connection refused", host: nobody, pause: spareRetry},
		} {
			t.Run(provider+"/"+c.name, func(t *testing.T) {
				t.Parallel()
				r := newSpareRig(t, provider)
				now := time.Now()
				r.eng.now = func() time.Time { return now }
				r.watch(t, 1)
				r.rest(t)
				link, _ := r.src.f.payload()
				account := r.provs[link.Provider]
				r.answer, r.host = c.answer, c.host
				stats := r.eng.Stats()
				before, calls, conns := r.state(t), account.callCount("link"), r.media.conns.Load()
				buf := make([]byte, testBlock)
				err := r.src.ReadSpareContext(t.Context(), buf, 40*testBlock)
				if (err == nil) != (c.pause == 0) || errors.Is(err, core.ErrNotAvailable) || errors.Is(err, context.Canceled) {
					t.Fatalf("spare read: %v", err)
				}
				if err == nil && !bytes.Equal(buf, r.media.data[40*testBlock:41*testBlock]) {
					t.Fatal("wrong bytes")
				}
				sent := int64(1)
				if c.host != "" {
					sent = 0
				}
				if n := r.spare.Load(); n != sent {
					t.Errorf("%d requests, want %d", n, sent)
				}
				after := r.state(t)
				if provider == config.DebridTorBox && c.host == "" {
					if n := r.eng.torBoxMedia.lately("127.0.0.1"); n != 2 {
						t.Errorf("TorBox counts %d requests, want one of the film and this one", n)
					}
				}
				mine := []string{fmt.Sprintf("rangeTraffic[%d]", fetchSpare), ".sent[", ".stats.bytes", ".stats.providerBytes"}
				got := map[string]int64{"served": testBlock, "cut off": 4}[c.name]
				if n, m := r.eng.Stats().BytesFetched-stats.BytesFetched, r.eng.Stats().ProviderBytes[link.Provider]-stats.ProviderBytes[link.Provider]; n != got || m != got {
					t.Errorf("%d bytes counted and %d for the account, want %d", n, m, got)
				}
				if was, is := without(before, mine...), without(after, mine...); was != is {
					t.Errorf("changed:\n%s", difference(was, is))
				}
				if n := account.callCount("link"); n != calls {
					t.Errorf("%d new links", n-calls)
				}
				r.watch(t, 30)
				if n := r.viewer.Load(); n != 2 {
					t.Errorf("%d requests for the film, want 2", n)
				}
				if n := r.media.conns.Load() - conns; n != sent {
					t.Errorf("%d new connections, want %d: the film goes on with its own", n, sent)
				}
				// Spare reads keep away for a while.
				key := r.eng.mediaRoute(link.Provider).key
				want := c.pause
				if provider == config.DebridTorBox && c.name == "too many requests" {
					want = torBoxHostCooldown // it names no end, and this is the longest one seen
				}
				if left := max(0, r.eng.spare.pauses[key].until.Sub(now)); left != want {
					t.Errorf("spare reads pause for %v, want %v", left, want)
				}
				if want > 0 {
					if err := r.src.ReadSpareContext(t.Context(), buf, 50*testBlock); !errors.Is(err, core.ErrNotAvailable) || r.spare.Load() != sent {
						t.Errorf("asks again in the pause: %v", err)
					}
				}
			})
		}
	}
}

// difference lists the lines that only one of two states has.
func difference(a, b string) string {
	x, y := strings.Split(a, "\n"), strings.Split(b, "\n")
	var out []string
	for _, line := range x {
		if !slices.Contains(y, line) {
			out = append(out, "- "+line)
		}
	}
	for _, line := range y {
		if !slices.Contains(x, line) {
			out = append(out, "+ "+line)
		}
	}
	return strings.Join(out, "\n")
}

func (r *spareRig) ready() bool {
	now, ever := r.src.SpareReady()
	return now && ever
}

// Nothing is sent while anything speaks against it.
func TestSpareReadStaysAway(t *testing.T) {
	// Nor does what other services are asked for keep one away.
	free := newSpareRig(t, "torbox")
	free.eng.mediaGate.busy[mediaBudget] = defaultConnections
	if !free.ready() || free.src.ReadSpareContext(t.Context(), make([]byte, 100), 0) != nil {
		t.Error("requests to other services are in its way")
	}
	free.eng.mediaGate.busy[mediaBudget] = 0
	for name, trouble := range map[string]func(r *spareRig, p Payload){
		"a pause of the file": func(r *spareRig, p Payload) {
			f := r.src.f
			f.mediaPauseKey, f.mediaPause = mediaPauseKey(p.Provider, p.URL), mediaPause{until: r.eng.now().Add(time.Minute)}
		},
		"a pause of the service": func(r *spareRig, p Payload) {
			r.src.f.mediaHealthyKey = mediaPauseKey(p.Provider, p.URL) // the play itself may go on
			_ = r.eng.pauseMedia(p.Provider, "", 503, time.Minute)
		},
		"a pause of background work": func(r *spareRig, p Payload) { _ = r.eng.pauseBackgroundMedia(p.Provider, p.URL, 503, time.Minute) },
		"a pause of the account": func(r *spareRig, p Payload) {
			account := r.eng.svc.entryByID(p.Provider)
			account.mu.Lock()
			account.until = r.eng.now().Add(time.Minute)
			account.mu.Unlock()
		},
		"a failed connection": func(r *spareRig, p Payload) { r.eng.backoff.failure(urlHost(p.URL), time.Now()) },
		"fewer connections":   func(r *spareRig, p Payload) { r.eng.reduceHostCap(p.URL) },
		"an expired link":     func(r *spareRig, p Payload) { r.src.f.markLinkExpired(r.src.f.gen) },
		"a direct link":       func(r *spareRig, p Payload) { r.src.f.pl.Kind = KindHTTP },
		"a pause of the TorBox host": func(r *spareRig, p Payload) {
			u, _ := url.Parse(p.URL)
			r.eng.torBoxMedia.hosts = map[string]*torBoxMediaHost{torBoxMediaHostKey(u): {pausedUntil: r.eng.now().Add(time.Minute), changed: make(chan struct{})}}
		},
		"many requests to TorBox": func(r *spareRig, p Payload) {
			u, _ := url.Parse(p.URL)
			h := &torBoxMediaHost{changed: make(chan struct{})}
			for range spareTorBoxRequests {
				h.noteSent(&http.Request{}, time.Now())
			}
			r.eng.torBoxMedia.hosts = map[string]*torBoxMediaHost{torBoxMediaHostKey(u): h}
		},
		"a refusal a moment ago": func(r *spareRig, p Payload) {
			r.eng.providerMedia.states[config.DebridTorBox].paceUntil = time.Now().Add(time.Minute)
		},
		"a refusal that a play has yet to try again": func(r *spareRig, p Payload) {
			r.eng.providerMedia.states[config.DebridTorBox].retryAt = r.eng.now().Add(-time.Minute)
		},
		"a compressed archive": func(r *spareRig, p Payload) { r.src.f.pl.Zip = &ZipMember{Method: 8} },
		"three connections to the host": func(r *spareRig, p Payload) {
			r.eng.limit.open[dialAddr(p.URL)] = 3
		},
		"seven connections to the service": func(r *spareRig, p Payload) {
			r.eng.providerMedia.states[config.DebridTorBox].open = providerConnections - 1
		},
		"seven requests to the service": func(r *spareRig, p Payload) {
			r.eng.providerMedia.states[config.DebridTorBox].requests = providerConnections - spareRoom
		},
		"two requests to the host": func(r *spareRig, p Payload) { r.eng.gate.busy[dialAddr(p.URL)] = 2 },
		"another one in work":      func(r *spareRig, p Payload) { r.eng.spare.begin(func() {}) },
		"the end of the server":    func(r *spareRig, p Payload) { r.eng.Close() },
		"the end of the film":      func(r *spareRig, p Payload) { r.src.Close() },
		"other servers that play": func(r *spareRig, p Payload) {
			r.eng.svc.clusterMu.Lock()
			defer r.eng.svc.clusterMu.Unlock()
			r.eng.svc.node = clusterbus.NewHub().Node("a")
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newSpareRig(t, "torbox")
			r.watch(t, 1)
			r.rest(t)
			p, _ := r.src.f.payload()
			if !r.ready() {
				t.Fatal("not ready without any trouble")
			}
			trouble(r, p)
			never := name == "a direct link" || name == "a compressed archive" || name == "other servers that play"
			if now, ever := r.src.SpareReady(); now || ever == never {
				t.Errorf("says it is ready: %v now, %v ever", now, ever)
			}
			if err := r.src.ReadSpareContext(t.Context(), make([]byte, 100), 40*testBlock); !errors.Is(err, core.ErrNotAvailable) || r.spare.Load() != 0 {
				t.Errorf("%v after %d requests", err, r.spare.Load())
			}
		})
	}
}

// What happened long ago speaks against nothing.
func TestSpareReadForgetsATroubledHost(t *testing.T) {
	r := newSpareRig(t, config.DebridRealDebrid)
	p, _ := r.src.f.payload()
	r.eng.backoff.failure(urlHost(p.URL), time.Now())
	r.eng.backoff.now = func() time.Time { return time.Now().Add(hostDownTTL) }
	if !r.ready() {
		t.Error("one failure ends spare reads for good")
	}
}

// begin starts a spare read that goes on until something ends it.
func (r *spareRig) begin(t *testing.T) (done chan error) {
	started := make(chan struct{})
	r.answer = answerFirst(func(_ http.ResponseWriter, req *http.Request) {
		close(started)
		<-req.Context().Done()
	})
	done = make(chan error, 1)
	go func() {
		done <- r.src.ReadSpareContext(context.WithoutCancel(t.Context()), make([]byte, 100), 40*testBlock)
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("the spare read ends before anything ends it: %v", err)
	}
	return done
}

func (l *spareLease) ended() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.over
}

// gone reports that nothing is left of the spare read, neither its connection
// nor its place.
func (r *spareRig) gone() bool {
	l := r.eng.spare.active.Load()
	return l == nil || l.ended()
}

func (r *spareRig) ended(t *testing.T, done chan error) {
	t.Helper()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("spare read: %v", err)
	}
	p, _ := r.src.f.payload()
	if r.eng.spare.paused(r.eng.mediaRoute(p.Provider).key, r.eng.now()) {
		t.Error("giving way counts as a failure")
	}
}

func watchedRig(t *testing.T, provider string) (r *spareRig, addr string) {
	r = newSpareRig(t, provider)
	r.watch(t, 1)
	r.rest(t)
	p, _ := r.src.f.payload()
	return r, dialAddr(p.URL)
}

// neverWaits fails the test when somebody waits for its end, or for anything
// else beside that.
type neverWaits struct {
	context.Context
	t *testing.T
}

func (c neverWaits) Done() <-chan struct{} {
	c.t.Error("it waits")
	return c.Context.Done()
}

// A dial ends the read in work before it goes on itself, so a play can have all
// connections of the host at once and waits for none.
func TestSpareReadLeavesEveryConnection(t *testing.T) {
	r, addr := watchedRig(t, config.DebridRealDebrid)
	done := r.begin(t)
	if n := r.open(addr); n != 2 {
		t.Fatalf("%d connections counted, want the film's and this one", n)
	}
	mine := []string{"limit.open", "limit.nextDial", "states[: realdebrid].open", "rangeTraffic", ".stats.bytes", ".stats.providerBytes"}
	before := without(r.state(t), mine...)
	var releases []func()
	for n := range 3 {
		release, err := r.eng.gate.acquire(neverWaits{t.Context(), t}, addr, func() bool { return true })
		if err != nil {
			t.Fatal(err)
		}
		if err := r.eng.limit.acquire(context.WithValue(neverWaits{t.Context(), t}, fetchModeKey{}, fetchUrgent), addr); err != nil {
			t.Fatal(err)
		}
		if open := r.open(addr); open != 2+n {
			t.Fatalf("%d connections after dial %d", open, n+1)
		}
		releases = append(releases, release, func() { r.eng.limit.release(addr) })
	}
	r.ended(t, done)
	for _, release := range releases {
		release()
	}
	if after := without(r.state(t), mine...); after != before {
		t.Errorf("changed:\n%s", difference(before, after))
	}
}

// When a request of a play is on its way, whatever it is for, nothing of a
// spare read is left.
func TestSpareReadGivesWay(t *testing.T) {
	film := func(t *testing.T, r *spareRig) { r.watch(t, 20) }
	for name, c := range map[string]struct {
		play func(t *testing.T, r *spareRig)
		// first answers the first request of the play. The spare read is there
		// from then on, or from before the play if there is no first.
		first func(r *spareRig, w http.ResponseWriter, req *http.Request)
	}{
		"a read of the film": {play: film},
		"a look at another host of the service": {play: func(t *testing.T, r *spareRig) {
			p, _ := r.src.f.payload()
			if got := r.eng.probeLink(t.Context(), p.URL, 0, 64*testBlock); got != probeApproved {
				t.Errorf("the look says %v", got)
			}
		}},
		"an archive": {play: func(t *testing.T, r *spareRig) {
			p, _ := r.src.f.payload()
			client := providerMediaClient(r.eng.torBoxMedia.client(r.eng.hc, r.eng.now, false, nil), "key", "")
			if _, err := newHTTPZipReaderAt(t.Context(), client, p.URL, 64*testBlock); err != nil {
				t.Error(err)
			}
		}},
		"a hop to another host": {play: film, first: func(r *spareRig, w http.ResponseWriter, req *http.Request) {
			http.Redirect(w, req, r.other+req.URL.RequestURI(), http.StatusFound)
		}},
		"a second try":  {play: film, first: func(_ *spareRig, w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }},
		"a second read": {play: film, first: func(_ *spareRig, w http.ResponseWriter, req *http.Request) { answerFirst(abort)(w, req) }},
		"a hedge":       {play: film, first: func(_ *spareRig, w http.ResponseWriter, req *http.Request) { reset(w, req) }},
	} {
		t.Run(name, func(t *testing.T) {
			r, _ := watchedRig(t, config.DebridRealDebrid)
			if name == "a hedge" {
				r.eng.delay = time.Hour // so it follows on the failure of the first
			}
			other := httptest.NewServer(r.media.Config.Handler)
			defer other.Close()
			r.other = other.URL
			var done chan error
			var lease *spareLease
			requests, begins := 0, 1
			if c.first == nil {
				begins = 0
				done = r.begin(t)
			}
			var mu sync.Mutex
			r.play = func(w http.ResponseWriter, req *http.Request) bool {
				mu.Lock()
				requests++
				n := requests
				if n == begins {
					lease = r.eng.spare.begin(func() {})
				}
				mu.Unlock()
				if n == begins {
					c.first(r, w, req)
					return true
				}
				if !r.gone() {
					t.Error("a spare read is still in work")
				}
				if there := "http://"+req.Host == r.other; there != (name == "a hop to another host") {
					t.Errorf("the request goes to %s", req.Host)
				}
				return false
			}
			c.play(t, r)
			mu.Lock()
			defer mu.Unlock()
			if requests != 1+begins {
				t.Errorf("%d requests of the play", requests)
			}
			if done != nil {
				r.ended(t, done)
			} else if lease == nil || !lease.ended() {
				t.Error("the spare read goes on")
			}
		})
	}
	for name, c := range map[string]func(t *testing.T, r *spareRig, addr string){
		"a pause": func(_ *testing.T, r *spareRig, _ string) {
			p, _ := r.src.f.payload()
			_ = r.eng.pauseMedia(p.Provider, "", 503, time.Minute)
		},
		"the end of the film": func(_ *testing.T, r *spareRig, _ string) { r.src.Close() },
		"the end of the server": func(t *testing.T, r *spareRig, addr string) {
			r.eng.Close()
			if n := r.open(addr); n > 1 || !r.gone() {
				t.Errorf("%d connections after the end", n)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, addr := watchedRig(t, config.DebridRealDebrid)
			done := r.begin(t)
			c(t, r, addr)
			r.ended(t, done)
		})
	}
	t.Run("its caller", func(t *testing.T) {
		r, _ := watchedRig(t, config.DebridRealDebrid)
		ctx, cancel := context.WithCancel(t.Context())
		r.answer = answerFirst(func(_ http.ResponseWriter, req *http.Request) {
			cancel()
			<-req.Context().Done()
		})
		done := make(chan error, 1)
		done <- r.src.ReadSpareContext(ctx, make([]byte, 100), 40*testBlock)
		r.ended(t, done)
	})
}

// Every client that the engine sends requests with ends a spare read, whoever
// adds one.
func TestEveryTransportEndsASpareRead(t *testing.T) {
	r := newSpareRig(t, config.DebridTorBox)
	r.eng.svc.direct.init()
	found := 0
	seen := map[uintptr]bool{}
	var look func(name string, v reflect.Value)
	look = func(name string, v reflect.Value) {
		if v.Type() == reflect.TypeFor[spareReads]() {
			return
		}
		if v.Type() == reflect.TypeFor[http.Client]() {
			found++
			if got := v.FieldByName("Transport").Elem(); !got.IsValid() || got.Type() != reflect.TypeFor[playTransport]() {
				t.Errorf("%s has another transport", name)
			}
			return
		}
		if v.Type() == reflect.TypeFor[http.Transport]() {
			t.Errorf("%s is a transport of its own", name)
			return
		}
		switch v.Kind() {
		case reflect.Pointer:
			if !v.IsNil() && !seen[v.Pointer()] {
				seen[v.Pointer()] = true
				look(name, v.Elem())
			}
		case reflect.Interface:
			if !v.IsNil() {
				look(name, v.Elem())
			}
		case reflect.Struct:
			if v.Type().PkgPath() != reflect.TypeFor[Engine]().PkgPath() || v.Type() == reflect.TypeFor[Service]() || v.Type() == reflect.TypeFor[remoteFile]() {
				return
			}
			for i := range v.NumField() {
				look(name+"."+v.Type().Field(i).Name, v.Field(i))
			}
		case reflect.Slice, reflect.Array:
			for i := range v.Len() {
				look(name, v.Index(i))
			}
		case reflect.Map:
			for it := v.MapRange(); it.Next(); {
				look(name, it.Value())
			}
		}
	}
	look("engine", reflect.ValueOf(r.eng).Elem())
	look("direct", reflect.ValueOf(&r.eng.svc.direct).Elem())
	if found != 7 {
		t.Errorf("%d clients, want four of the engine and three for direct links", found)
	}
	// Those for direct links belong to the service and know the engine later.
	lease := r.eng.spare.begin(func() {})
	req, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1/", nil)
	_, _ = r.eng.svc.direct.primary.Transport.RoundTrip(req)
	if !lease.ended() {
		t.Error("a direct link does not end a spare read")
	}
}

// A connection that comes late, after the read has given way, is neither opened
// nor counted, and one that is being opened is not counted any more.
func TestSpareReadIsNotCountedAfterItGaveWay(t *testing.T) {
	const addr = "host.example:443"
	r := newSpareRig(t, config.DebridRealDebrid)
	dial := func(l *spareLease, next dialFunc) error {
		ctx := context.WithValue(t.Context(), spareReadKey{}, l)
		conn, err := r.eng.dialSpare(next)(ctx, "tcp", addr)
		if err == nil {
			conn.Close()
		}
		return err
	}
	l := r.eng.spare.begin(func() {})
	if err := dial(l, func(ctx context.Context, _, _ string) (net.Conn, error) {
		if n := r.open(addr); n != 1 {
			t.Errorf("%d connections counted while it is opened", n)
		}
		r.eng.spare.giveWay()
		if n := r.open(addr); n != 0 || ctx.Err() == nil {
			t.Errorf("%d connections counted after it gave way, dial goes on: %v", n, ctx.Err() == nil)
		}
		ours, theirs := net.Pipe()
		theirs.Close()
		return ours, nil
	}); err == nil {
		t.Error("the connection is used")
	}
	if err := dial(l, func(context.Context, string, string) (net.Conn, error) {
		t.Error("a late dial goes out")
		return nil, errors.New("no")
	}); err == nil || r.open(addr) != 0 {
		t.Errorf("late dial: %v, %d connections", err, r.open(addr))
	}
	r.eng.spare.finish(l)
}

func (r *spareRig) open(addr string) int {
	r.eng.limit.mu.Lock()
	defer r.eng.limit.mu.Unlock()
	return r.eng.limit.open[addr]
}

// closing tells when a connection closes.
type closing struct {
	net.Conn
	closed atomic.Bool
}

func (c *closing) Close() error { c.closed.Store(true); return c.Conn.Close() }

// The transport closes a connection some time after its request has ended. The
// play that a spare read gives way to must not meet it at the host.
func TestSpareReadClosesItsConnectionAtOnce(t *testing.T) {
	r := newSpareRig(t, config.DebridRealDebrid)
	l := r.eng.spare.begin(func() {})
	defer r.eng.spare.finish(l)
	ours, theirs := net.Pipe()
	defer theirs.Close()
	conn := &closing{Conn: ours}
	if _, err := r.eng.dialSpare(func(context.Context, string, string) (net.Conn, error) { return conn, nil })(context.WithValue(t.Context(), spareReadKey{}, l), "tcp", "host.example:443"); err != nil {
		t.Fatal(err)
	}
	if r.eng.spare.giveWay(); !conn.closed.Load() {
		t.Error("still open")
	}
}

// The film's host may send a read on to another one. A spare read goes there
// only if nothing speaks against that one either.
func TestSpareReadFollowsNoRedirectToATroubledHost(t *testing.T) {
	for _, troubled := range []bool{false, true} {
		r := newSpareRig(t, config.DebridTorBox)
		p, _ := r.src.f.payload()
		var there atomic.Int64
		other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			there.Add(1)
			answerWith(206, strings.Repeat("x", 100), "Content-Range", fmt.Sprintf("bytes %d-%d/%d", 40*testBlock, 40*testBlock+99, 64*testBlock))(w, req)
		}))
		defer other.Close()
		host := urlHost(other.URL)
		r.answer = answerWith(302, "", "Location", other.URL+"/film")
		if troubled {
			r.eng.backoff.failure(host, time.Now())
		}
		err := r.src.ReadSpareContext(t.Context(), make([]byte, 100), 40*testBlock)
		if troubled && (err == nil || errors.Is(err, context.Canceled)) || !troubled && err != nil || there.Load() == 1 == troubled {
			t.Errorf("troubled %v: %v, %d requests there", troubled, err, there.Load())
		}
		if got := r.eng.spare.paused(r.eng.mediaRoute(p.Provider).key, r.eng.now()); got != troubled {
			t.Errorf("troubled %v: spare reads pause %v", troubled, got)
		}
	}
}

// TorBox counts all requests of a minute. Plays wait for their gap after as many
// of their own as without spare reads, and spare reads stay away when there are
// many of any kind.
func TestSpareReadsInTorBoxMinute(t *testing.T) {
	const host = "nexus-001.wnam.tb-cdn.io"
	for _, c := range []struct {
		plays, spare int
		gap          bool // before the next request of a play
		begins       bool // a spare read
	}{
		{0, 0, false, true}, {29, 0, false, true}, {30, 0, false, true}, {31, 0, true, true}, {119, 0, true, true}, {120, 0, true, false},
		{0, 12, false, true}, {29, 12, false, true}, {30, 12, false, true}, {31, 12, true, true}, {107, 12, true, true}, {108, 12, true, false}, {119, 12, true, false}, {120, 12, true, false},
	} {
		t.Run(fmt.Sprintf("%d and %d spare", c.plays, c.spare), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				limit := newConnCap(4)
				e := &Engine{limit: limit, gate: newHostGate(limit), providerMedia: newProviderMediaBudget(), now: time.Now}
				play, _ := http.NewRequest(http.MethodGet, "https://"+host+"/film", nil)
				spare := play.WithContext(context.WithValue(t.Context(), spareReadKey{}, &spareLease{}))
				ask := func() time.Duration {
					began := time.Now()
					if _, err := e.torBoxMedia.admit(play, host, "", time.Now); err != nil {
						t.Fatal(err)
					}
					return time.Since(began)
				}
				for range c.spare {
					e.torBoxMedia.noteSpare(host, spare)
				}
				for range c.plays {
					ask()
				}
				if n := e.torBoxMedia.lately(host); n != c.plays+c.spare {
					t.Fatalf("%d requests in the minute", n)
				}
				if got := e.spareRoomAt("", "https://"+host+"/film"); got != c.begins {
					t.Errorf("a spare read begins: %v, want %v", got, c.begins)
				}
				want := time.Duration(0)
				if c.gap {
					want = torBoxRequestGap
				}
				if got := ask(); got != want {
					t.Errorf("the next request of a play waits %v, want %v", got, want)
				}
				time.Sleep(torBoxRequestWindow)
				if !e.spareRoomAt("", "https://"+host+"/film") || ask() != 0 {
					t.Error("not forgotten after a minute")
				}
			})
		})
	}
}

func TestSpareReadPauses(t *testing.T) {
	const no = 7 * time.Minute
	var r spareReads
	now := time.Unix(1000, 0)
	for i, c := range []struct {
		served bool
		no     time.Duration
		want   time.Duration
	}{
		{want: spareRetry}, {want: 2 * spareRetry}, {want: 4 * spareRetry}, {want: 8 * spareRetry}, {want: sparePause}, {want: sparePause},
		{no: no, want: no}, {want: sparePause},
		{served: true}, {want: spareRetry},
		{served: true}, {no: no, want: no}, {want: spareRetry},
	} {
		if c.served {
			r.served("a")
		} else {
			r.failed("a", now, c.no)
		}
		if c.want > 0 && !r.paused("a", now.Add(c.want-1)) || r.paused("a", now.Add(c.want)) || r.paused("b", now) {
			t.Errorf("%d: until %v, want %v", i, r.pauses["a"].until.Sub(now), c.want)
		}
		now = now.Add(c.want)
	}
}

// One good read makes up for those that failed before.
func TestSpareReadAfterFailures(t *testing.T) {
	r := newSpareRig(t, config.DebridRealDebrid)
	now := time.Now()
	r.eng.now = func() time.Time { return now }
	p, _ := r.src.f.payload()
	for i, want := range []time.Duration{spareRetry, 2 * spareRetry, 0, spareRetry} {
		if r.answer = answerWith(500, ""); want == 0 {
			r.answer = nil
		}
		err := r.src.ReadSpareContext(t.Context(), make([]byte, 100), 40*testBlock)
		until := now.Add(want)
		if key := r.eng.mediaRoute(p.Provider).key; (err == nil) != (want == 0) || r.eng.spare.paused(key, until) || want > 0 && !r.eng.spare.paused(key, until.Add(-1)) {
			t.Errorf("%d: %v, a pause until %v, want %v", i, err, r.eng.spare.pauses[key].until.Sub(now), want)
		}
		now = until
	}
}

// All accounts of a service come from this server's one address.
func TestSpareService(t *testing.T) {
	r := newSpareRig(t, config.DebridRealDebrid, config.DebridRealDebrid, config.DebridTorBox)
	want := r.src.SpareService()
	for id, same := range map[string]bool{config.DebridRealDebrid + "-1": true, config.DebridTorBox + "-2": false} {
		r.src.f.mu.Lock()
		r.src.f.pl.Provider = id
		r.src.f.mu.Unlock()
		if got := r.src.SpareService(); want == "" || (got == want) != same {
			t.Errorf("%s: %q beside %q", id, got, want)
		}
	}
}

// The host never sees its last connection opened by a spare read, and plays
// keep two places beside it. An idle connection is a place that a play has.
func TestSpareReadRoom(t *testing.T) {
	const addr = "host.example:443"
	for limit, room := range map[int][][2]int{ // {busy, idle} that leave room
		1: {},
		2: {},
		4: {{0, 0}, {0, 1}, {0, 2}, {1, 0}, {1, 1}},
		8: {{0, 0}, {0, 1}, {0, 2}, {0, 3}, {0, 4}, {0, 5}, {0, 6}, {1, 0}, {1, 1}, {1, 2}, {1, 3}, {1, 4}, {1, 5}, {2, 0}, {2, 1}, {2, 2}, {2, 3}, {2, 4},
			{3, 0}, {3, 1}, {3, 2}, {3, 3}, {4, 0}, {4, 1}, {4, 2}, {5, 0}, {5, 1}},
	} {
		for busy := range limit + 1 {
			for idle := range limit + 1 - busy {
				c := newConnCap(limit)
				e := &Engine{limit: c, gate: newHostGate(c), providerMedia: newProviderMediaBudget(), now: time.Now}
				if busy+idle > 0 {
					c.open[addr], e.gate.busy[addr] = busy+idle, busy
				}
				release, ok := e.spareSlot(addr, mediaRoute{}, true)
				if want := slices.Contains(room, [2]int{busy, idle}); ok != want {
					t.Errorf("limit %d, %d busy and %d idle: %v, want %v", limit, busy, idle, ok, want)
				}
				if !ok {
					continue
				}
				if c.open[addr] != busy+idle+1 || c.open[addr] >= limit {
					t.Errorf("limit %d: %d connections of %d busy and %d idle", limit, c.open[addr], busy, idle)
				}
				release()
				release() // once more changes nothing
				if c.open[addr] != busy+idle {
					t.Errorf("%d connections stay counted", c.open[addr])
				}
			}
		}
	}
}
