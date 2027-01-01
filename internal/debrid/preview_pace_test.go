package debrid

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptrace"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func previewAnswer(req *http.Request, status int, after string) *http.Response {
	if trace := httptrace.ContextClientTrace(req.Context()); trace != nil && trace.GotConn != nil {
		trace.GotConn(httptrace.GotConnInfo{})
	}
	h := http.Header{}
	if after != "" {
		h.Set("Retry-After", after)
	}
	return &http.Response{Request: req, StatusCode: status, Header: h, Body: http.NoBody}
}

func pacedFile(t *testing.T, kind string) *httpSource {
	s := previewTestFile(t, kind, EngineOptions{Cache: &previewTestCache{memCache: newMemCache()}})
	if kind == config.DebridDebrider {
		a := s.f.e.svc.entries[0]
		cfg := a.config()
		cfg.APIKey = "fixture"
		a.cfg.Store(&cfg)
		s.f.pl.URL = "https://debrider.app" + debriderPath + testHash + "/Movie.mp4"
	}
	return s
}

// A refusal from either reader follows the service through a change of
// display name. Only a 429 changes the pace after the pause.
func TestPreviewRefusals(t *testing.T) {
	for _, provider := range previewProviders {
		for _, tc := range []struct {
			name   string
			status int
			after  string
			play   bool
		}{
			{"preview", 429, "", false}, {"viewer", 429, "", true}, {"named", 429, "601", true}, {"busy", 503, "60", false}, {"unnamed busy", 503, "", true},
		} {
			t.Run(provider+"/"+tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					s := pacedFile(t, provider)
					e := s.f.e
					raw := s.f.pl.URL
					refused := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) { return previewAnswer(req, tc.status, tc.after), nil })}
					if tc.play {
						ctx := e.providerMediaContext(t.Context(), "account", raw)
						req, _ := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
						resp, err := e.doMediaRequest(refused, req)
						if resp != nil {
							resp.Body.Close()
						} else if provider != config.DebridTorBox || tc.status != 429 {
							t.Fatal(err)
						}
						// A different host has no pause of its own.
						if provider == config.DebridTorBox {
							s.f.pl.URL = "https://another.example/file"
						}
					} else {
						e.previewClient = refused
						if cost, _ := s.FillPreview(t.Context(), 0, testBlock); cost.Requests != 1 {
							t.Fatalf("first request: %+v", cost)
						}
					}
					a := e.svc.entries[0]
					cfg := a.config()
					cfg.Name = "new name"
					a.cfg.Store(&cfg)
					e.previewClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) { return previewAnswer(req, 500, ""), nil })}
					check := func(want int) {
						t.Helper()
						cost, err := s.FillPreview(t.Context(), 0, testBlock)
						if cost.Requests != want {
							t.Fatalf("got %+v, want %d requests: %v", cost, want, err)
						}
					}
					delay := 5 * time.Minute
					switch tc.after {
					case "601":
						delay = 601 * time.Second
					case "60":
						delay = time.Minute
					default:
						if provider == config.DebridTorBox && tc.status == 429 {
							delay = 67 * time.Minute
						}
					}
					time.Sleep(delay - 1)
					check(0)
					time.Sleep(time.Nanosecond)
					check(1)
					if tc.status == 429 {
						time.Sleep(2*time.Minute - 1)
						check(0)
						time.Sleep(time.Nanosecond)
					} else {
						time.Sleep(5 * time.Second)
					}
					check(1)
				})
			})
		}
	}
}

func TestPreviewSendGap(t *testing.T) {
	for _, tc := range []struct {
		name    string
		gap     time.Duration
		connect time.Duration
	}{
		{"server", 5 * time.Second, 0}, {"after 429", 2 * time.Minute, 0},
		{"slow dial", 5 * time.Second, 1500 * time.Millisecond}, {"cut off", 5 * time.Second, 1500 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := pacedFile(t, config.DebridRealDebrid)
				e := s.f.e
				start := time.Now()
				if tc.name == "after 429" {
					e.previewPace.refused(config.DebridRealDebrid, &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {"60"}}}, start.Add(-time.Minute))
				}
				var times []time.Time
				e.previewClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					times = append(times, time.Now())
					if len(times) == 1 {
						time.Sleep(tc.connect)
						if tc.name == "cut off" {
							e.previewGivesWay()
							return nil, req.Context().Err()
						}
					}
					if tc.name == "cut off" {
						return previewAnswer(req, 500, ""), nil
					}
					if (len(times) == 2) != (req.URL.Host == "other.example") {
						t.Errorf("wrong destination on send %d", len(times))
					}
					if len(times) == 1 {
						resp := previewAnswer(req, 302, "")
						// Time spent getting the redirect counts towards the gap.
						time.Sleep(time.Second)
						resp.Header.Set("Location", "https://other.example/file")
						return resp, nil
					}
					return previewAnswer(req, 500, ""), nil
				})}
				cost, err := s.FillPreview(t.Context(), 0, testBlock)
				if tc.name == "cut off" {
					if cost.Requests != 0 || len(times) != 1 || !errors.Is(err, context.Canceled) {
						t.Fatalf("interrupted dial: %+v %v", cost, err)
					}
				} else if cost.Requests != 2 || len(times) != 2 || times[1].Sub(start) != tc.connect+time.Second || time.Since(start) != tc.connect+time.Second {
					t.Fatalf("redirect: %+v %v, sends %v", cost, err, times)
				}
				if tc.name == "server" {
					a := e.svc.entries[0]
					cfg := a.config()
					cfg.Kind = config.DebridAllDebrid
					a.cfg.Store(&cfg)
				}
				for _, at := range []time.Duration{2 * time.Second, 4 * time.Second} {
					time.Sleep(time.Until(start.Add(at)))
					e.previewGivesWay()
					now := time.Now()
					c, err := s.FillPreview(t.Context(), 0, testBlock)
					if c.Requests != 0 || !time.Now().Equal(now) || core.SourceRetryAt(err) != start.Add(tc.gap) {
						t.Fatalf("during gap: %+v %v", c, err)
					}
				}
				before := len(times)
				time.Sleep(time.Until(start.Add(tc.gap)))
				s.FillPreview(t.Context(), 0, testBlock)
				if len(times) != before+1 || times[len(times)-1].Sub(start) != tc.gap {
					t.Fatalf("sends %v", times)
				}
			})
		})
	}
}

func TestPreviewTorBoxMinute(t *testing.T) {
	for _, tc := range []struct {
		name        string
		plays, hops int
		want        []int
	}{
		{"one request", 119, 1, []int{1, 0}},
		{"three redirects", 106, 4, []int{4, 4, 4, 2, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := pacedFile(t, config.DebridTorBox)
				e := s.f.e
				start := time.Now()
				h := &torBoxMediaHost{changed: make(chan struct{})}
				e.torBoxMedia.hosts = map[string]*torBoxMediaHost{"media.example": h}
				req, _ := http.NewRequestWithContext(t.Context(), "GET", s.f.pl.URL, nil)
				for range tc.plays {
					h.noteSent(req, start)
				}
				hops := 0
				e.previewClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					hops++
					if hops < tc.hops {
						resp := previewAnswer(req, 302, "")
						resp.Header.Set("Location", "/hop")
						return resp, nil
					}
					return previewAnswer(req, 500, ""), nil
				})}
				check := func(want int) {
					t.Helper()
					hops = 0
					cost, err := s.FillPreview(t.Context(), 0, testBlock)
					if cost.Requests != want || hops != want {
						t.Fatalf("after %v got %+v: %v, want %d", time.Since(start), cost, err, want)
					}
					if len(h.sent) != tc.plays || !h.next.IsZero() {
						t.Fatal("preview paced a play")
					}
				}
				for _, want := range tc.want {
					check(want)
					time.Sleep(previewGap)
				}
				time.Sleep(time.Until(start.Add(time.Minute)))
				check(tc.hops)
			})
		})
	}
}

// A play can take the pieces or room, or start a request while the
// redirect is on its way. Check again before following it.
func TestPreviewRecheckHop(t *testing.T) {
	for _, why := range []string{"request", "piece", "room", "link"} {
		t.Run(why, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := pacedFile(t, config.DebridRealDebrid)
				e := s.f.e
				asked := 0
				e.previewClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					asked++
					if asked > 1 {
						return previewAnswer(req, 500, ""), nil
					}
					resp := previewAnswer(req, 302, "")
					resp.Header.Set("Location", "https://other.example/hop")
					switch why {
					case "request":
						e.previewGivesWay()
					case "piece":
						s.f.bmu.Lock()
						s.f.mem.Add(0, make([]byte, testBlock))
						s.f.bmu.Unlock()
					case "room":
						e.cache.(*previewTestCache).busy.Store(true)
					case "link":
						s.f.markLinkExpired(s.f.gen)
					}
					return resp, nil
				})}
				start := time.Now()
				cost, err := s.FillPreview(t.Context(), 0, testBlock)
				if !time.Now().Equal(start) || cost.Requests != 1 || asked != 1 || e.rangeTraffic[fetchPreview].requests.Load() != 1 || !core.SourceRetryAt(err).IsZero() {
					t.Fatalf("charged %+v, sent %d, logged %d: %v", cost, asked, e.rangeTraffic[fetchPreview].requests.Load(), err)
				}
			})
		})
	}
}

// A refusal reaches other accounts of this service only. Neither the
// pause nor the permanent slower pace applies to any viewer.
func TestPreviewPaceIsolation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := pacedFile(t, config.DebridRealDebrid)
		e := s.f.e
		var requests int
		client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			requests++
			if requests == 1 {
				return previewAnswer(req, 429, "30"), nil
			}
			return previewAnswer(req, 500, ""), nil
		})}
		e.previewClient = client
		watch := func() {
			t.Helper()
			start := time.Now()
			req, _ := http.NewRequestWithContext(e.providerMediaContext(t.Context(), "account", s.f.pl.URL), http.MethodGet, s.f.pl.URL, nil)
			resp, err := e.doMediaRequest(client, req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if time.Since(start) != 0 {
				t.Fatal("play waited for a preview")
			}
		}
		watch()
		watch()
		cfg := e.svc.entries[0].config()
		cfg.ID = "second"
		a := newEntry(cfg, 1)
		a.p = &fakeProvider{}
		e.svc.entries = append(e.svc.entries, a)
		s.f.pl.Provider = cfg.ID
		if cost, _ := s.FillPreview(t.Context(), 0, testBlock); cost.Requests != 0 {
			t.Fatal("pause lost on a change of account")
		}
		cfg.Kind = config.DebridAllDebrid
		a.cfg.Store(&cfg)
		if cost, _ := s.FillPreview(t.Context(), 0, testBlock); cost.Requests != 1 {
			t.Fatal("unrelated service paused")
		}
		watch()
		if requests != 4 {
			t.Fatalf("got %d requests", requests)
		}
	})
}

// A refusal can arrive from a play already on the wire, while the preview
// is dialing or reading. Only a request already handed off counts.
func TestPreviewInFlight(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      int
		sent, other bool
	}{
		{"dial", 429, false, false}, {"reading", 503, true, false}, {"other", 429, true, true}, {"host full", 0, false, false}, {"play range", -1, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := pacedFile(t, config.DebridTorBox)
				e := s.f.e
				e.previewClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					trace := httptrace.ContextClientTrace(req.Context())
					if tc.sent {
						trace.GotConn(httptrace.GotConnInfo{})
					}
					if tc.status < 0 {
						s.f.delivery.begin(time.Now())
						defer s.f.delivery.end(time.Now())
					} else if tc.status == 0 {
						h := &torBoxMediaHost{changed: make(chan struct{})}
						e.torBoxMedia.hosts = map[string]*torBoxMediaHost{"media.example": h}
						for range 120 {
							h.noteSent(req, time.Now())
						}
					} else {
						key := config.DebridTorBox
						if tc.other {
							key = config.DebridRealDebrid
						}
						client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) { return previewAnswer(r, tc.status, "60"), nil })}
						ctx := context.WithValue(t.Context(), providerMediaKey{}, mediaRoute{key: key})
						play, _ := http.NewRequestWithContext(ctx, "GET", "https://media.example/play", nil)
						resp, err := e.doMediaRequest(client, play)
						if resp != nil {
							resp.Body.Close()
						} else if tc.status != 429 {
							t.Fatal(err)
						}
						if (req.Context().Err() == nil) != tc.other {
							t.Error("wrong service cancellation")
						}
					}
					if !tc.sent {
						trace.GotConn(httptrace.GotConnInfo{})
					}
					return nil, io.ErrUnexpectedEOF
				})}
				cost, err := s.FillPreview(t.Context(), 0, testBlock)
				if tc.status < 0 && core.SourceRetryAt(err) != time.Now().Add(time.Second) {
					t.Errorf("lost retry time at handoff: %v", err)
				}
				if (cost.Requests == 1) != tc.sent {
					t.Fatalf("cost %+v", cost)
				}
			})
		})
	}
}

// A range already on the wire cannot give the preview a cancellation
// signal at its start. Do not take bandwidth from it.
func TestPreviewPlayAlreadyFetching(t *testing.T) {
	for _, provider := range previewProviders {
		t.Run(provider, func(t *testing.T) {
			s := pacedFile(t, provider)
			f := s.f
			f.delivery.begin(time.Now())
			defer f.delivery.end(time.Now())
			f.e.previewClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				t.Error("dispatched beside an active range")
				return previewAnswer(req, 500, ""), nil
			})}
			now := time.Now()
			f.e.now = func() time.Time { return now }
			if cost, err := s.FillPreview(t.Context(), 0, testBlock); !errors.Is(err, core.ErrNotAvailable) || core.SourceRetryAt(err) != now.Add(time.Second) || cost.Requests != 0 {
				t.Fatalf("cost %+v, err %v", cost, err)
			}
		})
	}
}

// Move the engine clock without moving the wall clock. Both the gap
// between fetches and the slower pace after a refusal follow the engine.
func TestPreviewPaceClock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := pacedFile(t, config.DebridTorBox)
		e := s.f.e
		now := time.Now()
		e.now = func() time.Time { return now }
		e.previewClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return previewAnswer(req, 500, ""), nil
		})}
		check := func(want int) {
			t.Helper()
			start := time.Now()
			cost, err := s.FillPreview(t.Context(), 0, testBlock)
			if cost.Requests != want || !time.Now().Equal(start) {
				t.Fatalf("at %v got %+v after %v, want %d requests without waiting: %v", now, cost, time.Since(start), want, err)
			}
		}
		check(1)
		check(0) // the worker can do held work during the gap
		now = now.Add(previewGap)
		check(1)
		e.previewPace.refused(config.DebridTorBox, &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {"60"}}}, now)
		now = now.Add(time.Minute)
		check(1)
		now = now.Add(previewSlowGap - time.Nanosecond)
		check(0)
		now = now.Add(time.Nanosecond)
		check(1)
	})
}
