package livetv

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/transcode"
)

func TestConvertedBackupOrder(t *testing.T) {
	for _, kind := range []string{"temporary", "509 retry", "509 exhausted", "slow", "old refusal", "458", "same line", "full after", "full before"} {
		t.Run(kind, func(t *testing.T) {
			temporary := kind == "temporary" || kind == "509 retry"
			exhausted := kind == "509 exhausted"
			refused := !temporary && kind != "slow" && kind != "old refusal"
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				s := &Service{ctx: ctx, o: Options{Now: time.Now, Logger: slog.New(slog.DiscardHandler)}, inputRelay: inputRelay{host: "unused.test", grants: make(map[[32]byte]*inputGrant), bySess: make(map[*session]*inputGrant)}}
				s.history.s = s
				requests := 0
				s.o.HTTPClient = &http.Client{Transport: lifecycleTransport(func(r *http.Request) (*http.Response, error) {
					requests++
					status := 458
					if temporary || exhausted {
						status = 503
						if kind != "temporary" {
							status = 509
						}
						if requests > 1 && !exhausted {
							status = 200
						}
					}
					return &http.Response{StatusCode: status, Header: make(http.Header), Body: http.NoBody, Request: r}, nil
				})}
				ss := &session{}
				x := newStandbyTransport(ctx, s, ss)
				x.send(t, 150)
				if kind == "old refusal" {
					door := &s.inputRelay.door
					key := openingKey("channel", "a")
					_ = door.enter(ctx, key)
					door.failed(key, &TuneError{UpstreamStatus: 458})
					time.Sleep(time.Minute)
				}
				start := time.Now()
				dec := &providerBroadcastDecoder{frame: 40 * time.Millisecond}
				dec.decodedAt.Store(start.UnixNano())
				c := Channel{ID: "channel", Kind: "iptv", OwnerStreamSources: true}
				for _, id := range []string{"primary", "a", "b"} {
					c.StreamSources = append(c.StreamSources, StreamSource{ID: id, URL: "http://provider.test/" + id + ".ts", Enabled: true})
				}
				if kind == "509 retry" || exhausted {
					s.o.DB = standbyAccounts(t)
					c.SourceID = "account"
					c.StreamSources[0].AuthSourceID = "account"
					c.StreamSources[1].AuthSourceID = "account"
					limit := 2
					if exhausted {
						limit = 0
					}
					s.setSourceEntry("account", authEntry{limit: limit, at: start})
					release, err := s.acquireProviderInput(ctx, "account", "primary", limit)
					if err != nil {
						t.Fatal(err)
					}
					defer release()
				}
				if kind == "same line" {
					s.o.DB = standbyAccounts(t)
					s.setSourceEntry("account", authEntry{limit: 1, at: start})
					c.StreamSources[1].AuthSourceID = "account"
					c.StreamSources[2].AuthSourceID = "account"
				}
				if kind == "full after" || kind == "full before" {
					s.o.DB = standbyAccounts(t)
					s.setSourceEntry("account", authEntry{limit: 1, at: start})
					release, err := s.acquireProviderInput(ctx, "account", "occupied", 1)
					if err != nil {
						t.Fatal(err)
					}
					defer release()
					if kind == "full after" {
						c.StreamSources[2].AuthSourceID = "account"
					} else {
						c.StreamSources = slices.Insert(c.StreamSources, 1, StreamSource{ID: "busy", Enabled: true, AuthSourceID: "account", URL: "http://provider.test/busy.ts"})
					}
				}
				if refused {
					l := &hlsList{target: 2 * time.Second, advancedAt: start.Add(-12 * time.Second), fetchedAt: start, stalled: true}
					hls := &hlsInput{g: x.reader.g, lists: map[string]*hlsList{"primary": l}}
					h, due := hls.healthLocked(start)
					hls.g.snap.Store(&healthSnap{h: h, due: due})
					dec.decodedAt.Store(start.Add(-12 * time.Second).UnixNano())
				}
				p := &providerBroadcastPlanner{s: s, channel: c, ladder: newSteadyLadder(), format: transcode.RawFormat{Width: 640, Height: 360, FPSNum: 25, FPSDen: 1, Channels: 2, SampleRate: 48000, PixelFormat: "yuv420p"}, attempt: &steadyAttempt{src: c.StreamSources[0], link: &steadyLink{ss: ss}, decoder: dec}}
				defer func() { cancel(); synctest.Wait(); p.standby.close(s) }()
				chosen := ""
				var at time.Duration
				asks := map[string]int{}
				p.retry = func() { chosen = p.ladder.next; at = time.Since(start) }
				p.runner = &broadcastFakeRunner{decoder: func(_ context.Context, req transcode.DecoderRequest) (transcode.Decoder, error) {
					var grant *inputGrant
					id := ""
					s.inputRelay.mu.Lock()
					for link, g := range s.inputRelay.bySess {
						if link.info.ID == req.SessionID {
							grant = g
							id = link.inputSource.ID
						}
					}
					s.inputRelay.mu.Unlock()
					asks[id]++
					d := &standbyFirstFrame{}
					if id == "a" && (temporary || exhausted) {
						if kind != "temporary" && grant.source != "account" {
							t.Error("509 requires a provider account")
						}
						return &lineDecoder{open: func(ctx context.Context) error {
							fetch, stop := context.WithCancel(ctx)
							defer stop()
							res, err := s.fetchRelayUpstream(fetch, stop, grant, "http://provider.test/a.ts", &http.Request{}, false)
							if res != nil {
								res.Body.Close()
							}
							return err
						}}, nil
					}
					if id == "a" {
						if refused {
							fetch, stop := context.WithCancel(ctx)
							defer stop()
							grant.admitting.Store(true)
							res, _ := s.fetchRelayUpstream(fetch, stop, grant, "http://provider.test/a.ts", &http.Request{}, false)
							if res != nil {
								res.Body.Close()
							}
							if kind == "full after" || kind == "same line" {
								d.delay = time.Hour
							} else {
								d.closed = true
							}
						} else {
							d.delay = 6 * time.Second
						}
					} else if !refused {
						d.delay = time.Hour
					}
					return d, nil
				}}
				go p.watchStandby(ctx)
				time.Sleep(30 * time.Second)
				synctest.Wait()
				if temporary && (requests != 2 || at > 3500*time.Millisecond) {
					t.Errorf("temporary refusal: requests %d at %v", requests, at)
				}
				t.Logf("selected %q at %v, decoder opens %v, requests %d", chosen, at, asks, requests)
				if exhausted {
					if chosen != "b" || requests != 3 || at < 4*time.Second || at > 5500*time.Millisecond || asks["a"] != 1 || asks["b"] != 1 {
						t.Error("failed to advance to next standby after last 509")
					}
					return
				}
				if kind == "same line" && at > 2*time.Second {
					t.Errorf("waited %v to advance after the same-line 458", at)
				}
				if kind == "full after" {
					if chosen != "a" || at > 2*time.Second {
						t.Error("kept refused decoder despite no free alternative")
					}
					return
				}
				if refused && (chosen != "b" || asks["a"] != 1 || asks["b"] != 1) || !refused && (chosen != "a" || at > 12750*time.Millisecond || asks["a"] != 1 || asks["b"] != 0) {
					t.Error("missed usable input")
				}
			})
		})
	}
}

// Pause a race after reading the tap references but before reserving a line.
type pauseAccountLookup struct {
	context.Context
	once           sync.Once
	paused, resume chan struct{}
}

func (p *pauseAccountLookup) Value(key any) any {
	if _, ok := key.(exportSourcesKey); ok {
		p.once.Do(func() { close(p.paused); <-p.resume })
	}
	return p.Context.Value(key)
}

func TestStandbyBeforeParallelReplacement(t *testing.T) {
	for _, tc := range []struct {
		name         string
		limit        int
		backup, race bool
	}{
		{"probing", 2, true, false}, {"transition", 2, true, false}, {"installed", 2, true, false}, {"recovered", 2, true, false}, {"copied", 2, true, true}, {"last place", 2, true, false}, {"unknown limit", 0, true, false}, {"extra place", 3, true, true}, {"no backup", 2, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				s := &Service{ctx: ctx, o: Options{Now: time.Now, Logger: slog.New(slog.DiscardHandler), HTTPClient: &http.Client{Transport: lifecycleTransport(func(*http.Request) (*http.Response, error) { return nil, io.EOF })}}, inputRelay: inputRelay{host: "unused.test", grants: make(map[[32]byte]*inputGrant), bySess: make(map[*session]*inputGrant)}}
				s.history.s = s
				s.o.DB = standbyAccounts(t)
				s.setSourceEntry("account", authEntry{limit: tc.limit, at: time.Now()})
				src := StreamSource{ID: "primary", URL: "http://provider.test/primary.ts", Enabled: true, AuthSourceID: "account"}
				c := Channel{ID: "channel", SourceID: "account", Kind: "iptv", StreamSources: []StreamSource{src}}
				if tc.backup {
					c.StreamSources = append(c.StreamSources, StreamSource{ID: "backup", URL: "http://provider.test/good.ts", Enabled: true, AuthSourceID: "account"})
				}
				ss := &session{ctx: t.Context(), info: SessionInfo{ID: tc.name, Channel: c}, inputSource: src, inputURL: src.URL}
				x := newStandbyTransport(ctx, s, ss)
				if err := s.grantSteadyInput(ss, src, nil); err != nil {
					t.Fatal(err)
				}
				defer s.revokeInput(ss)
				g := s.sessionGrant(ss)
				defer func() { cancel(); synctest.Wait() }()
				tap := x.tap
				tap.reg = &s.inputRelay.taps
				tap.rawURL = src.URL
				tap.refs = map[*inputGrant]struct{}{g: {}}
				x.reader.g = g
				x.send(t, 25)
				race := func() bool {
					got := s.startTapRace(tap, tapStallDecision{lastData: tap.lastData})
					synctest.Wait()
					return got
				}
				if tc.name != "copied" {
					dec := &providerBroadcastDecoder{frame: 40 * time.Millisecond}
					dec.decodedAt.Store(time.Now().UnixNano())
					attempt := func() *steadyAttempt { return &steadyAttempt{src: src, link: &steadyLink{ss: ss}, decoder: dec} }
					p := &providerBroadcastPlanner{s: s, channel: c, ladder: newSteadyLadder(), attempt: attempt(), format: transcode.RawFormat{Width: 640, Height: 360, FPSNum: 25, FPSDen: 1, Channels: 2, SampleRate: 48000, PixelFormat: "yuv420p"}}
					asks := 0
					p.runner = &broadcastFakeRunner{decoder: func(context.Context, transcode.DecoderRequest) (transcode.Decoder, error) {
						asks++
						return &standbyFirstFrame{closed: true}, nil
					}}
					if tc.name == "probing" {
						s.setInputAdmission(ss, true)
						if race() {
							t.Fatal("last line used during probe")
						}
						return
					}
					if tc.name == "transition" {
						pause := &pauseAccountLookup{Context: g.ctx, paused: make(chan struct{}), resume: make(chan struct{})}
						g.ctx = pause
						result := make(chan bool, 1)
						go func() { result <- s.startTapRace(tap, tapStallDecision{lastData: tap.lastData}) }()
						<-pause.paused
						p.attempt.decoder = p.wrap(ctx, src, p.attempt.link, &standbyFirstFrame{}, time.Second)
						defer p.attempt.decoder.cancel()
						close(pause.resume)
						if <-result {
							t.Fatal("stale race claimed last line")
						}
						return
					}
					if tc.name == "installed" {
						p.attempt.decoder = p.wrap(ctx, src, p.attempt.link, &standbyFirstFrame{}, time.Second)
						defer p.attempt.decoder.cancel()
						if race() {
							t.Fatal("parallel replacement took last line before watcher tick")
						}
						return
					}
					go p.watchStandby(ctx)
					time.Sleep(300 * time.Millisecond)
					synctest.Wait()
					if tc.name == "recovered" {
						time.Sleep(15 * time.Second)
						synctest.Wait()
						if asks != 1 || !race() {
							t.Fatalf("failed backup did not release place, calls %d", asks)
						}
						p.mu.Lock()
						p.attempt = attempt()
						p.mu.Unlock()
						for range 12 {
							x.send(t, 5)
							dec.decodedAt.Store(time.Now().UnixNano())
							dec.realPairs.Add(5)
							time.Sleep(200 * time.Millisecond)
						}
						synctest.Wait()
					}
				}
				if got := race(); got != tc.race {
					t.Errorf("parallel primary %t, want %t", got, tc.race)
				}
			})
		})
	}
}
