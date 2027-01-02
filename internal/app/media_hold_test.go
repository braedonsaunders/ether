package app

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/startup"
)

// What is waited out and what an app is told at once.
func TestPlayMediaIsHeldUntilItCanBeAnswered(t *testing.T) {
	for name, c := range map[string]struct {
		method, path string
		hop          bool
		code         int
		why          string
		held         bool
	}{
		"a playlist":            {path: "/sessions/media/a/b/master.m3u8", code: 503, held: true},
		"a piece":               {path: "/video/:/transcode/universal/session/a/base/0.ts", code: 503, held: true},
		"a server that is gone": {path: "/jellyfin/videos/a/hls1/main/0.mp4", code: 503, why: frontend.SessionServerGoneCode, held: true},
		"a question of a probe": {method: http.MethodHead, path: "/a/init.mp4", code: 503, held: true},
		"a stopped play":        {path: "/a/0.ts", code: http.StatusGone},
		"an unknown play":       {path: "/a/0.ts", code: http.StatusNotFound},
		"still preparing":       {path: "/a/start.m3u8", code: 503, why: "preparing"},
		"no free place":         {path: "/a/start.m3u8", code: 503, why: "viewer_capacity"},
		"not media":             {path: "/library/sections", code: 503},
		"a command":             {method: http.MethodPost, path: "/a/0.ts", code: 503},
		"another server's ask":  {path: "/a/0.ts", code: 503, hop: true},
		"the console":           {path: "/ether/api/a.m3u8", code: 503},
	} {
		t.Run(name, func(t *testing.T) {
			var asked atomic.Int32
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Access-Control-Allow-Origin", "*")
				if asked.Add(1) > 2 {
					w.Header().Set("Content-Type", "video/mp2t")
					_, _ = io.WriteString(w, "piece")
					return
				}
				if c.why != "" {
					w.Header().Set("X-Ether-Media-Error", c.why)
				}
				w.Header().Set("Retry-After", "2")
				http.Error(w, "not now", c.code)
			}))
			holdPlayMedia(server.Config, nil)
			server.Start()
			defer server.Close()
			method := c.method
			if method == "" {
				method = http.MethodGet
			}
			r, err := http.NewRequestWithContext(t.Context(), method, server.URL+c.path, nil)
			if err != nil {
				t.Fatal(err)
			}
			if c.hop {
				r.Header.Set(core.DeliveryHopHeader, "1")
			}
			res, err := http.DefaultClient.Do(r)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			body, err := io.ReadAll(res.Body)
			if err != nil {
				t.Fatal(err)
			}
			if !c.held {
				if res.StatusCode != c.code || asked.Load() != 1 || res.Header.Get("Retry-After") != "2" {
					t.Fatalf("answered %d after %d asks", res.StatusCode, asked.Load())
				}
				return
			}
			if res.StatusCode != http.StatusOK || asked.Load() != 3 || res.Header.Get("Retry-After") != "" || res.Header.Get("Content-Type") != "video/mp2t" || method == http.MethodGet && string(body) != "piece" {
				t.Fatalf("answered %d %q after %d asks: %v", res.StatusCode, body, asked.Load(), res.Header)
			}
		})
	}
}

func notNow(w http.ResponseWriter, _ *http.Request) {
	http.Error(w, "not now", http.StatusServiceUnavailable)
}

// A held request is answered in the end, and ends with its app.
func TestHeldPlayMediaEnds(t *testing.T) {
	t.Run("an app without a time limit gets the answer", func(t *testing.T) {
		h := newMediaHold(http.HandlerFunc(notNow))
		h.limit = 0
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/a/0.ts", nil))
		if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "not now") || h.total != 0 || len(h.waiting) != 0 {
			t.Fatalf("%d %q, %d held", w.Code, w.Body, h.total)
		}
	})
	t.Run("a master waited for too long", func(t *testing.T) {
		var asked atomic.Int32
		var away atomic.Bool
		h := newMediaHold(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if asked.Add(1); away.Load() && asked.Load() < 3 {
				notNow(w, r)
			}
		}))
		h.master = 0
		ask := func(address string) int {
			asked.Store(0)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, address, nil))
			return w.Code
		}
		away.Store(true)
		if code := ask("/film/master.m3u8"); code != http.StatusServiceUnavailable || asked.Load() != 1 {
			t.Fatalf("never answered: %d after %d asks", code, asked.Load())
		}
		// A channel's master is its running list: once answered, it is waited for.
		away.Store(false)
		ask("/channel/master.m3u8")
		away.Store(true)
		if code := ask("/channel/master.m3u8"); code != http.StatusOK || asked.Load() != 3 {
			t.Fatalf("answered before: %d after %d asks", code, asked.Load())
		}
	})
	t.Run("asked again and again", func(t *testing.T) {
		h := newMediaHold(http.HandlerFunc(notNow))
		for range mediaHoldPerPath {
			h.enter("/a/0.ts")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/a/0.ts", nil))
		if w.Code != http.StatusServiceUnavailable || h.total != mediaHoldPerPath {
			t.Fatalf("%d, %d held", w.Code, h.total)
		}
	})
	t.Run("the app leaves", func(t *testing.T) {
		ctx, leave := context.WithCancel(t.Context())
		h := newMediaHold(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			leave()
			notNow(w, r)
		}))
		w := httptest.NewRecorder()
		defer func() {
			if recover() != http.ErrAbortHandler || h.total != 0 || w.Body.Len() != 0 {
				t.Fatalf("%d held, sent %q", h.total, w.Body)
			}
		}()
		h.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/a/0.ts", nil))
	})
	t.Run("this server stops", func(t *testing.T) {
		server := httptest.NewUnstartedServer(http.HandlerFunc(notNow))
		h := holdPlayMedia(server.Config, nil)
		server.Start()
		defer server.Close()
		answered := make(chan *http.Response, 1)
		client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		go func() {
			res, err := client.Get(server.URL + "/a/0.ts?k=1")
			if err != nil {
				t.Error(err)
			}
			answered <- res
		}()
		waitHeld(t, h)
		if err := server.Config.Shutdown(t.Context()); err != nil {
			t.Fatal(err)
		}
		res := <-answered
		if res == nil {
			return
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusTemporaryRedirect || res.Header.Get("Location") != "./0.ts?k=1" || !res.Close {
			t.Fatalf("%d %v", res.StatusCode, res.Header)
		}
	})
}

func waitHeld(t *testing.T, h *mediaHold) {
	t.Helper()
	until(t, "the request is held", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.total == 1
	})
}

// A server that is starting, or can't reach its database, answers the front
// door 503. A player's request waits for it to be able to.
func TestFrontDoorHoldsPlayMedia(t *testing.T) {
	for _, cause := range []string{"starting", "database away"} {
		t.Run(cause, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			f := newFrontDoor(startup.NewTracker("test", time.Now), quietLog())
			f.serve(ln)
			defer f.close()
			app := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "piece") })
			outage := startup.NewDatabaseOutage()
			if cause == "database away" {
				outage.SetReachable(false)
				f.dbOutage.Store(outage)
				f.open(app, nil)
			}
			answered := make(chan string, 1)
			go func() {
				res, err := http.Get("http://" + ln.Addr().String() + "/sessions/media/a/b/0.ts")
				if err != nil {
					answered <- err.Error()
					return
				}
				defer res.Body.Close()
				body, _ := io.ReadAll(res.Body)
				answered <- res.Status + " " + string(body)
			}()
			waitHeld(t, f.media)
			if cause == "database away" {
				outage.SetReachable(true)
			} else {
				f.open(app, nil)
			}
			if got := <-answered; got != "200 OK piece" {
				t.Fatal(got)
			}
		})
	}
}

// A wait is told of once, when it ends, with how long it took. The tries in
// between are not warned about.
func TestHeldPlayMediaIsLoggedOnce(t *testing.T) {
	for _, c := range []struct {
		name         string
		away         int32 // tries the play's server does not answer
		limit        time.Duration
		level, words string
	}{
		{"answered", 2, time.Minute, "INFO", "held media request answered"},
		{"given up", 1 << 20, 0, "WARN", "held media request not answered"},
		{"never held", 0, time.Minute, "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			var asked atomic.Int32
			var lines bytes.Buffer
			h := newMediaHold(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if asked.Add(1) > c.away {
					return
				}
				w.Header().Set("X-Ether-Media-Error", frontend.SessionServerGoneCode)
				w.WriteHeader(http.StatusServiceUnavailable)
				if !waitedOut(r, http.StatusServiceUnavailable, w.Header()) {
					t.Error("a try that is waited out is warned about")
				}
			}))
			h.limit, h.log = c.limit, slog.New(slog.NewTextHandler(&lines, nil))
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/a/0.ts", nil))
			got := lines.String()
			if c.words == "" {
				if got != "" {
					t.Fatalf("logged %q", got)
				}
				return
			}
			if strings.Count(got, "\n") != 1 || !strings.Contains(got, "level="+c.level) || !strings.Contains(got, c.words) || !strings.Contains(got, "waited=") {
				t.Fatalf("logged %q", got)
			}
		})
	}
}
