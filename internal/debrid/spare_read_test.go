package debrid

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// spareRig is a film that somebody watches, with its spare reads answered by
// the test.
type spareRig struct {
	*engineRig
	src    *httpSource
	answer func(*http.Request) (*http.Response, error) // of spare reads, nil: the real host
	spare  atomic.Int64
	viewer atomic.Int64
}

func newSpareRig(t *testing.T, provider string) *spareRig {
	r := &spareRig{engineRig: newEngineRigWithProvider(t, 64*testBlock, -1, provider)}
	cfg := r.svc.Config()
	cfg.ReadAheadChunks = -1
	r.svc.UpdateConfig(cfg)
	eng := newFixtureEngine(r.svc, EngineOptions{Inner: r.inner, Cache: newMemCache(), HedgeDelay: -1, BlockSize: testBlock, Logger: r.svc.log,
		WrapMediaTransport: func(next http.RoundTripper) http.RoundTripper {
			return roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if !isSpareRead(req.Context()) {
					r.viewer.Add(1)
					return next.RoundTrip(req)
				}
				r.spare.Add(1)
				if r.answer != nil {
					return r.answer(req)
				}
				return next.RoundTrip(req)
			})
		}})
	t.Cleanup(func() { eng.Close() })
	opened, err := eng.Open(t.Context(), r.rel.ID, r.pl)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { opened.Close() })
	r.eng, r.src = eng, opened.(*httpSource)
	return r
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

// state is all that a play goes by when it asks the service.
func (r *spareRig) state(t *testing.T) string {
	e, f := r.eng, r.src.f
	p, _ := f.payload()
	account := e.svc.entryByID(p.Provider)
	e.mediaPauseMu.Lock()
	pauses, background := maps.Clone(e.mediaPauses), maps.Clone(e.backgroundMediaPauses)
	e.mediaPauseMu.Unlock()
	e.limit.mu.Lock()
	reduced := maps.Clone(e.limit.reduced)
	e.limit.mu.Unlock()
	e.backoff.mu.Lock()
	failing := len(e.backoff.hosts)
	e.backoff.mu.Unlock()
	e.providerMedia.mu.Lock()
	routes := ""
	for key, s := range e.providerMedia.states {
		routes += fmt.Sprint(key, s.retryAt, s.paceUntil, s.backoff, s.probing, len(s.refused))
	}
	e.providerMedia.mu.Unlock()
	f.mu.Lock()
	defer f.mu.Unlock()
	return fmt.Sprint(f.pl.URL, f.gen, f.linkFails, f.failedGen, f.expiredGen, f.mediaPauseKey, f.mediaPause, f.mediaHealthyKey, f.spanHost, f.spanGen,
		pauses, background, reduced, failing, routes, e.torBoxHostPaused(p.Provider, p.URL), account.blocked(e.now()), len(f.conns), len(f.raSlots))
}

func answerWith(status int, body string, header ...string) func(*http.Request) (*http.Response, error) {
	return func(req *http.Request) (*http.Response, error) {
		h := http.Header{}
		for i := 0; i < len(header); i += 2 {
			h.Set(header[i], header[i+1])
		}
		return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body)), Request: req, ProtoMajor: 1, ProtoMinor: 1}, nil
	}
}

// Whatever a service answers to a spare read, the film beside it goes on as if
// nothing had been asked: same link, same connections, no pause.
func TestSpareReadChangesNothingForThePlay(t *testing.T) {
	hour := "3600"
	for _, provider := range []string{"realdebrid", "torbox", "alldebrid"} {
		for _, c := range []struct {
			name   string
			answer func(*http.Request) (*http.Response, error)
			pause  time.Duration // for spare reads
		}{
			{"served", nil, 0},
			{"too many requests", answerWith(429, ""), sparePause},
			{"too many requests, with a time", answerWith(429, "", "Retry-After", hour), time.Hour},
			{"unavailable", answerWith(503, "busy"), sparePause},
			{"unavailable, with a time", answerWith(503, "", "Retry-After", hour), time.Hour},
			{"server error", answerWith(500, ""), sparePause},
			{"nothing", answerWith(204, ""), sparePause},
			{"forbidden", answerWith(403, "no"), sparePause},
			{"not found", answerWith(404, ""), sparePause},
			{"a page", answerWith(200, "<html>", "Content-Type", "text/html"), sparePause},
			{"another range", answerWith(206, strings.Repeat("x", testBlock), "Content-Range", fmt.Sprintf("bytes 0-%d/%d", testBlock-1, 64*testBlock)), sparePause},
			{"cut off", func(req *http.Request) (*http.Response, error) {
				resp, err := answerWith(206, "x", "Content-Range", fmt.Sprintf("bytes %d-%d/%d", 40*testBlock, 41*testBlock-1, 64*testBlock))(req)
				resp.ContentLength = -1
				return resp, err
			}, sparePause},
			{"connection refused", func(*http.Request) (*http.Response, error) { return nil, syscall.ECONNREFUSED }, sparePause},
			{"connection reset", func(*http.Request) (*http.Response, error) { return nil, syscall.ECONNRESET }, sparePause},
		} {
			t.Run(provider+"/"+c.name, func(t *testing.T) {
				r := newSpareRig(t, provider)
				r.watch(t, 1)
				if !waitUntil(10*time.Second, func() bool { return len(r.src.f.conns) == 0 }) {
					t.Fatal("the film does not come to rest")
				}
				r.answer = c.answer
				link, _ := r.src.f.payload()
				account := r.provs[link.Provider]
				before, calls := r.state(t), account.callCount("link")
				buf := make([]byte, testBlock)
				err := r.src.ReadSpareContext(t.Context(), buf, 40*testBlock)
				if (err == nil) != (c.answer == nil) || errors.Is(err, core.ErrNotAvailable) {
					t.Fatalf("spare read: %v", err)
				}
				if err == nil && !bytes.Equal(buf, r.media.data[40*testBlock:41*testBlock]) {
					t.Fatal("wrong bytes")
				}
				if n := r.spare.Load(); n != 1 {
					t.Errorf("%d requests, want 1", n)
				}
				if after := r.state(t); after != before {
					t.Errorf("the play goes by something else now:\n%s\n%s", before, after)
				}
				if n := account.callCount("link"); n != calls {
					t.Errorf("%d new links", n-calls)
				}
				if on, _ := r.src.f.lookup(40); on {
					t.Error("the bytes took a place in the cache")
				}
				asked := r.viewer.Load()
				r.watch(t, 30)
				if r.viewer.Load() == asked {
					t.Error("the film was not read")
				}
				// Spare reads keep away for a while.
				key := r.eng.mediaRoute(link.Provider).key
				now := r.eng.now()
				if c.pause == 0 != !r.eng.spare.paused(key, now) || c.pause > 0 && (!r.eng.spare.paused(key, now.Add(c.pause-time.Minute)) || c.pause == sparePause && c.name != "too many requests" && r.eng.spare.paused(key, now.Add(c.pause+time.Minute))) {
					t.Errorf("spare reads pause until %v, want %v", r.eng.spare.until[key].Sub(now), c.pause)
				}
				if c.pause > 0 {
					if err := r.src.ReadSpareContext(t.Context(), buf, 50*testBlock); !errors.Is(err, core.ErrNotAvailable) || r.spare.Load() != 1 {
						t.Errorf("asks again in the pause: %v", err)
					}
				}
			})
		}
	}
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
			for range spareTorBoxRequests {
				h.noteSent(&http.Request{}, time.Now())
			}
			r.eng.torBoxMedia.hosts = map[string]*torBoxMediaHost{torBoxMediaHostKey(u): h}
		},
		"one free connection": func(r *spareRig, p Payload) {
			for {
				limit, _ := r.eng.limit.current(dialAddr(p.URL))
				if r.eng.gate.busy[dialAddr(p.URL)] == limit-1 {
					return
				}
				r.eng.gate.tryAcquire(dialAddr(p.URL))
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newSpareRig(t, "torbox")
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

// A spare read in work ends as soon as another request has to wait for a
// connection, whether somebody waits for that one or not.
func TestSpareReadGivesItsConnectionUp(t *testing.T) {
	r := newSpareRig(t, "realdebrid")
	started := make(chan struct{})
	r.answer = func(req *http.Request) (*http.Response, error) {
		close(started)
		<-req.Context().Done()
		return nil, req.Context().Err()
	}
	before := r.state(t)
	done := make(chan error, 1)
	go func() { done <- r.src.ReadSpareContext(t.Context(), make([]byte, 100), 40*testBlock) }()
	<-started
	p, _ := r.src.f.payload()
	addr := dialAddr(p.URL)
	limit, _ := r.eng.limit.current(addr)
	for range limit { // the last one finds no free place
		release, err := r.eng.gate.acquire(t.Context(), addr, func() bool { return false })
		if err != nil {
			t.Fatal(err)
		}
		defer release()
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("spare read: %v", err)
	}
	if after := r.state(t); after != before || r.eng.spare.paused(r.eng.mediaRoute(p.Provider).key, r.eng.now()) {
		t.Errorf("giving way changed something:\n%s\n%s", before, after)
	}
}

// TorBox names no end of its lockout, so spare reads take the longest one seen.
// The host stays open for the play.
func TestSpareReadKeepsATorBoxLockoutToItself(t *testing.T) {
	r := newSpareRig(t, "torbox")
	r.answer = answerWith(429, "")
	if err := r.src.ReadSpareContext(t.Context(), make([]byte, 100), 40*testBlock); err == nil {
		t.Fatal("the refusal was not one")
	}
	p, _ := r.src.f.payload()
	if u, _ := url.Parse(p.URL); r.eng.torBoxMedia.paused(p.URL, r.eng.now()) {
		t.Errorf("%s is paused for the play", u.Host)
	}
	if left := r.eng.spare.until[r.eng.mediaRoute(p.Provider).key].Sub(r.eng.now()); left < torBoxHostCooldown-time.Minute {
		t.Errorf("spare reads ask again in %v", left)
	}
	r.watch(t, 1)
}

// The film's host may send a read on to another one. A spare read goes there
// only if nothing speaks against that one either.
func TestSpareReadFollowsNoRedirectToATroubledHost(t *testing.T) {
	for _, troubled := range []bool{false, true} {
		r := newSpareRig(t, "realdebrid")
		p, _ := r.src.f.payload()
		var there atomic.Int64
		r.answer = func(req *http.Request) (*http.Response, error) {
			if req.URL.Host == "other.example" {
				there.Add(1)
				return answerWith(206, strings.Repeat("x", 100), "Content-Range", fmt.Sprintf("bytes %d-%d/%d", 40*testBlock, 40*testBlock+99, 64*testBlock))(req)
			}
			u, _ := url.Parse(p.URL)
			return answerWith(302, "", "Location", u.Scheme+"://other.example/film")(req)
		}
		if troubled {
			r.eng.backoff.failure("other.example", time.Now())
		}
		err := r.src.ReadSpareContext(t.Context(), make([]byte, 100), 40*testBlock)
		if (err != nil) != troubled || there.Load() == 1 == troubled {
			t.Errorf("troubled %v: %v, %d requests there", troubled, err, there.Load())
		}
		if r.eng.spare.paused(r.eng.mediaRoute(p.Provider).key, r.eng.now()) {
			t.Errorf("troubled %v: spare reads pause", troubled)
		}
	}
}

// The connections to a service are counted for all its hosts. A refused one of
// a spare read is no evidence there, and the try that ends a pause is not its.
func TestSpareDialTeachesNothing(t *testing.T) {
	now := time.Now()
	e := &Engine{providerMedia: newProviderMediaBudget(), log: slog.New(slog.DiscardHandler), now: func() time.Time { return now }}
	route := mediaRoute{"test-service", "Test service"}
	play := context.WithValue(t.Context(), providerMediaKey{}, route)
	spare := context.WithValue(context.WithValue(play, spareReadKey{}, true), speedDialKey{}, true)
	calls := 0
	dial := e.wrapProviderDial(func(context.Context, string, string) (net.Conn, error) {
		calls++
		return nil, syscall.ECONNREFUSED
	})
	for _, edge := range []string{"edge-a:443", "edge-b:443", "edge-c:443"} {
		if _, err := dial(spare, "tcp", edge); !errors.Is(err, syscall.ECONNREFUSED) {
			t.Fatalf("spare dial: %v", err)
		}
	}
	s := e.providerMedia.states[route.key]
	if len(s.refused)+len(s.edges)+s.open != 0 || !s.retryAt.IsZero() || !s.paceUntil.IsZero() {
		t.Errorf("spare dials left %+v", s)
	}
	for _, edge := range []string{"edge-a:443", "edge-b:443"} {
		_, _ = dial(play, "tcp", edge)
	}
	if s.retryAt.IsZero() {
		t.Fatal("the refusals of a play count for nothing")
	}
	now = now.Add(providerFirstBackoff)
	s.paceUntil = time.Time{}
	calls = 0
	if _, err := dial(spare, "tcp", "edge-a:443"); !errors.Is(err, errSpeedDialBusy) || calls != 0 || s.probing {
		t.Errorf("a spare read makes the try of a play: %v", err)
	}
}
