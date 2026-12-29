package debrid

import (
	"context"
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
	synctest.Test(t, func(t *testing.T) {
		s := pacedFile(t, config.DebridRealDebrid)
		e := s.f.e
		var times []time.Time
		e.previewClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			times = append(times, time.Now())
			if len(times) == 1 {
				resp := previewAnswer(req, 302, "")
				resp.Header.Set("Location", "https://other.example/file")
				return resp, nil
			}
			return previewAnswer(req, 500, ""), nil
		})}
		s.FillPreview(t.Context(), 0, testBlock)
		a := e.svc.entries[0]
		cfg := a.config()
		cfg.Kind = config.DebridAllDebrid
		a.cfg.Store(&cfg)
		s.FillPreview(t.Context(), 0, testBlock)
		if len(times) != 3 || times[1].Sub(times[0]) != 5*time.Second || times[2].Sub(times[1]) != 5*time.Second {
			t.Fatalf("sends %v", times)
		}
	})
}

func TestPreviewTorBoxMinute(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := pacedFile(t, config.DebridTorBox)
		e := s.f.e
		now := time.Now()
		e.now = func() time.Time { return now }
		h := &torBoxMediaHost{changed: make(chan struct{})}
		e.torBoxMedia.hosts = map[string]*torBoxMediaHost{"media.example": h}
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, s.f.pl.URL, nil)
		for range 119 {
			h.noteSent(req, now)
		}
		e.previewClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) { return previewAnswer(req, 500, ""), nil })}
		for _, tc := range []struct {
			wait time.Duration
			want int
		}{{0, 1}, {5 * time.Second, 0}, {55 * time.Second, 1}} {
			now = now.Add(tc.wait)
			cost, err := s.FillPreview(t.Context(), 0, testBlock)
			if cost.Requests != tc.want {
				t.Fatalf("after %v got %+v: %v", tc.wait, cost, err)
			}
			if len(h.sent) != 119 || !h.next.IsZero() {
				t.Fatal("preview paced a play")
			}
		}
	})
}

// During a redirect gap the play can take the bytes or the room, or start
// its own request. None of these cases may spend another request.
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
					return resp, nil
				})}
				done := make(chan int, 1)
				go func() { cost, _ := s.FillPreview(t.Context(), 0, testBlock); done <- cost.Requests }()
				synctest.Wait()
				start := time.Now()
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
				if got := <-done; got != 1 || asked != 1 || e.rangeTraffic[fetchPreview].requests.Load() != 1 {
					t.Fatalf("%d charged, %d sent, %d logged", got, asked, e.rangeTraffic[fetchPreview].requests.Load())
				}
				if why == "request" && time.Since(start) != 0 {
					t.Fatal("play waited out the gap")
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
				cost, _ := s.FillPreview(t.Context(), 0, testBlock)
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
			if cost, err := s.FillPreview(t.Context(), 0, testBlock); err != core.ErrNotAvailable || cost.Requests != 0 {
				t.Fatalf("cost %+v, err %v", cost, err)
			}
		})
	}
}

// Move the engine clock without moving the wall clock. Both the gap
// between sends and the slower pace after a refusal follow the engine.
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
