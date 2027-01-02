package livetv

import (
	"context"
	"database/sql"
	"log/slog"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/transcode"
)

// The provider allows one line but has not told us its limit. It sends
// pictures only after the original connection is actually released.
func TestStandbyNeedsPrimaryLine(t *testing.T) {
	for _, kind := range []string{"fresh", "busy before", "busy after", "fills during", "four failures", "buffered"} {
		t.Run(kind, func(t *testing.T) {
			history := 0
			if kind == "four failures" || kind == "buffered" {
				history = 4
			}
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				s := &Service{ctx: ctx, o: Options{DB: standbyAccounts(t), Now: time.Now, Logger: slog.New(slog.DiscardHandler)}, inputRelay: inputRelay{host: "unused.test", grants: make(map[[32]byte]*inputGrant), bySess: make(map[*session]*inputGrant)}}
				s.history.s = s
				s.setSourceEntry("account", authEntry{at: time.Now()})
				a := StreamSource{ID: "primary", URL: "http://provider.test/a.ts", Enabled: true, AuthSourceID: "account"}
				b := StreamSource{ID: "backup", URL: "http://provider.test/b.ts", Enabled: true, AuthSourceID: "account"}
				c := Channel{ID: "channel", Kind: "iptv", OwnerStreamSources: true, StreamSources: []StreamSource{a, b}}
				if kind == "busy before" || kind == "busy after" || kind == "fills during" {
					s.setSourceEntry("other", authEntry{limit: 1, at: time.Now()})
					if kind != "fills during" {
						free, err := s.acquireProviderInput(ctx, "other", "unrelated", 1)
						if err != nil {
							t.Fatal(err)
						}
						defer free()
					}
					x := StreamSource{ID: "busy", URL: "http://provider.test/x.ts", Enabled: true, AuthSourceID: "other"}
					c.StreamSources = []StreamSource{a, x, b}
					if kind != "busy before" {
						c.StreamSources = []StreamSource{a, b, x}
					}
				}
				door := &s.inputRelay.door
				key := openingKey(c.ID, b.ID)
				for range history {
					if err := door.enter(ctx, key); err != nil {
						t.Fatal(err)
					}
					door.failed(key, providerResponseError(404))
					time.Sleep(openingGap)
				}
				start := time.Now()
				life, stop := context.WithCancel(ctx)
				ss := &session{ctx: life, cancel: stop, info: SessionInfo{ID: "primary", Channel: c}, inputSource: a, inputURL: a.URL}
				if err := s.grantSteadyInput(ss, a, nil); err != nil {
					t.Fatal(err)
				}
				primary := newSteadyLink(a, ss, nil, "ts")
				defer primary.close(s)
				g := s.sessionGrant(ss)
				l := &hlsList{target: 2 * time.Second, advancedAt: start.Add(-12 * time.Second), fetchedAt: start, stalled: true}
				hls := &hlsInput{g: g, lists: map[string]*hlsList{"primary": l}}
				h, due := hls.healthLocked(start)
				g.snap.Store(&healthSnap{h: h, due: due})
				var requests atomic.Int32
				var blocked atomic.Pointer[TuneError]
				s.o.HTTPClient = &http.Client{Transport: lifecycleTransport(func(r *http.Request) (*http.Response, error) {
					requests.Add(1)
					status := 509
					if g.ctx.Err() != nil {
						status = 200
					}
					return &http.Response{StatusCode: status, Header: make(http.Header), Body: http.NoBody, Request: r}, nil
				})}
				dec := &providerBroadcastDecoder{frame: 40 * time.Millisecond}
				dec.decodedAt.Store(start.Add(-12 * time.Second).UnixNano())
				p := &providerBroadcastPlanner{s: s, channel: c, ladder: newSteadyLadder(), format: transcode.RawFormat{Width: 640, Height: 360, FPSNum: 25, FPSDen: 1, Channels: 2, SampleRate: 48000, PixelFormat: "yuv420p"}, link: primary, attempt: &steadyAttempt{src: a, link: primary, decoder: dec}}
				defer func() { cancel(); synctest.Wait(); p.standby.close(s); p.link.close(s) }()
				p.runner = &broadcastFakeRunner{decoder: func(_ context.Context, req transcode.DecoderRequest) (transcode.Decoder, error) {
					var grant *inputGrant
					s.inputRelay.mu.Lock()
					for link, v := range s.inputRelay.bySess {
						if link.info.ID == req.SessionID {
							grant = v
						}
					}
					s.inputRelay.mu.Unlock()
					return &lineDecoder{open: func(ctx context.Context) error {
						fetch, end := context.WithCancel(ctx)
						defer end()
						res, err := s.fetchRelayUpstream(fetch, end, grant, b.URL, &http.Request{}, false)
						if res != nil {
							res.Body.Close()
						}
						if err != nil && kind == "buffered" {
							blocked.Store(Diagnose("upstream_headers", err))
						}
						return err
					}}, nil
				}}
				var handoff atomic.Int64
				var first time.Duration
				var before int32
				p.retry = func() {
					handoff.Store(int64(time.Since(start)))
					before = requests.Load()
					d, release, err := p.open(ctx)
					if err != nil {
						t.Error(err)
						return
					}
					defer release()
					defer d.Close()
					frame, err := d.Next(ctx)
					if err != nil || len(frame.Video) == 0 {
						t.Errorf("first picture: %v", err)
						return
					}
					first = time.Since(start)
					cancel() // count requests only through the first picture
				}
				if kind == "buffered" {
					dec.decodedAt.Store(start.UnixNano())
				}
				go p.watchStandby(ctx)
				if kind == "fills during" {
					time.Sleep(350 * time.Millisecond)
					free, err := s.acquireProviderInput(ctx, "other", "unrelated", 1)
					if err != nil {
						t.Fatal(err)
					}
					defer free()
				}
				if kind == "buffered" {
					// Pictures in hand delay release beyond the next opening.
					// The local rest blocks that request. Keep the 509.
					for range 75 {
						time.Sleep(40 * time.Millisecond)
						dec.decodedAt.Store(time.Now().UnixNano())
					}
					synctest.Wait()
					if reply := blocked.Load(); reply == nil || reply.UpstreamStatus != 509 || !reply.early || reply.RetryAfter <= 0 {
						t.Errorf("blocked retry should return the paced 509, got %+v", reply)
					}
					picked := time.Duration(handoff.Load())
					if !door.full(c.ID, b.ID, start) || picked != 0 || requests.Load() != 1 {
						t.Errorf("refusal lost or buffered primary left, handoff %v requests %d", picked, requests.Load())
					}
				}
				time.Sleep(12 * time.Second)
				synctest.Wait()
				picked := time.Duration(handoff.Load())
				t.Logf("handoff %v, first picture %v, requests before handoff %d total %d", picked, first, before, requests.Load())
				if kind == "buffered" {
					if picked < 3*time.Second || picked > 4*time.Second || first == 0 || first > 5*time.Second || before != 1 || requests.Load() != 2 {
						t.Error("did not hand off after reserve ran out")
					}
					return
				}
				if picked == 0 || picked > time.Second || first == 0 || first > 2500*time.Millisecond || before != 1 || requests.Load() != 2 {
					t.Error("missed first retry with primary released")
				}
			})
		})
	}
}

type lineDecoder struct {
	standbyTestDecoder
	open func(context.Context) error
}

func (d *lineDecoder) Next(ctx context.Context) (transcode.RawFrame, error) {
	if d.open != nil {
		err := d.open(ctx)
		d.open = nil
		if err != nil {
			return transcode.RawFrame{}, err
		}
	}
	f, err := d.standbyTestDecoder.Next(ctx)
	f.SourcePTSValid = true
	return f, err
}

// Keep the two provider policy rows and the connection that reads them
// inside this clock. A shared pgx connection can retain a bubble timer.
func standbyAccounts(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE livetv_sources (id TEXT PRIMARY KEY, data TEXT);
		INSERT INTO livetv_sources VALUES ('account','{"id":"account"}'), ('other','{"id":"other"}')`); err != nil {
		t.Fatal(err)
	}
	return db
}
