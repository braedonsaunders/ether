package debrid

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestSilenceClock(t *testing.T) {
	at := func(seconds int) time.Time { return time.Unix(1_000_000+int64(seconds), 0) }
	for _, tc := range []struct {
		name string
		do   func(*silenceClock)
		want time.Duration // 20 seconds after the beginning
	}{
		{"nothing asked", func(*silenceClock) {}, 0},
		{"asked, and nothing came", func(c *silenceClock) { c.asked(at(0), false) }, 20 * time.Second},
		{"bytes came for a while", func(c *silenceClock) { c.asked(at(0), false); c.gave(at(5), true); c.gave(at(12), true) }, 8 * time.Second},
		{"a new request after a silent one", func(c *silenceClock) { c.asked(at(0), false); c.done(at(15), true); c.asked(at(16), false) }, 20 * time.Second},
		{"a rest after a silent one", func(c *silenceClock) { c.asked(at(0), false); c.done(at(15), true) }, 20 * time.Second},
		{"a rest after a refusal", func(c *silenceClock) { c.asked(at(0), false); c.heard(at(1)); c.done(at(1), false) }, 0},
		{"the player jumped away", func(c *silenceClock) { c.asked(at(0), false); c.done(at(3), false) }, 0},
		{"one of two goes", func(c *silenceClock) { c.asked(at(0), false); c.asked(at(1), false); c.done(at(3), false) }, 20 * time.Second},
		{"a drive wakes up", func(c *silenceClock) { c.asked(at(0), true) }, 0},
		{"a drive stops in the middle", func(c *silenceClock) { c.asked(at(0), true); c.gave(at(10), true) }, 10 * time.Second},
		{"asked again long after a silence", func(c *silenceClock) { c.asked(at(-60), false); c.done(at(-45), true); c.asked(at(10), false) }, 10 * time.Second},
	} {
		var c silenceClock
		tc.do(&c)
		if got := c.silent(at(20)); got != tc.want {
			t.Errorf("%s: silent for %v, want %v", tc.name, got, tc.want)
		}
	}
}

// The engine keeps the clock for a real response that stops in the middle, and for a
// server that refuses.
func TestFileTellsHowLongItsServerIsSilent(t *testing.T) {
	r := newEngineRig(t, 32*testBlock, -1)
	cfg := r.svc.Config()
	cfg.ReadAheadChunks = -1
	r.svc.UpdateConfig(cfg)
	r.media.stallEvery.Store(123)
	src, err := r.eng.Open(t.Context(), r.rel.ID, r.pl)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	silent := src.(core.SilentSource)
	if d := silent.SilentFor(); d != 0 {
		t.Fatalf("silent for %v before anything was asked", d)
	}
	done := make(chan error, 1)
	go func() {
		_, err := src.(readAtContexter).ReadAtContext(t.Context(), make([]byte, testBlock), 8*testBlock)
		done <- err
	}()
	for silent.SilentFor() < 50*time.Millisecond {
		select {
		case err := <-done:
			t.Fatalf("the read ended: %v", err)
		case <-t.Context().Done():
			t.Fatal("the silence isn't noticed")
		case <-time.After(5 * time.Millisecond):
		}
	}
	r.media.stallEvery.Store(0)
	src.(*httpSource).f.e.hc.CloseIdleConnections()
	_ = src.Close()
	<-done
	if d := silent.SilentFor(); d != 0 {
		t.Errorf("silent for %v after the reader left", d)
	}
}

func TestARefusalIsNotSilence(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		var asked atomic.Int32
		r := newEngineRig(t, 32*testBlock, -1)
		r.eng.hc = &http.Client{Transport: startupTransport(func(req *http.Request) (*http.Response, error) {
			asked.Add(1)
			return &http.Response{StatusCode: status, Header: http.Header{"Retry-After": {"1"}}, Body: http.NoBody, Request: req}, nil
		})}
		src, err := r.eng.Open(t.Context(), r.rel.ID, r.pl)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = src.(readAtContexter).ReadAtContext(t.Context(), make([]byte, testBlock), 8*testBlock)
		if d := src.(core.SilentSource).SilentFor(); d != 0 || asked.Load() == 0 {
			t.Errorf("%d: silent for %v after %d answers", status, d, asked.Load())
		}
		refusing := src.(core.RefusingSource)
		if !refusing.Refuses() {
			t.Errorf("%d: the source doesn't say that its server refuses", status)
		}
		src.(*httpSource).f.silence.answered(time.Now(), http.StatusPartialContent)
		if refusing.Refuses() {
			t.Errorf("%d: the server gives again and still counts as refusing", status)
		}
		src.Close()
	}
}

// A server answers with errors. The reader asks again by itself for some seconds before
// the read fails: the source says so meanwhile, and no longer once bytes come again.
func TestSourceTellsARefusalBeforeTheReadFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		svc, raw := laneRig(t, "torbox")
		var away atomic.Bool
		cdn := &laneCDN{rate: 60e6 / 8, pieces: map[int64]bool{}}
		cdn.refuse = func(int) *http.Response {
			if !away.Load() {
				return nil
			}
			return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: http.Header{}}
		}
		engine := newFixtureEngine(svc, EngineOptions{Inner: &fakeInner{}, Cache: newLaneCache(t), HedgeDelay: -1, HTTPClient: &http.Client{Transport: cdn}})
		ctx, cancel := context.WithCancel(core.WithExplicitPlay(t.Context()))
		defer func() {
			cancel()
			engine.Close()
			time.Sleep(10 * time.Second)
		}()
		opened, err := engine.Open(ctx, "film", raw)
		if err != nil {
			t.Fatal(err)
		}
		defer opened.Close()
		src := opened.(*httpSource)
		read := func(at int64) error {
			_, err := src.ReadAtContext(ctx, make([]byte, 64<<10), at)
			return err
		}
		if err := read(0); err != nil || src.Refuses() {
			t.Fatalf("a server that gives: %v, refuses=%v", err, src.Refuses())
		}
		time.Sleep(time.Minute)
		away.Store(true)
		began, failed := time.Now(), make(chan error, 1)
		go func() { failed <- read(512 << 20) }()
		time.Sleep(time.Second)
		synctest.Wait()
		select {
		case err := <-failed:
			t.Fatalf("the read failed already: %v", err)
		default:
		}
		if !src.Refuses() {
			t.Error("the source doesn't say that its server refuses")
		}
		if err := <-failed; err == nil || !src.Refuses() {
			t.Fatalf("after %v: %v, refuses=%v", time.Since(began), err, src.Refuses())
		}
		away.Store(false)
		time.Sleep(5 * time.Second)
		if err := read(512 << 20); err != nil || src.Refuses() {
			t.Fatalf("the server is back: %v, refuses=%v", err, src.Refuses())
		}
	})
}

// A server gives the film slowly and turns down each further connection. It gives, so it
// doesn't refuse, and a copy that is too slow can still be replaced.
func TestAServerThatGivesDoesNotRefuse(t *testing.T) {
	for _, status := range []int{503, 429} {
		for _, provider := range []string{"torbox", "realdebrid"} {
			for _, allowed := range []int{1, 2} {
				t.Run(fmt.Sprintf("%d %s %d", status, provider, allowed), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						svc, raw := laneRig(t, provider)
						cdn := &laneCDN{rate: 5e6 / 8 / float64(allowed), pieces: map[int64]bool{}}
						var refused atomic.Int32
						cdn.refuse = func(int) *http.Response {
							cdn.mu.Lock()
							defer cdn.mu.Unlock()
							if cdn.open < allowed {
								return nil
							}
							refused.Add(1)
							return &http.Response{StatusCode: status, Header: http.Header{}}
						}
						engine := newFixtureEngine(svc, EngineOptions{Inner: &fakeInner{}, Cache: newLaneCache(t), HedgeDelay: -1, HTTPClient: &http.Client{Transport: cdn}})
						ctx, cancel := context.WithCancel(core.WithExplicitPlay(t.Context()))
						defer func() { cancel(); engine.Close(); time.Sleep(10 * time.Second) }()
						opened, err := engine.Open(ctx, "film", raw)
						if err != nil {
							t.Fatal(err)
						}
						defer opened.Close()
						src := opened.(*httpSource)
						stop := make(chan struct{})
						done := make(chan struct{})
						errs := 0
						go func() {
							defer close(done)
							buf := make([]byte, 256<<10)
							for at := int64(0); ; at += int64(len(buf)) {
								select {
								case <-stop:
									return
								default:
								}
								if _, err := src.ReadAtContext(ctx, buf, at); err != nil {
									errs++
									at -= int64(len(buf))
									time.Sleep(time.Second)
								}
							}
						}()
						flowing, blind := 0, 0
						last := int64(0)
						for range 300 {
							time.Sleep(time.Second)
							cdn.mu.Lock()
							sent := cdn.sent
							cdn.mu.Unlock()
							if sent-last > 300_000 {
								flowing++
								if src.Refuses() {
									blind++
								}
							}
							last = sent
						}
						close(stop)
						cancel()
						<-done
						t.Logf("%d refused, %d read errors; bytes came in %d of 300 s, called refusing in %d of them", refused.Load(), errs, flowing, blind)
						if refused.Load() == 0 || flowing < 30 {
							t.Fatal("not the case this row is about")
						}
						if blind > 10 { // seconds in which the film itself stood still
							t.Error("a server that gives counts as refusing")
						}
					})
				})
			}
		}
	}
}

// pageServer explains its refusal with a page.
type pageServer struct{ status int }

func (b pageServer) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: b.status, Header: http.Header{"Content-Type": {"text/html"}}, Body: io.NopCloser(strings.NewReader("<html>" + strings.Repeat("busy ", 400) + "</html>")), ContentLength: 2013, Request: req}, nil
}

func TestAPageBesideARefusalIsNotTheFilm(t *testing.T) {
	for _, status := range []int{http.StatusServiceUnavailable, http.StatusInternalServerError} {
		svc, raw := laneRig(t, "torbox")
		engine := newFixtureEngine(svc, EngineOptions{Inner: &fakeInner{}, Cache: newLaneCache(t), HedgeDelay: -1, HTTPClient: &http.Client{Transport: pageServer{status}}})
		ctx := core.WithExplicitPlay(t.Context())
		opened, err := engine.Open(ctx, "film", raw)
		if err != nil {
			t.Fatal(err)
		}
		src := opened.(*httpSource)
		_, err = src.ReadAtContext(ctx, make([]byte, 1000), 0)
		if err == nil || !src.Refuses() {
			t.Errorf("%d with a page: refuses=%v, %v", status, src.Refuses(), err)
		}
		opened.Close()
		engine.Close()
	}
}
