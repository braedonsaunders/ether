package livetv

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestOnePressWaitsForReturningProvider(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		inputs, away, want       int
		second, link, deny, slow bool
	}{
		{name: "mixed caps", inputs: 2, away: 90, want: 4},
		{name: "509 extra", inputs: 1, away: 90, want: 2},
		{name: "unlimited failure", inputs: 1, away: 90, want: 3},
		{name: "default", inputs: 1, away: 5, want: 4},
		{name: "unlimited", inputs: 1, away: 90, want: 3},
		{name: "dropped", inputs: 1, away: 5, want: 3},
		{name: "text then 503", inputs: 1, away: 10, want: 4},
		{name: "broadcast", inputs: 1, away: 90, want: 4},
		{name: "healthy", inputs: 1, want: 1},
		{name: "third attempt", inputs: 1, away: 5, want: 3},
		{name: "ten", inputs: 1, away: 10, want: 4},
		{name: "two third attempt", inputs: 2, away: 5, want: 3},
		{name: "two ten", inputs: 2, away: 10, want: 4},
		{name: "never", inputs: 2, away: 90, want: 4},
		{name: "another viewer", inputs: 1, away: 90, want: 2, second: true},
		{name: "forbidden backup", inputs: 2, away: 90, want: 4, deny: true},
		{name: "mixed recovery", inputs: 2, away: 1, want: 2, deny: true},
		{name: "missing backup", inputs: 2, away: 1, want: 2, deny: true},
		{name: "link", inputs: 1, away: 10, want: 1, link: true},
		{name: "slow last", inputs: 1, away: 90, want: 4, slow: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var calls [2]atomic.Int32
			var began atomic.Int64
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/media.ts" {
					w.Write(makeValidTSPacket())
					return
				}
				i := int(r.URL.Path[1] - '0')
				n := calls[i].Add(1)
				if tc.name == "509 extra" && n == 2 {
					w.WriteHeader(509)
					return
				}
				if tc.name == "text then 503" && n == 1 {
					fmt.Fprint(w, "Too many connections")
					return
				}
				if tc.name == "dropped" && n < 3 {
					panic(http.ErrAbortHandler)
				}
				if tc.deny && i == 1 {
					if tc.name == "missing backup" {
						w.WriteHeader(404)
					} else {
						w.WriteHeader(403)
					}
					return
				}
				if tc.slow && n == 4 {
					time.Sleep(2500 * time.Millisecond)
				}
				if tc.away > 10 || tc.link || int(n) < tc.want {
					w.WriteHeader(503)
					return
				}
				fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\nmedia.ts\n")
			}))
			t.Cleanup(up.Close)
			s := testService(t, Options{HTTPClient: up.Client()})
			c := Channel{ID: "c", Name: "News", Number: "1", Kind: "iptv", Enabled: true, Screens: &ChannelScreens{NoSignal: "error"}, OwnerStreamSources: true}
			if tc.name == "broadcast" || tc.name == "default" {
				c.Screens = nil
			}
			for i := range tc.inputs {
				id := fmt.Sprintf("in%d", i)
				if _, err := s.ImportSource(t.Context(), Source{ID: id, Name: id, Playlist: "#EXTM3U\n#EXTINF:-1,News\n" + up.URL + fmt.Sprintf("/%d\n", i)}); err != nil {
					t.Fatal(err)
				}
				entry, err := s.sourceEntry(t.Context(), id)
				if err != nil {
					t.Fatal(err)
				}
				if !strings.HasPrefix(tc.name, "unlimited") && !(tc.name == "mixed caps" && i == 1) {
					entry.limit = 1
				}
				s.setSourceEntry(id, entry)
				c.StreamSources = append(c.StreamSources, StreamSource{ID: id, AuthSourceID: id, URL: fmt.Sprintf("%s/%d", up.URL, i), Enabled: true, Priority: i})
			}
			c, err := s.SaveChannel(t.Context(), c)
			if err != nil {
				t.Fatal(err)
			}
			caps := core.ClientCaps{}
			if tc.link {
				caps.Protocol = "xtream"
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			tune := func(id int64) error { _, err := s.Tune(ctx, &core.User{ID: id}, c.ID, caps); return err }
			began.Store(time.Now().UnixNano())

			other := make(chan error, 1)
			if tc.second {
				time.AfterFunc(time.Second, func() { other <- tune(2) })
			}
			err = tune(1)
			elapsed := time.Since(time.Unix(0, began.Load()))
			if tc.second {
				if e := <-other; e == nil {
					t.Error("other viewer unexpectedly started")
				}
			}
			plays := tc.away <= 10 && !tc.link
			if plays != (err == nil) {
				t.Errorf("after %v: %v", elapsed, err)
			}

			for i, src := range c.StreamSources {
				n := calls[i].Load()
				want := tc.want
				if tc.name == "mixed caps" && i == 1 {
					want = 3
				}
				if tc.deny && i == 1 {
					want = 1
				} else if plays && i == 1 {
					want--
				}
				if int(n) != want {
					t.Errorf("input %s: %d calls want %d", src.ID, n, want)
				}
				if failures := s.sourceStatus(c.ID, src).Failures; failures > 1 && !tc.second {
					t.Errorf("input %s: %d failures for one press", src.ID, failures)
				}
			}

			t.Logf("after %v: %v, calls %d/%d", elapsed, err, calls[0].Load(), calls[1].Load())
		})
	}
}

// Measure the round boundaries on a held clock, including the time spent
// waiting for a reply and the difference between connection and probe timeouts.
func TestOnlyDroppedStartsGetAnotherRound(t *testing.T) {
	for _, tc := range []struct {
		err   error
		retry bool
	}{
		{Diagnose("upstream_headers", syscall.ECONNREFUSED), true},
		{Diagnose("upstream_headers", syscall.ECONNRESET), true},
		{Diagnose("upstream_headers", io.EOF), true},
		{Diagnose("upstream_headers", context.DeadlineExceeded), true},
		{Diagnose("probe", context.DeadlineExceeded), false},
		{ErrProviderAccountInactive, false}, {ErrProviderBusy, false}, {errRelayUnsupported, false},
		{providerResponseError(401), false}, {providerResponseError(403), false}, {providerResponseError(404), false},
		{providerResponseError(429), false}, {providerResponseError(458), false}, {providerResponseError(469), false},
		{providerResponseError(509), false}, {providerResponseError(501), true},
		{providerResponseError(500), true}, {providerResponseError(502), true}, {providerResponseError(503), true}, {providerResponseError(504), true},
	} {
		synctest.Test(t, func(t *testing.T) {
			s := &Service{}
			ss := &session{tuneStartedAt: time.Now()}
			var starts []time.Duration
			err := &TuneError{Inputs: []TuneInputFailure{{Input: "one", retryAfter: 0}, {Input: "two", retryAfter: 0}}}
			got := s.startWhenOpen(t.Context(), ss, func() error {
				for _, input := range []string{"one", "two"} {
					if e := s.inputRelay.door.enterAfter(t.Context(), openingKey("", input), len(starts)); e != nil {
						t.Fatal(e)
					}
				}
				starts = append(starts, time.Since(ss.tuneStartedAt))
				if connectionLost(Diagnose("source_start", tc.err)) {
					for i := range err.Inputs {
						err.Inputs[i].retryAfter = len(starts)
					}
				}
				time.Sleep(250 * time.Millisecond)
				return err
			})
			want := []time.Duration{0}
			if tc.retry {
				want = append(want, 2*time.Second, 4*time.Second, 10500*time.Millisecond)
			}
			if got != err || !slices.Equal(starts, want) {
				t.Errorf("%v: starts %v, want %v, returned %v", tc.err, starts, want, got)
			}
		})
	}
}

func TestIndependentOpening(t *testing.T) {
	for _, mode := range []string{"normal", "link", "library", "encoder", "after failure"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var s Service
				base := time.Now()
				c := Channel{ID: "c", Kind: "iptv"}
				if mode == "library" {
					c.Kind = "virtual"
				}
				a := &session{tuneStartedAt: base, info: SessionInfo{Channel: c}}
				b := &session{tuneStartedAt: base.Add(time.Second), info: SessionInfo{Channel: c}}
				if mode == "link" {
					b.caps.Protocol = "xtream"
				}
				lost := providerResponseError(503)
				lost.Inputs = []TuneInputFailure{{Input: "one", retryAfter: 1}}
				result := make(chan error, 1)
				go func() {
					result <- s.startWhenOpen(t.Context(), a, func() error {
						if mode == "after failure" {
							if time.Now() == base {
								_ = s.inputRelay.door.enter(t.Context(), openingKey("c", "one"))
								return lost
							}
							return errSteadyRefused
						}
						time.Sleep(13 * time.Second)
						if mode == "encoder" {
							return errSteadyRefused
						}
						return nil
					})
				}()
				time.Sleep(time.Second)
				var started time.Duration
				err := s.startWhenOpen(t.Context(), b, func() error {
					started = time.Since(base)
					return nil
				})
				want := time.Second
				if err != nil || started != want {
					t.Errorf("second viewer at %v want %v: %v", started, want, err)
				}
				<-result
			})
		})
	}
}
func TestImportedChannelOpening(t *testing.T) {
	for _, mode := range []string{"return", "cancel", "switch", "uncapped cancel", "uncapped switch", "late switch", "hourly", "long gap", "long gap 60", "slow refusal"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			first := make(chan struct{})
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/media.ts" {
					w.Write(makeValidTSPacket())
					return
				}
				if r.URL.Path == "/a" {
					n := calls.Add(1)
					if n == 1 {
						if mode == "slow refusal" {
							time.Sleep(5100 * time.Millisecond)
						}
						close(first)
					}
					if mode != "return" || n < 4 {
						w.WriteHeader(503)
						return
					}
				}
				fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\nmedia.ts\n")
			}))
			t.Cleanup(up.Close)
			s := testService(t, Options{HTTPClient: up.Client()})
			limit := 1
			if strings.HasPrefix(mode, "uncapped") {
				limit = 0
			}
			hour, gap := 0, 0
			if mode == "slow refusal" {
				gap = 5
			}
			if mode == "hourly" {
				hour = 2
			}
			if strings.HasPrefix(mode, "long gap") {
				gap = 20
				if mode == "long gap 60" {
					gap = 60
				}
			}
			_, err := s.ImportSource(t.Context(), Source{ID: "in", Name: "Source", TunesPerHour: hour, TuneGapSeconds: gap, MaxConnections: limit, Playlist: "#EXTM3U\n#EXTINF:-1 tvg-id=\"a\",A\n" + up.URL + "/a\n#EXTINF:-1 tvg-id=\"b\",B\n" + up.URL + "/b\n"})
			if err != nil {
				t.Fatal(err)
			}
			cs, err := s.Channels(t.Context())
			if err != nil || len(cs) != 2 {
				t.Fatal(len(cs), err)
			}
			if cs[0].Name != "A" {
				cs[0], cs[1] = cs[1], cs[0]
			}
			caps := core.ClientCaps{ClientID: "screen"}
			user := &core.User{ID: 1, IsOwner: true}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			var ended time.Time
			go func() { _, err := s.Tune(ctx, user, cs[0].ID, caps); ended = time.Now(); done <- err }()
			if mode == "return" {
				if err := <-done; err != nil || calls.Load() != 4 {
					t.Fatalf("calls %d: %v", calls.Load(), err)
				}
				return
			}
			select {
			case <-first:
			case err := <-done:
				t.Fatal(err)
			}
			if strings.HasPrefix(mode, "long gap") {
				if e := <-done; e == nil || calls.Load() != 1 {
					t.Fatalf("long gap: %d, %v", calls.Load(), e)
				}
				return
			}
			if mode == "hourly" || mode == "late switch" {
				time.Sleep(2 * time.Second)
			}
			time.Sleep(250 * time.Millisecond)
			if strings.HasSuffix(mode, "cancel") {
				cancel()
			}
			now := time.Now()
			before := calls.Load()
			_, err = s.Tune(t.Context(), user, cs[1].ID, caps)
			elapsed := time.Since(now)
			prior := <-done
			t.Logf("switch %v, first ended %v, calls %d/%d", elapsed, ended.Sub(now), before, calls.Load())
			if mode == "slow refusal" && calls.Load() != 1 {
				t.Errorf("slow refusal took %d openings, want one", calls.Load())
			}
			if err != nil || prior == nil || calls.Load() != before {
				t.Errorf("previous %v, next %v, calls %d/%d", prior, err, before, calls.Load())
			}
		})
	}
}
func TestCountedOpeningMinute(t *testing.T) {
	for _, second := range []string{"none", "normal", "link"} {
		t.Run(second, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var s Service
				d := &s.inputRelay.door
				base := time.Now()
				key := openingKey("c", "one")
				var opened []time.Duration
				press := func(id string) {
					ss := &session{info: SessionInfo{ID: id, Channel: Channel{ID: "c"}}, tuneStartedAt: time.Now()}
					if id == "link" {
						ss.caps.Protocol = "xtream"
					}
					_ = s.startWhenOpen(t.Context(), ss, func() error {
						r, _ := d.retries.Load(id)
						retry, _ := r.(openingRetry)
						if err := d.enterAfter(t.Context(), key, retry.after); err != nil {
							return err
						}
						opened = append(opened, time.Since(base))
						lost := providerResponseError(503)
						lost.Inputs = []TuneInputFailure{{Input: "one", retryAfter: retry.after + 1}}
						d.failed(key, lost)
						return lost
					})
				}
				if second != "none" {
					go press("first")
					time.Sleep(time.Second)
					press(second)
					synctest.Wait()
					time.Sleep(12 * time.Second)
					if !slices.Equal(opened, []time.Duration{0, 2 * time.Second}) {
						t.Fatalf("second press %v", opened)
					}
					return
				}
				press("first")
				for time.Since(base) < time.Minute {
					press("again")
					time.Sleep(100 * time.Millisecond)
				}
				var minute []time.Duration
				for _, v := range opened {
					if v < time.Minute {
						minute = append(minute, v)
					}
				}
				want := []time.Duration{0, 2 * time.Second, 4 * time.Second, 10500 * time.Millisecond, 12500 * time.Millisecond, 27500 * time.Millisecond, 42500 * time.Millisecond, 57500 * time.Millisecond}
				if !slices.Equal(minute, want) {
					t.Fatalf("first minute %v", minute)
				}
			})
		})
	}
}

// A probe reads the returned root before the relay reloads it on the same grant.
func TestOpeningRetryEndsAtRoot(t *testing.T) {
	for _, master := range []bool{false, true} {
		for _, down := range []time.Duration{3 * time.Second, 8 * time.Second} {
			t.Run(fmt.Sprintf("master=%v/%v", master, down), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					const raw = "http://provider.invalid/root.m3u8"
					base := time.Now()
					var reads int
					client := &http.Client{Transport: lifecycleTransport(func(req *http.Request) (*http.Response, error) {
						reads++
						body := "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\nmedia.ts\n"
						if master {
							body = "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1500000\nmedia.m3u8\n"
						}
						return &http.Response{StatusCode: 200, Header: http.Header{}, Request: req, Body: io.NopCloser(strings.NewReader(body))}, nil
					})}
					s := &Service{o: Options{HTTPClient: client}}
					ss := &session{tuneStartedAt: base, info: SessionInfo{ID: "viewer", Channel: Channel{ID: "c"}}}
					d := &s.inputRelay.door
					err := s.startWhenOpen(t.Context(), ss, func() error {
						v, _ := d.retries.Load(ss.info.ID)
						r, _ := v.(openingRetry)
						if time.Since(base) < down {
							if e := d.enterAfter(t.Context(), openingKey("c", "one"), r.after); e != nil {
								return e
							}
							failed := providerResponseError(503)
							failed.Inputs = []TuneInputFailure{{Input: "one", retryAfter: r.after + 1}}
							return failed
						}
						g := &inputGrant{histChannel: "c", histSrc: StreamSource{ID: "one"}, headers: http.Header{}}
						g.retryAfter.Store(int32(r.after))
						for range 2 {
							ctx, cancel := context.WithCancel(t.Context())
							res, e := s.fetchRelayUpstream(ctx, cancel, g, raw, &http.Request{}, false)
							if e != nil {
								cancel()
								return e
							}
							_, e = io.ReadAll(res.Body)
							res.Body.Close()
							cancel()
							if e != nil {
								return e
							}
							g.hlsState()
						}
						return nil
					})
					if err != nil || reads != 2 {
						t.Fatalf("root reads %d: %v", reads, err)
					}
				})
			})
		}
	}
}
