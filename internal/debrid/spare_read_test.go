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
	"time"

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
	link   string           // of the film at the test's server, if it has another one
	spare  atomic.Int64
	viewer atomic.Int64
}

func newSpareRig(t *testing.T, provider string) *spareRig {
	t.Helper()
	h := newHarness(t, 64*testBlock, provider)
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
	if !waitUntil(10*time.Second, func() bool { return len(r.src.f.conns) == 0 && r.eng.mediaGate.idle() && r.eng.gate.idle() }) {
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
	for _, mu := range []*sync.Mutex{&e.mu, &f.mu, &e.gate.mu, &e.mediaGate.mu, &e.limit.mu, &e.providerMedia.mu, &e.torBoxMedia.mu, &e.backoff.mu, &e.mediaPauseMu, &account.mu} {
		mu.Lock()
		defer mu.Unlock()
	}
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
			{name: "too many requests, with a time", answer: answerWith(429, "", "Retry-After", "3600"), pause: time.Hour},
			{name: "unavailable", answer: answerWith(503, "busy"), pause: sparePause},
			{name: "unavailable, with a time", answer: answerWith(503, "", "Retry-After", "3600"), pause: time.Hour},
			{name: "server error", answer: answerWith(500, ""), pause: sparePause},
			{name: "nothing", answer: answerWith(204, ""), pause: sparePause},
			{name: "forbidden", answer: answerWith(403, "no"), pause: sparePause},
			{name: "not found", answer: answerWith(404, ""), pause: sparePause},
			{name: "a page", answer: answerWith(200, "<html>", "Content-Type", "text/html"), pause: sparePause},
			{name: "another range", answer: answerWith(206, strings.Repeat("x", testBlock), "Content-Range", fmt.Sprintf("bytes 0-%d/%d", testBlock-1, 64*testBlock)), pause: sparePause},
			{name: "cut off", answer: answerFirst(abort), pause: sparePause},
			{name: "connection reset", answer: reset, pause: sparePause},
			{name: "connection refused", host: nobody, pause: sparePause},
		} {
			t.Run(provider+"/"+c.name, func(t *testing.T) {
				t.Parallel()
				r := newSpareRig(t, provider)
				r.watch(t, 1)
				r.rest(t)
				link, _ := r.src.f.payload()
				account := r.provs[link.Provider]
				r.answer, r.host = c.answer, c.host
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
				mine := []string{fmt.Sprintf("rangeTraffic[%d]", fetchSpare), ".sent["}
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
				key, now := r.eng.mediaRoute(link.Provider).key, r.eng.now()
				want := c.pause
				if provider == config.DebridTorBox && c.name == "too many requests" {
					want = torBoxHostCooldown // it names no end, and this is the longest one seen
				}
				if left := r.eng.spare.until[key].Sub(now); want == 0 && left > 0 || want > 0 && (left > want || left < want-time.Minute) {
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

// Nothing is sent while anything speaks against it.
func TestSpareReadStaysAway(t *testing.T) {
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
			for range spareTorBoxRequests + 1 {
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
		"two requests in all":      func(r *spareRig, p Payload) { r.eng.mediaGate.busy[mediaBudget] = 2 },
		"another one in work":      func(r *spareRig, p Payload) { r.eng.spare.begin(func() {}) },
		"the end of the server":    func(r *spareRig, p Payload) { r.eng.Close() },
	} {
		t.Run(name, func(t *testing.T) {
			r := newSpareRig(t, "torbox")
			r.watch(t, 1)
			r.rest(t)
			p, _ := r.src.f.payload()
			if !r.src.SpareReady() {
				t.Fatal("not ready without any trouble")
			}
			trouble(r, p)
			if r.src.SpareReady() {
				t.Error("says it is ready")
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
	if !r.src.SpareReady() {
		t.Error("one failure ends spare reads for good")
	}
}

// Any new request ends the read in work before it goes on itself, so a play
// can have all connections of the host at once and waits for none.
func TestSpareReadGivesWay(t *testing.T) {
	inWork := func(t *testing.T) (r *spareRig, addr string, done chan error) {
		r = newSpareRig(t, config.DebridRealDebrid)
		r.watch(t, 1)
		r.rest(t)
		started := make(chan struct{})
		r.answer = answerFirst(func(_ http.ResponseWriter, req *http.Request) {
			close(started)
			<-req.Context().Done()
		})
		done = make(chan error, 1)
		go func() { done <- r.src.ReadSpareContext(t.Context(), make([]byte, 100), 40*testBlock) }()
		<-started
		p, _ := r.src.f.payload()
		addr = dialAddr(p.URL)
		if n := r.open(addr); n != 2 {
			t.Fatalf("%d connections counted, want the film's and this one", n)
		}
		return r, addr, done
	}
	ended := func(t *testing.T, r *spareRig, done chan error) {
		t.Helper()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("spare read: %v", err)
		}
		p, _ := r.src.f.payload()
		if r.eng.spare.paused(r.eng.mediaRoute(p.Provider).key, r.eng.now()) {
			t.Error("giving way counts as a failure")
		}
	}
	t.Run("three more connections", func(t *testing.T) {
		r, addr, done := inWork(t)
		mine := []string{"limit.open", "limit.nextDial", "states[: realdebrid].open", "rangeTraffic"}
		before := without(r.state(t), mine...)
		var releases []func()
		for n := range int64(3) {
			release, err := r.eng.gate.acquire(t.Context(), addr, func() bool { return true })
			if err != nil {
				t.Fatal(err)
			}
			if open := r.open(addr); open != int(1+n) {
				t.Fatalf("request %d finds %d connections", n+1, open)
			}
			began := time.Now()
			if err := r.eng.limit.acquire(context.WithValue(t.Context(), fetchModeKey{}, fetchUrgent), addr); err != nil {
				t.Fatal(err)
			}
			if waited := time.Since(began); waited > 100*time.Millisecond {
				t.Errorf("request %d waited %v for its connection", n+1, waited)
			}
			releases = append(releases, release, func() { r.eng.limit.release(addr) })
		}
		ended(t, r, done)
		for _, release := range releases {
			release()
		}
		if after := without(r.state(t), mine...); after != before {
			t.Errorf("changed:\n%s", difference(before, after))
		}
	})
	for name, enter := range map[string]func(r *spareRig, addr string){
		"a hedge": func(r *spareRig, addr string) {
			if release, ok := r.eng.gate.tryAcquire(addr); !ok {
				t.Error("no place for a hedge")
			} else {
				release()
			}
		},
		"a dial": func(r *spareRig, addr string) { _ = r.eng.limit.acquire(t.Context(), "elsewhere:443") },
		"a pause": func(r *spareRig, addr string) {
			p, _ := r.src.f.payload()
			_ = r.eng.pauseMedia(p.Provider, "", 503, time.Minute)
		},
		"the end of the film": func(r *spareRig, addr string) { r.src.Close() },
		"the end of the server": func(r *spareRig, addr string) {
			r.eng.Close()
			if n := r.open(addr); n > 1 {
				t.Errorf("%d connections after the end", n)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, addr, done := inWork(t)
			enter(r, addr)
			ended(t, r, done)
		})
	}
	t.Run("its caller", func(t *testing.T) {
		r := newSpareRig(t, config.DebridRealDebrid)
		ctx, cancel := context.WithCancel(t.Context())
		r.answer = answerFirst(func(_ http.ResponseWriter, req *http.Request) {
			cancel()
			<-req.Context().Done()
		})
		done := make(chan error, 1)
		done <- r.src.ReadSpareContext(ctx, make([]byte, 100), 40*testBlock)
		ended(t, r, done)
	})
}

func (r *spareRig) open(addr string) int {
	r.eng.limit.mu.Lock()
	defer r.eng.limit.mu.Unlock()
	return r.eng.limit.open[addr]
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
		if troubled && !errors.Is(err, context.Canceled) || !troubled && err != nil || there.Load() == 1 == troubled {
			t.Errorf("troubled %v: %v, %d requests there", troubled, err, there.Load())
		}
		if r.eng.spare.paused(r.eng.mediaRoute(p.Provider).key, r.eng.now()) {
			t.Errorf("troubled %v: spare reads pause", troubled)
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
				release, ok := e.takeSpare(addr, mediaRoute{})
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
