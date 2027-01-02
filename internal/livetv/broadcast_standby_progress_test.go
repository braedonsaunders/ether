package livetv

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// Feed generated transport packets through the real splicer, ring and reader.
// The health snapshot, including the learned limit, comes only from the tap.
type standbyTransport struct {
	tap    *upstreamTap
	reader *tapReader
	gen    tsGen
}

func newStandbyTransport(ctx context.Context, s *Service, ss *session) *standbyTransport {
	g := &inputGrant{ctx: ctx}
	s.inputRelay.health.Store(ss, g)
	rd := &tapReader{g: g}
	tap := &upstreamTap{svc: s, ctx: ctx, body: io.NopCloser(bytes.NewReader(nil)), ts: newTSSplicer(),
		refs: map[*inputGrant]struct{}{g: {}}, active: map[*tapReader]struct{}{rd: {}}, ring: make([]byte, tsPacket*4096), epochStart: time.Now()}
	tap.cond = sync.NewCond(&tap.mu)
	return &standbyTransport{tap, rd, tsGen{cc: map[int]byte{}, gop: 25, dts: tsClockHz}}
}

func (x *standbyTransport) supply(t *testing.T, n int) {
	var data []byte
	for range n {
		data = append(data, x.gen.next()...)
	}
	if err := x.tap.fillTS(bytes.NewReader(data)); err != io.EOF {
		t.Fatal(err)
	}
}

func (x *standbyTransport) send(t *testing.T, n int) {
	x.supply(t, n)
	x.consume(t, x.tap.written)
}

func (x *standbyTransport) consume(t *testing.T, end int64) int64 {
	t.Helper()
	start := x.reader.off
	var buf [tsPacket * 128]byte
	for x.reader.off < end {
		n, _, err := x.tap.readAs(t.Context(), x.reader, x.reader.off, buf[:min(int64(len(buf)), end-x.reader.off)])
		if err != nil || n == 0 {
			t.Fatalf("tap read %d: %v", n, err)
		}
	}
	x.tap.mu.Lock()
	x.tap.publishLocked()
	x.tap.mu.Unlock()
	return x.tap.picturesLocked(start, x.reader.off)
}

func TestStandbyLearnsOnlySuppliedMedia(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &Service{ctx: t.Context(), o: Options{Now: time.Now, Logger: slog.New(slog.DiscardHandler)}}
		x := newStandbyTransport(t.Context(), s, &session{})
		x.send(t, 25)
		for range 3 {
			time.Sleep(6 * time.Second)
			x.gen.dts += 6 * tsClockHz
			x.send(t, 1)
			t.Logf("after missing 6s: threshold %v, media clock %d", x.tap.stallAfter, x.tap.ts.clock)
		}
		if x.tap.stallAfter > tapStallAfter {
			t.Fatalf("missing time taught %s", x.tap.stallAfter)
		}
	})
}

type standbyFirstFrame struct {
	standbyTestDecoder
	delay time.Duration
}

func (d *standbyFirstFrame) Next(ctx context.Context) (transcode.RawFrame, error) {
	if d.delay > 0 {
		select {
		case <-ctx.Done():
			return transcode.RawFrame{}, ctx.Err()
		case <-time.After(d.delay):
		}
		d.delay = 0
	}
	return d.standbyTestDecoder.Next(ctx)
}

func mergedPluginInput(t *testing.T, targetID string, donor Channel) StreamSource {
	t.Helper()
	rule := compileSingleOwnerGroupBestEffort(OwnerGroup{Match: "any", Rules: []OwnerGroupRule{{Field: "name", Op: "startsWith", Value: "Local"}}}, nil)
	plan := planChannelMerge(&Channel{ID: targetID, Kind: "iptv"}, []Channel{donor}, rule, nil, func(string, StreamSource) int { return 0 })
	for _, c := range plan.candidates {
		if c.included && c.input.MergedFrom == donor.ID {
			return c.input
		}
	}
	t.Fatal("missing donor in merge plan")
	return StreamSource{}
}

func TestStandbyProgress(t *testing.T) {
	for _, kind := range []string{"healthy", "silent", "failed", "slow", "all silent", "all failed", "recording", "recovered", "no backup", "sole slow", "burst2", "burst4", "burst6", "503", "HLS busy", "HLS full", "plugin busy", "busy last", "frees later", "shared slot", "shared holder", "both held", "joins later", "plugin joins", "plugin full", "plugin expires", "plugin rotates", "plugin donor", "plugin merged", "plugin original", "plugin unrelated", "plugin stale", "earlier busy", "half rate", "two fps", "no picture", "sound stopped", "lingering", "silence2", "silence4", "reserve2", "reserve4", "press viewer", "press recording", "press chosen", "press recorded", "press stalls"} {
		t.Run(kind, func(t *testing.T) {
			press := strings.HasPrefix(kind, "press ")
			var times []time.Duration
			info := core.MediaInfo{Streams: []core.StreamInfo{{Type: "video", FrameRate: 2, Width: 64, Height: 36}}}
			shape := steadyShapeFor(&info)
			if kind == "two fps" {
				times = standbyTwoFPS(t, shape.format)
			}
			burst := map[string]int{"burst2": 2, "burst4": 4, "burst6": 6}[kind]
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				s := &Service{ctx: ctx, o: Options{Now: time.Now, Logger: slog.New(slog.DiscardHandler)}, inputRelay: inputRelay{host: "unused.test", grants: make(map[[32]byte]*inputGrant), bySess: make(map[*session]*inputGrant)}}
				s.history.s = s
				var log bytes.Buffer
				s.o.Logger = slog.New(slog.NewTextHandler(&log, nil))
				primary := StreamSource{ID: "primary", URL: "http://provider.test/primary.ts", Enabled: true}
				a := StreamSource{ID: "a", URL: "http://provider.test/a.m3u8", Enabled: true, Priority: 1}
				b := StreamSource{ID: "b", URL: "http://provider.test/b.ts", Enabled: true, Priority: 2}
				ss := &session{}
				x := newStandbyTransport(ctx, s, ss)
				if burst != 0 {
					x.send(t, 25*burst)
				} else {
					for range 4 {
						x.send(t, 150)
						time.Sleep(6 * time.Second)
					}
					x.send(t, 150)
					h, _ := s.inputHealth(ss)
					if h.pictureThreshold() < tapStallMax {
						t.Fatalf("burst limit %v", h.pictureThreshold())
					}
				}
				delay := map[string]int{"silence2": 2, "silence4": 4, "reserve2": 2, "reserve4": 4}[kind]
				var reserve time.Duration
				if strings.HasPrefix(kind, "reserve") {
					x.supply(t, 30)
					x.consume(t, x.reader.off)
					h, _ := s.inputHealth(ss)
					reserve = h.ReserveDepth
					if reserve < 1100*time.Millisecond || reserve > 1300*time.Millisecond {
						t.Fatalf("reserve=%v", reserve)
					}
				}
				start := time.Now()
				dec := &providerBroadcastDecoder{frame: 40 * time.Millisecond}
				dec.decodedAt.Store(start.UnixNano())
				if kind == "no picture" {
					dec.decodedAt.Store(0)
				}
				asks := map[string]int{}
				var switched, opened time.Duration
				var chosen string
				p := &providerBroadcastPlanner{s: s, channel: Channel{ID: "channel", StreamSources: []StreamSource{primary, a, b}}, ladder: newSteadyLadder(), format: transcode.RawFormat{Width: 640, Height: 360, FPSNum: 25, FPSDen: 1, Channels: 2, SampleRate: 48000, PixelFormat: "yuv420p"}, attempt: &steadyAttempt{src: primary, link: &steadyLink{ss: ss}, decoder: dec}}
				var tries []time.Time
				merged := kind == "plugin merged" || kind == "plugin original" || kind == "plugin unrelated"
				donorCase := kind == "plugin donor" || merged
				donor := Channel{ID: "donor", Name: "Local donor", SourceID: "account", Kind: "iptv"}
				donor.StreamSources = []StreamSource{{ID: AddonInputID(donor.ID, 0), URL: "plugin://p/backup", Enabled: true}}
				pluginLine := donorCase || kind == "plugin joins" || kind == "plugin full" || kind == "plugin expires" || kind == "plugin rotates"
				stale := kind == "plugin stale"
				pluginHeaders := http.Header{"X-Stream": {"stable"}}
				if stale || pluginLine || kind == "plugin busy" {
					if stale {
						p.channel.StreamSources[1].URL = "plugin://p/backup"
					} else if pluginLine {
						p.channel.StreamSources[2].URL = "plugin://p/backup"
					} else {
						p.channel.StreamSources = p.channel.StreamSources[:2]
						p.channel.StreamSources[1].URL = "plugin://p/backup"
					}
					s.kinds = NewKindRegistry()
					s.SetPluginStreamURLAuthorizer(func(ctx context.Context, _ string, _ *url.URL, _ *url.URL, _ func(string) bool) (context.Context, bool, bool, error) {
						return ctx, true, false, nil
					})
					s.SetStreamOpener(func(context.Context, Channel, StreamSource) (OpenedStream, error) {
						tries = append(tries, time.Now())
						if len(tries) == 1 && (donorCase || kind == "plugin expires" || kind == "plugin rotates" || stale) {
							answer := OpenedStream{URL: a.URL, Headers: pluginHeaders}
							if kind == "plugin expires" {
								answer.ExpiresAt = time.Now().Add(5 * time.Second)
							}
							return answer, nil
						}
						if stale {
							return OpenedStream{URL: b.URL, Headers: pluginHeaders}, nil
						}
						if pluginLine {
							return OpenedStream{URL: b.URL, Headers: pluginHeaders}, nil
						}
						return OpenedStream{}, ErrProviderBusy
					})
				}
				if press || kind == "recording" || burst != 0 || (kind == "503" || kind == "HLS busy" || kind == "HLS full") || kind == "recovered" {
					// Open and close the account fixture under the same simulated clock.
					s.o.DB = standbyAccounts(t)
					p.channel.SourceID = "account"
					for i := range p.channel.StreamSources {
						p.channel.StreamSources[i].AuthSourceID = "account"
					}
					s.setSourceEntry("account", authEntry{limit: 2, at: time.Now()})
					for _, key := range []string{"primary", "recording"} {
						if kind != "recording" && key == "recording" {
							continue
						}
						release, err := s.acquireProviderInput(ctx, "account", key, 2)
						if err != nil {
							t.Fatal(err)
						}
						defer release()
					}
				}
				if kind == "503" || kind == "HLS busy" || kind == "HLS full" {
					p.channel.StreamSources[2].AuthSourceID = ""
					p.channel.SourceID = ""
					s.o.HTTPClient = &http.Client{Transport: lifecycleTransport(func(r *http.Request) (*http.Response, error) {
						return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: make(http.Header), Body: http.NoBody, Request: r}, nil
					})}
				}
				checkLine := stale || pluginLine || kind == "busy last" || kind == "frees later" || kind == "earlier busy" || kind == "shared slot" || kind == "shared holder" || kind == "both held" || kind == "joins later"
				var free func()
				if checkLine {
					if !stale && kind != "earlier busy" {
						p.channel.StreamSources[2].AuthSourceID = "account"
					}
					if stale || kind == "both held" || kind == "shared slot" || kind == "shared holder" || kind == "earlier busy" {
						p.channel.StreamSources[1].AuthSourceID = "account"
					}
					s.o.DB = standbyAccounts(t)
					limit := 1
					if kind == "both held" {
						limit = 2
					}
					if merged {
						p.channel.StreamSources[2] = mergedPluginInput(t, p.channel.ID, donor)
						if kind != "plugin original" {
							second := mergedPluginInput(t, "other-channel", donor)
							if kind == "plugin unrelated" {
								second.URL = "plugin://p/unrelated"
							}
							donor = Channel{ID: "other-channel", Kind: "iptv", StreamSources: []StreamSource{second}}
						}
					} else if donorCase {
						p.channel.StreamSources[2] = syncAutoDonorInput(donor, donor.StreamSources[0], nil, false)
					}
					if pluginLine || kind == "joins later" {
						p.channel.StreamSources = append(p.channel.StreamSources[:1], p.channel.StreamSources[2])
					}
					s.setSourceEntry("account", authEntry{limit: limit, at: time.Now()})
					var err error
					key := "other"
					if kind == "shared holder" || kind == "both held" {
						key = providerInputKey(a.URL, nil, a.Headers)
					}
					free, err = s.acquireProviderInput(ctx, "account", key, limit)
					if err != nil {
						t.Fatal(err)
					}
					defer free()
					if kind == "both held" {
						drop, err := s.acquireProviderInput(ctx, "account", providerInputKey(b.URL, nil, b.Headers), limit)
						if err != nil {
							t.Fatal(err)
						}
						defer drop()
					}
					if kind == "shared slot" {
						free()
					}
				}
				if kind == "HLS full" {
					p.channel.StreamSources[2].AuthSourceID = "account"
					p.channel.StreamSources[1].AuthSourceID = ""
					s.setSourceEntry("account", authEntry{limit: 1, at: time.Now()})
				}
				if kind == "two fps" {
					p.format = shape.format
					dec.frame = time.Second * time.Duration(p.format.FPSDen) / time.Duration(p.format.FPSNum)
					s.probeCache = map[string]liveProbeEntry{probeCacheKey(ss): {info: info}}
				}
				if kind == "no backup" {
					p.channel.StreamSources = p.channel.StreamSources[:1]
				}
				if press || kind == "sole slow" || kind == "HLS busy" || delay > 0 {
					p.channel.StreamSources = p.channel.StreamSources[:2]
				}
				p.retry = func() { switched = time.Since(start); chosen = p.ladder.next }
				p.runner = &broadcastFakeRunner{decoder: func(_ context.Context, req transcode.DecoderRequest) (transcode.Decoder, error) {
					if req.Format != p.format {
						t.Error("changed output format")
					}
					var grant *inputGrant
					id := ""
					s.inputRelay.mu.Lock()
					for link := range s.inputRelay.bySess {
						if link.info.ID == req.SessionID {
							id = link.inputSource.ID
							grant = s.inputRelay.bySess[link]
						}
					}
					s.inputRelay.mu.Unlock()
					asks[id]++
					opened = time.Since(start)
					t.Logf("opening %q at %v", id, time.Since(start))
					d := &standbyFirstFrame{delay: time.Duration(delay) * time.Second}
					if stale && id == "b" {
						d.delay = 6 * time.Second
					}
					if kind == "earlier busy" && id == "b" {
						d.delay = time.Hour
					}
					if id == "a" || kind == "all silent" || kind == "all failed" {
						switch kind {
						case "503", "HLS busy", "HLS full":
							fetch, stop := context.WithCancel(ctx)
							defer stop()
							grant.admitting.Store(true)
							res, _ := s.fetchRelayUpstream(fetch, stop, grant, a.URL, &http.Request{}, false)
							if res != nil {
								res.Body.Close()
							}
							if !s.inputRelay.door.full("channel", "a", start) {
								t.Error("503 did not reach opening door")
							}
							if kind == "HLS full" {
								d.delay = time.Hour
							} else {
								d.closed = true
							}
						case "busy last", "shared holder":
							d.delay = 6 * time.Second
						case "frees later":
							d.closed = true
						case "sole slow":
							d.delay = 6 * time.Second
						case "slow", "press recorded", "press stalls":
							d.delay = 3 * time.Second
						case "both held", "shared slot", "silent", "all silent", "recovered", "lingering", "press viewer", "press recording":
							d.delay = time.Hour
						case "failed", "all failed":
							d.closed = true
						}
					}
					return d, nil
				}}
				defer func() { cancel(); synctest.Wait(); p.standby.close(s) }()
				if kind == "press recorded" || kind == "press stalls" {
					r := &dvrRecorder{job: dvr.Job{Programme: dvr.Programme{ChannelID: "channel"}}}
					r.running.Store(true)
					s.recorder = &dvrRuntime{s: s, active: map[string]*dvrRecorder{"job": r}}
				}
				go p.watchStandby(ctx)
				if press {
					admit := context.WithValue(ctx, providerWaitKey{}, time.Time{})
					if kind == "press recording" {
						admit = context.WithValue(admit, dvrTuneKey{}, true)
					}
					presses := func(gets bool) {
						t.Helper()
						synctest.Wait()
						at := time.Now()
						release, err := s.acquireProviderInput(admit, "account", "other", 2)
						if release != nil {
							defer release()
						}
						synctest.Wait()
						p.mu.Lock()
						spare := p.standby != nil
						p.mu.Unlock()
						if (err == nil) != gets || spare == gets || time.Since(at) != 0 {
							t.Errorf("after %v: %v, the backup is there: %t, took %v", at.Sub(start), err, spare, time.Since(at))
						}
					}
					switch kind {
					case "press chosen":
						time.Sleep(3 * time.Second)
						synctest.Wait()
						if chosen != "a" {
							t.Fatal("the backup wasn't chosen")
						}
						presses(false) // the output goes on with it at its next picture
					case "press recorded", "press stalls":
						time.Sleep(2500 * time.Millisecond)
						for n := range 60 {
							if n == 5 {
								presses(false) // the input has only just come back
							}
							x.send(t, 1)
							dec.realPairs.Add(1)
							dec.decodedAt.Store(time.Now().UnixNano())
							time.Sleep(40 * time.Millisecond)
						}
						if kind == "press stalls" {
							// A press has just seen that nobody needs the backup. Its input falls
							// silent again before it takes it.
							taps := &s.inputRelay.taps
							taps.mu.Lock()
							line := taps.spares["account"][0]
							taps.mu.Unlock()
							for !taps.keepsSpare([]string{"account"}) && time.Since(start) < time.Minute {
								time.Sleep(time.Millisecond)
							}
							line.end()
							p.mu.Lock()
							defer p.mu.Unlock()
							if p.standby == nil {
								t.Error("the recording lost its backup")
							}
							return
						}
						presses(true)
					default:
						time.Sleep(2 * time.Second)
						presses(true)
					}
					return
				}
				if burst != 0 {
					for tick := 1; tick <= 60*25; tick++ {
						time.Sleep(40 * time.Millisecond)
						dec.decodedAt.Store(time.Now().UnixNano())
						if tick%(25*burst) == 0 {
							x.send(t, 25*burst)
						}
						if tick == 45 {
							synctest.Wait()
							used := s.inputRelay.taps.inUse("account")
							err := s.withProviderCapacity(context.WithValue(ctx, providerWaitKey{}, time.Time{}), Channel{ID: "other", SourceID: "account"}, StreamSource{AuthSourceID: "account"}, func(ctx context.Context) error {
								release, err := s.acquireProviderInput(ctx, "account", "other", 2)
								if err == nil {
									release()
								}
								return err
							})
							t.Logf("at 1.8s occupied=%d, new viewer=%v", used, err)
							if err != nil {
								t.Error("standby kept the viewer slot")
							}
						}
					}
					synctest.Wait()
					if chosen != "" || len(asks) != 0 {
						t.Errorf("startup burst %ds: switched %q, extra opens %v", burst, chosen, asks)
					}
					return
				}
				if checkLine {
					l := &hlsList{target: 2 * time.Second}
					hls := &hlsInput{g: x.reader.g, lists: map[string]*hlsList{"primary": l}}
					ticks := 1000
					if pluginLine {
						ticks = 30000
					}
					for tick := 0; tick < ticks; tick++ {
						if tick == 250 && (stale || kind == "joins later" || pluginLine && kind != "plugin expires") || tick == 413 && kind == "plugin expires" {
							var headers http.Header
							if stale || pluginLine && kind != "plugin full" {
								headers = pluginHeaders
							}

							free()
							if donorCase {
								link, err := s.linkSteadySource(ctx, donor, donor.StreamSources[0], "other", 0)
								if err != nil {
									t.Fatal(err)
								}
								defer link.close(s)
							} else if kind == "plugin rotates" {
								other := &session{ctx: ctx, info: SessionInfo{ID: "other", Channel: p.channel}, inputSource: p.channel.StreamSources[1]}
								grant := p.channel.StreamSources[1]
								grant.streamOpenURL, grant.URL = grant.URL, b.URL
								if err := s.grantSteadyInput(other, grant, headers); err != nil {
									t.Fatal(err)
								}
								defer s.revokeInput(other)
							} else {
								raw := b.URL
								if stale {
									raw = a.URL
								}
								drop, err := s.acquireProviderInput(ctx, "account", providerInputKey(raw, headers, b.Headers), 1)
								if err != nil {
									t.Fatal(err)
								}
								defer drop()
							}
						}
						if tick == 400 && kind != "plugin expires" && kind != "shared holder" && kind != "both held" || kind == "earlier busy" && tick == 300 {
							free()
						}
						if tick%200 == 0 {
							l.advancedAt = time.Now()
							l.fetchedAt = time.Now()
							h, due := hls.healthLocked(time.Now())
							hls.g.snap.Store(&healthSnap{h: h, due: due})
						}
						if tick%200 < 150 && tick%200%3 == 0 {
							dec.realPairs.Add(1)
							dec.decodedAt.Store(time.Now().UnixNano())
						}
						time.Sleep(20 * time.Millisecond)
					}
					synctest.Wait()
					t.Logf("switched %q at %v asks %v", chosen, switched, asks)
					if stale {
						if chosen != "b" || switched > 12*time.Second || len(tries) != 1 {
							t.Errorf("discarded usable backup, %d plugin calls", len(tries))
						}
						return
					}
					if pluginLine {
						t.Logf("plugin calls in ten minutes: %d", len(tries))
						if donorCase {
							if kind == "plugin unrelated" {
								if len(tries) != 2 || chosen != "" {
									t.Error("unrelated plugin prompted a fresh resolution")
								}
								return
							}
							if len(tries) != 3 || chosen != p.channel.StreamSources[1].ID || switched > 11*time.Second || s.inputRelay.taps.inUse("account") != 1 {
								t.Error("missed shared donor after plugin rotation")
							}
							return
						}
						maxCalls, deadline := 2, 11*time.Second
						if kind == "plugin expires" {
							maxCalls, deadline = 3, 22*time.Second
						}
						if kind != "plugin full" && (len(tries) > maxCalls || len(tries) < 2 || chosen != "b" || switched > deadline) {
							t.Error("missed shareable plugin input")
						}
						if kind == "plugin full" && (len(tries) != 1 || chosen != "") {
							t.Error("resolved again for an unrelated input")
						}
						return
					}
					if (kind == "both held" || kind == "shared slot") && (chosen != "b" || switched > 17*time.Second) || kind == "earlier busy" && (chosen != "a" || switched > 17*time.Second) || kind == "joins later" && (chosen != "b" || switched > 11*time.Second) {
						t.Error("missed available alternative after the serial hold")
					}
					if (kind == "busy last" || kind == "shared holder") && (chosen != "a" || switched > 12*time.Second || asks["a"] != 1 || asks["b"] != 0) {
						t.Error("busy alternative shortened the usable backup")
					}
					if kind == "frees later" && (chosen != "b" || switched < 8*time.Second || switched > 14*time.Second || asks["a"] != 1 || asks["b"] != 1) {
						t.Error("local refusal used up the backup")
					}
					return
				}
				if kind == "plugin busy" {
					time.Sleep(10 * time.Minute)
					synctest.Wait()
					t.Logf("%d busy attempts", len(tries))
					if len(tries) != 5 {
						t.Fatal("expected three quick retries and one five-minute retry after the first attempt")
					}
					for i, gap := range []time.Duration{3 * time.Second, 10 * time.Second, 30 * time.Second, 5 * time.Minute} {
						if tries[i+1].Sub(tries[i]) < gap {
							t.Error("retry too soon")
						}
					}
					return
				}
				if kind == "HLS busy" || kind == "HLS full" {
					l := &hlsList{target: 2 * time.Second, advancedAt: start, fetchedAt: start, stalled: true}
					hls := &hlsInput{g: x.reader.g, lists: map[string]*hlsList{"primary": l}}
					h, due := hls.healthLocked(start)
					hls.g.snap.Store(&healthSnap{h: h, due: due})
					end := 8 * time.Second
					if kind == "HLS full" {
						end = 14 * time.Second
					}
					for range int(end / (40 * time.Millisecond)) {
						time.Sleep(40 * time.Millisecond)
						dec.decodedAt.Store(time.Now().UnixNano())
						dec.realPairs.Add(1)
					}
					time.Sleep(2 * time.Second)
					synctest.Wait()
					t.Logf("busy backup chosen at %v", switched)
					if chosen != "a" || switched < end+400*time.Millisecond || switched > end+time.Second {
						t.Error("left buffered HLS while pictures still playing or failed to leave it")
					}
					return
				}
				if delay > 0 {
					// Two successive interruptions. The second starts nine seconds after the first.
					for i, gap := range []time.Duration{8070 * time.Millisecond, 8240 * time.Millisecond} {
						if i == 1 {
							time.Sleep(9*time.Second - time.Since(start))
						}
						if reserve > 0 {
							for range 30 {
								time.Sleep(40 * time.Millisecond)
								dec.decodedAt.Store(time.Now().UnixNano())
							}
							x.consume(t, x.tap.written)
						}
						time.Sleep(gap - time.Since(start) + time.Duration(i)*9*time.Second)
						synctest.Wait()
						if chosen != "" {
							break
						}
						for range 23 {
							x.send(t, 1)
							dec.decodedAt.Store(time.Now().UnixNano())
							time.Sleep(40 * time.Millisecond)
						}
					}
					// The beta.1 watcher opened at 8s. With no reserve it switched
					// at 17s, with 1.2s it missed both interruptions.
					t.Logf("reserve %v open %v switch %v held %v", reserve, opened, switched, switched-reserve)
					if chosen != "a" || asks["a"] != 1 || switched-reserve > time.Duration(delay)*time.Second+1500*time.Millisecond {
						t.Error("learned pause delayed backup")
					}
					return
				}
				if kind == "lingering" {
					time.Sleep(1500 * time.Millisecond)
					for range 50 {
						x.send(t, 1)
						dec.realPairs.Add(1)
						dec.decodedAt.Store(time.Now().UnixNano())
						time.Sleep(40 * time.Millisecond)
					}
					time.Sleep(12 * time.Second)
				} else if kind == "sound stopped" {
					for range 100 {
						x.send(t, 1)
						time.Sleep(40 * time.Millisecond)
					}
				} else if kind == "half rate" {
					for range 250 {
						time.Sleep(80 * time.Millisecond)
						x.send(t, 1)
						dec.decodedAt.Store(time.Now().UnixNano())
					}
				} else if kind == "two fps" {
					next := 6 * time.Second
					for _, at := range times {
						elapsed := at - times[0]
						time.Sleep(elapsed - time.Since(start))
						dec.decodedAt.Store(time.Now().UnixNano())
						dec.realPairs.Add(1)
						if elapsed >= next {
							x.send(t, 150)
							next += 6 * time.Second
						}
					}
					synctest.Wait()
					if len(asks) != 0 || chosen != "" {
						t.Errorf("called backup on 2 fps input: %v", asks)
					}
					return
				} else if kind == "recovered" {
					time.Sleep(2 * time.Second)
					for range 170 {
						dec.decodedAt.Store(time.Now().UnixNano())
						dec.realPairs.Add(5)
						x.send(t, 5)
						time.Sleep(200 * time.Millisecond)
					}
				} else {
					time.Sleep(25 * time.Second)
				}
				synctest.Wait()
				t.Logf("switched %q at %v, asks %v", chosen, switched, asks)
				if kind != "no picture" && chosen == "" && strings.Count(log.String(), "live input kept") != 1 {
					t.Errorf("expected one explanation: %s", log.String())
				}
				switch kind {
				case "recording", "no backup":
					if kind == "recording" && !strings.Contains(log.String(), "no free connection") {
						t.Errorf("did not reach admission: %s", log.String())
					}
					if len(asks) != 0 || chosen != "" {
						t.Fatalf("unexpected standby: %v", asks)
					}
					if kind == "recording" {
						if release, err := s.acquireProviderInput(ctx, "account", "other", 2); err == nil {
							release()
							t.Fatal("lost an occupied line")
						}
					}
				case "no picture":
					if asks["a"] != 1 {
						t.Errorf("no picture and no data: %v", asks)
					}
				case "sound stopped":
					if chosen != "a" {
						t.Error("unpaired video blocked standby")
					}
				case "recovered":
					if p.standby != nil {
						t.Error("recovered input kept backup open")
					}
					if chosen != "" || asks["a"] != 1 || asks["b"] != 0 {
						t.Errorf("primary recovered: %v", asks)
					}
				case "sole slow":
					if chosen != "a" || asks["a"] != 1 || switched > 8*time.Second {
						t.Error("sole backup lost its first picture")
					}
				case "healthy":
					if chosen != "a" || switched > 3*time.Second {
						t.Errorf("waited %v despite empty reserve", switched)
					}
				case "slow":
					if chosen != "a" || asks["b"] != 0 {
						t.Error("good standby lost its three seconds")
					}
				case "half rate":
					if chosen != "a" {
						t.Error("half speed with empty reserve stayed on primary")
					}
				case "503", "failed", "silent", "lingering":
					if chosen != "b" || asks["a"] != 1 {
						t.Error("blocked next backup")
					}
				default:
					if chosen != "" || asks["a"] != 1 || asks["b"] != 1 {
						t.Error("repeated or omitted a backup")
					}
				}
			})
		})
	}
}

func TestStandbyCoveredBursts(t *testing.T) {
	for _, seconds := range []int{2, 4, 6} {
		synctest.Test(t, func(t *testing.T) {
			s := &Service{ctx: t.Context(), o: Options{Now: time.Now, Logger: slog.New(slog.DiscardHandler)}}
			ss := &session{}
			x := newStandbyTransport(t.Context(), s, ss)
			x.supply(t, 100)
			dec := &providerBroadcastDecoder{frame: 40 * time.Millisecond}
			var delivered int64
			for range 600 / seconds {
				x.supply(t, 25*seconds)
				for range 25 * seconds {
					end := x.reader.off
					for end < x.tap.written && x.tap.picturesLocked(x.reader.off, end) == 0 {
						end += tsPacket
					}
					n := x.consume(t, end)
					if n > 0 {
						dec.decodedAt.Store(time.Now().UnixNano())
						delivered += n
					}
					time.Sleep(40 * time.Millisecond)
					h, ok := s.inputHealth(ss)
					if !ok || h.ReserveDepth < standbyReserveFloor {
						t.Fatalf("batch %ds, reserve %s", seconds, h.ReserveDepth)
					}
					if stressed, _ := standbyStress(h, ok, dec.sinceDecoded(time.Now())); stressed {
						t.Fatalf("called a backup in a covered %ds burst", seconds)
					}
				}
			}
			if delivered != 15000 {
				t.Errorf("read %d pictures", delivered)
			}
			if x.tap.stallAfter < time.Duration(seconds)*time.Second {
				t.Errorf("did not learn %ds bursts: %s", seconds, x.tap.stallAfter)
			}
		})
	}
}

func TestStandbyRepeatedLoss(t *testing.T) {
	for _, kind := range []string{"one pair", "short recovery", "sound only", "both slow", "both recover", "HLS slow", "HLS choppy", "HLS rotating", "HLS busy gaps", "HLS frees", "HLS busy outage", "HLS fails", "radio5", "radio10", "three radio", "three good", "three again", "three alternate", "held only", "list2", "list4", "list6"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				s := &Service{ctx: ctx, o: Options{Now: time.Now, Logger: slog.New(slog.DiscardHandler)}, inputRelay: inputRelay{host: "unused.test", grants: make(map[[32]byte]*inputGrant), bySess: make(map[*session]*inputGrant)}}
				s.history.s = s
				src := []StreamSource{{ID: "p", URL: "http://provider.test/p.ts", Enabled: true}, {ID: "b", URL: "http://provider.test/b.ts", Enabled: true}}
				three := strings.HasPrefix(kind, "three") || kind == "HLS rotating" || kind == "HLS busy outage"
				if three {
					src = append(src, StreamSource{ID: "c", URL: "http://provider.test/c.ts", Enabled: true, Priority: 2})
				}
				p := &providerBroadcastPlanner{s: s, channel: Channel{ID: "channel", StreamSources: src}, ladder: newSteadyLadder(), format: transcode.RawFormat{Width: 640, Height: 360, FPSNum: 25, FPSDen: 1, Channels: 2, SampleRate: 48000, PixelFormat: "yuv420p"}}
				var tries []time.Time
				started := time.Now()
				if kind == "HLS frees" || kind == "HLS busy gaps" || kind == "HLS busy outage" {
					src[len(src)-1].URL = "plugin://p/backup"
					s.kinds = NewKindRegistry()
					s.SetPluginStreamURLAuthorizer(func(ctx context.Context, _ string, _ *url.URL, _ *url.URL, _ func(string) bool) (context.Context, bool, bool, error) {
						return ctx, true, false, nil
					})
					s.SetStreamOpener(func(context.Context, Channel, StreamSource) (OpenedStream, error) {
						tries = append(tries, time.Now())
						if kind == "HLS frees" && time.Since(started) >= time.Minute {
							return OpenedStream{URL: "http://provider.test/back.ts"}, nil
						}
						return OpenedStream{}, ErrProviderBusy
					})
				}
				opens, changes := 0, 0
				delay := map[string]time.Duration{"one pair": 2 * time.Second, "short recovery": 3 * time.Second, "sound only": 6 * time.Second, "list2": 2 * time.Second, "list4": 4 * time.Second, "list6": 6 * time.Second}[kind]
				p.runner = &broadcastFakeRunner{decoder: func(context.Context, transcode.DecoderRequest) (transcode.Decoder, error) {
					opens++
					return &standbyFirstFrame{delay: delay}, nil
				}}
				radio := map[string]int{"radio5": 5, "radio10": 10, "held only": 10, "sound only": 10}[kind]
				if strings.HasPrefix(kind, "three") {
					radio = 10
				}
				var selected []string
				var tap *standbyTransport
				var list *hlsList
				var playlist *hlsInput
				var dec *providerBroadcastDecoder
				var input standbyPairs
				start := time.Now()
				attach := func() {
					input = standbyPairs{}
					ss := &session{}
					tap = newStandbyTransport(ctx, s, ss)
					if radio > 0 {
						tap.send(t, 1)
					} else {
						tap.send(t, 25)
					}
					list, playlist = nil, nil
					if strings.HasPrefix(kind, "HLS ") || changes == 0 && strings.HasPrefix(kind, "list") {
						list = &hlsList{target: 2 * time.Second}
						playlist = &hlsInput{g: tap.reader.g, lists: map[string]*hlsList{"primary": list}}
					}
					current := src[changes%len(src)]
					if three {
						for _, candidate := range src {
							if candidate.ID == p.ladder.next {
								current = candidate
							}
						}
					}
					dec = &providerBroadcastDecoder{planner: p, sourceID: current.ID, frame: 40 * time.Millisecond, decoder: &input, passed: true, ready: func() {}}
					dec.decodedAt.Store(time.Now().UnixNano())
					p.firstAired = true
					p.stalledAttempt = nil
					p.attempt = &steadyAttempt{src: current, link: &steadyLink{ss: ss}, decoder: dec}
				}
				attach()
				var first time.Duration
				change := make(chan struct{}, 1)
				p.retry = func() { change <- struct{}{} }
				adopt := func() {
					changes++
					if kind == "HLS fails" && changes == 2 && time.Since(start) > 11*time.Second {
						t.Error("waited too long to return to the only working input")
					}
					if first == 0 {
						first = time.Since(start)
					}
					p.mu.Lock()
					defer p.mu.Unlock()
					sb := p.standby
					p.standby = nil
					sb.close(s)
					attach()
				}
				defer func() { cancel(); synctest.Wait(); p.standby.close(s) }()
				go p.watchStandby(ctx)
				for tick := 1; tick <= 30000; tick++ {
					time.Sleep(20 * time.Millisecond)
					synctest.Wait()
					select {
					case <-change:
						adopt()
						if kind == "HLS busy outage" && changes == 2 {
							if len(tries) != 3 || time.Since(tries[2]) > 5*time.Second {
								t.Fatalf("late return, busy tries %v", tries)
							}
							return
						}
					default:
					}
					if tick%2 != 0 && kind != "one pair" {
						continue
					}
					input.held = false
					if changes == 0 || delay == 0 {
						switch kind {
						case "list2", "list4", "list6":
							if tick > 300 {
								continue
							}
						case "HLS frees":
							// A gap every 30 seconds. No minute of uninterrupted pictures.
							if changes == 0 && tick%1500 < 850 {
								continue
							}
						case "HLS busy outage":
							if changes == 0 {
								if tick%200 >= 100 {
									continue
								}
							} else if len(tries) >= 3 || tick%4 != 0 {
								continue
							}
						case "HLS choppy", "HLS rotating", "HLS busy gaps", "HLS fails":
							if tick%200 >= 100 || kind == "HLS fails" && changes == 1 && tick >= 300 {
								continue
							}
						case "one pair":
							if tick%75 != 0 {
								continue
							}
						case "short recovery":
							if tick%200 < 150 {
								continue
							}
						case "both slow", "both recover", "HLS slow":
							if (kind != "both recover" || tick < 1500) && tick%4 != 0 {
								continue
							}
						}
					} else if tick%2 != 0 {
						continue
					}
					if radio > 0 {
						input.held = tick%(50*radio) != 0
						if kind == "sound only" {
							input.held = changes == 0
						}
						if kind == "three alternate" {
							input.held = tick%750 >= 250
						} else if three && kind != "three radio" {
							input.held = changes < 2 || kind == "three again" && changes == 2 && tick >= 4000
						}
						input.away = 0
						if input.held {
							g := &tap.gen
							data := g.pkt(0x101, true, nil, append(pesHeader(0xc0, g.dts, g.dts), 0xff, 0xf1))
							g.dts += 3600
							if err := tap.tap.fillTS(bytes.NewReader(data)); err != io.EOF {
								t.Fatal(err)
							}
							tap.consume(t, tap.tap.written)
							if kind != "held only" {
								age := dec.sinceDecoded(time.Now())
								if age >= 600*time.Millisecond {
									input.away = age
								}
								if dec.pictureLeft() {
									p.failed(errPictureAway)
									if three {
										if kind == "three good" && changes == 1 && time.Since(start) > 65*time.Second {
											t.Error("late third input")
										}
										selected = append(selected, p.ladder.next)
										t.Logf("next %q at %v", p.ladder.next, time.Since(start))
										if kind != "three alternate" && p.ladder.next != src[(changes+1)%len(src)].ID {
											t.Fatal("wrong backup")
										}
									}
									opens++
									adopt()
									continue
								}
								if age < 3*time.Second {
									continue
								}
							}
						} else {
							tap.send(t, 1)
						}
					} else if playlist == nil {
						tap.send(t, 1)
					} else if list.advancedAt.IsZero() || strings.HasPrefix(kind, "HLS ") && time.Since(list.advancedAt) >= 4*time.Second {
						list.advancedAt = time.Now()
						list.fetchedAt = list.advancedAt
						h, due := playlist.healthLocked(time.Now())
						playlist.g.snap.Store(&healthSnap{h: h, due: due})
					}
					dec.aired.Add(1)
					if _, err := dec.Next(ctx); err != nil {
						t.Fatal(err)
					}
				}
				synctest.Wait()
				// beta.1 stayed on a half-speed primary (zero changes in ten
				// minutes). Allow one chance to reach a healthy backup.
				t.Logf("%d opens, %d switches, first %v", opens, changes, first)
				if radio > 0 {
					if kind == "three alternate" {
						if changes > 8 {
							t.Error("more changes than the previous minute guard")
						}
						return
					}
					if three {

						want := "bc"
						if kind == "three again" {
							want = "bcp"
						}
						if strings.Join(selected, "") != want || changes != len(want) || opens != changes {
							t.Errorf("expected %s once each", want)
						}
						return
					}
					if changes > 1 || opens > 1 {
						t.Error("repeated a picture-only failover")
					}
					if (kind == "sound only" || kind == "radio10") && first != 5*time.Second {
						t.Error("expected the five-second picture leave")
					}
					if (kind == "radio5" || kind == "held only") && opens != 0 {
						t.Error("unnecessary standby")
					}
					return
				}
				// beta.1 warms on the first poll more than one second after
				// the two-second target and changes after 400ms without a picture.
				// Allow one poll to notice the first backup picture.
				if strings.HasPrefix(kind, "list") && (first < 6400*time.Millisecond || first > max(6500*time.Millisecond, 3250*time.Millisecond+delay+250*time.Millisecond)+20*time.Millisecond) {
					t.Error("lost playlist head start or switched during delivery")
				}
				switch kind {
				case "HLS frees":
					t.Logf("tries %v", tries)
					if changes != 1 || first > 6*time.Minute || len(tries) != 5 {
						t.Error("missed the newly free backup")
					}
					return
				case "HLS busy outage":
					t.Fatalf("no return: busy calls %d", len(tries))
				case "HLS rotating":
					if changes < 2 || changes > 20 || opens > 20 {
						t.Errorf("rotation: %d opens", opens)
					}
					return
				case "HLS busy gaps":
					if len(tries) != 5 {
						t.Errorf("busy calls %d", len(tries))
					}
					return
				}
				if kind == "HLS choppy" {
					// The beta.1 watcher opened 150 times in this trace.
					if changes == 0 || changes > 10 || opens > 10 {
						t.Error("repeated changes")
					}
					return
				}
				if kind == "HLS fails" && changes < 2 {
					t.Error("ignored a complete stall")
				}
				if kind == "HLS fails" {
					return
				}
				if changes != 1 || opens != 1 || first > 15*time.Second {
					t.Error("expected one prompt takeover")
				}
			})
		})
	}
}

type standbyPairs struct {
	held bool
	away time.Duration
}

func (d *standbyPairs) PictureAway() time.Duration { return d.away }

func (*standbyPairs) Close() error { return nil }
func (d *standbyPairs) Next(context.Context) (transcode.RawFrame, error) {
	return transcode.RawFrame{SourcePTSValid: true, HeldPicture: d.held}, nil
}

// Decode a low-rate source onto the actual Steady clock. Reproduce the
// decoder's output timestamps against the controlled transport clock.
func standbyTwoFPS(t *testing.T, f transcode.RawFormat) []time.Duration {
	t.Helper()
	ff, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("no ffmpeg")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	file := filepath.Join(t.TempDir(), "slow.mkv")
	cmd := exec.CommandContext(ctx, ff, "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=64x36:rate=2:d=604", "-f", "lavfi", "-i", "sine=sample_rate=48000:d=604", "-c:v", "ffv1", "-c:a", "pcm_s16le", file)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	m, err := transcode.New(config.Transcode{TempDir: t.TempDir(), HWAccel: "none"}, slog.New(slog.DiscardHandler), transcode.WithoutHWDetection())
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	f.Width, f.Height = 64, 36 // retain the real frame and audio rates
	dec, err := m.StartDecoder(ctx, transcode.DecoderRequest{InputURL: file, Live: true, Format: f})
	if err != nil {
		t.Fatal(err)
	}
	defer dec.Close()
	var at []time.Duration
	for {
		fr, err := dec.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		fr.ReleaseVideo()
		if !fr.SourcePTSValid || fr.HeldPicture {
			t.Fatal("rate conversion marked as missing picture")
		}
		at = append(at, fr.SourcePTS)
		if fr.SourcePTS-at[0] >= 10*time.Minute {
			break
		}
	}
	t.Logf("2 fps decoded to %d/%d, %d frames", f.FPSNum, f.FPSDen, len(at))
	return at
}
