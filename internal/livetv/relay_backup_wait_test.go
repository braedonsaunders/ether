package livetv

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type silentRelayBody struct{ ctx context.Context }

func (b silentRelayBody) Read([]byte) (int, error) {
	select {
	case <-b.ctx.Done():
		return 0, b.ctx.Err()
	case <-time.After(30 * time.Second):
		return 0, io.EOF
	}
}
func (silentRelayBody) Close() error { return nil }

type relayWaitProbe struct {
	*fakeTranscoder
	lock sync.Mutex
}

func (p *relayWaitProbe) StartHLS(ctx context.Context, r core.HLSRequest) (core.HLSSession, error) {
	p.lock.Lock()
	defer p.lock.Unlock()
	return p.fakeTranscoder.StartHLS(ctx, r)
}

func (*relayWaitProbe) ProbeLive(context.Context, string) (*core.MediaInfo, error) {
	return &core.MediaInfo{Container: "hls", Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: 640, Height: 360}}}, nil
}

func TestRelayBackupWait(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		viewers, dead, delay int
		limit                time.Duration
	}{
		{"hourly", 1, 1, 6, 9 * time.Second},
		{"cold", 2, 0, 6, 7 * time.Second}, {"mixed", 2, 0, 6, 7 * time.Second}, {"two viewers", 2, 0, 6, 7 * time.Second},
		{"403", 1, 1, 0, time.Second},
		{"458", 1, 1, 0, time.Second},
		{"paced", 1, 1, 3, 6 * time.Second},
		{"slow first", 1, 1, 6, 7 * time.Second},
		{"shared", 3, 1, 0, 16 * time.Second},
		{"one line", 1, 1, 0, 17 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var dead, good atomic.Int32
				paced := tc.name == "paced" || tc.name == "hourly"
				oneLine := tc.name == "one line" || paced
				first := paced || tc.name == "slow first"
				want := tc.dead + 1
				if first {
					want = 1
				}
				client := &http.Client{Transport: lifecycleTransport(func(r *http.Request) (*http.Response, error) {
					res := &http.Response{Request: r, StatusCode: 200, Header: make(http.Header)}
					if r.URL.Path == "/0.ts" && paced {
						res.Header.Set("Content-Type", "video/mp2t")
						gen := tsGen{cc: map[int]byte{}, gop: 25, dts: tsClockHz}
						var body strings.Builder
						for range 50 {
							body.Write(gen.next())
						}
						res.Body = io.NopCloser(io.MultiReader(strings.NewReader(body.String()), silentRelayBody{r.Context()}))
					} else if r.URL.Path != "/good.m3u8" {
						dead.Add(1)
						if tc.name == "403" || tc.name == "458" {
							res.StatusCode = 458
							if tc.name == "403" {
								res.StatusCode = 403
							}
							res.Body = http.NoBody
							return res, nil
						}
						res.Header.Set("Content-Type", "video/mp2t")
						res.Body = silentRelayBody{r.Context()}
					} else {
						good.Add(1)
						select {
						case <-r.Context().Done():
							return nil, r.Context().Err()
						case <-time.After(time.Duration(tc.delay) * time.Second):
						}
						res.Header.Set("Content-Type", "application/vnd.apple.mpegurl")
						res.Body = io.NopCloser(strings.NewReader(emptyBackupList + "#EXTINF:2,\npiece.ts\n"))
					}
					return res, nil
				})}
				s := &Service{ctx: ctx, o: Options{Transcoder: &relayWaitProbe{fakeTranscoder: &fakeTranscoder{}}, HTTPClient: client, Now: time.Now, Logger: slog.New(slog.DiscardHandler)}, inputRelay: inputRelay{host: "unused.test", grants: make(map[[32]byte]*inputGrant), bySess: make(map[*session]*inputGrant)}}
				s.history.s = s
				if oneLine {
					s.o.DB = standbyAccounts(t)
				}
				c := Channel{ID: "channel", Kind: "iptv", OwnerStreamSources: true}
				for i := 0; i < tc.dead+2; i++ {
					id := fmt.Sprint(i)
					path := id + ".ts"
					if i == want {
						path = "good.m3u8"
					}
					src := StreamSource{ID: id, URL: "http://provider.test/" + path, Enabled: true}
					if oneLine {
						src.AuthSourceID = "account"
						hourly := 0
						if tc.name == "hourly" {
							hourly = 2
						}
						s.setSourceEntry("account", authEntry{limit: 1, perHour: hourly, at: time.Now()})
					}
					c.StreamSources = append(c.StreamSources, src)
				}
				if oneLine {
					c.SourceID = "account"
				}
				start := time.Now()
				var wg sync.WaitGroup
				for i := range tc.viewers {
					ss := &session{info: SessionInfo{ID: fmt.Sprint(i), Channel: c}, ctx: ctx, inputSource: c.StreamSources[0], inputURL: c.StreamSources[0].URL}
					if paced {
						if err := s.grantSteadyInput(ss, ss.inputSource, make(http.Header)); err != nil {
							t.Fatal(err)
						}
						if _, _, err := s.sniffInput(ctx, ss, 7); err != nil {
							t.Fatalf("primary sniff: %#v", err)
						}
					}
					p := s.newRelayProducer(ss, core.MediaInfo{Container: "hls"}, ss.caps, core.Decision{Container: "mpegts", VideoCopy: true}, 2*time.Second)
					wg.Go(func() {
						defer s.revokeInput(ss)
						defer p.close()
						if tc.name == "cold" || tc.name == "mixed" || tc.name == "two viewers" {
							limit := 15 * time.Second
							if i == 0 {
								limit = 4 * time.Second
							}
							wait, stop := context.WithTimeout(ctx, limit)
							defer stop()
							var err error
							if tc.name == "cold" && i == 0 {
								src := c.StreamSources[1]
								ss.inputSource, ss.inputURL = src, src.URL
								if err = s.grantInput(ss, src, nil); err != nil {
									t.Error(err)
									return
								}
								s.setInputAdmission(ss, true)
								_, _, err = s.sniffInput(wait, ss, 1)
							} else {
								err = p.switchSource(wait, ss, c, c.StreamSources[1], i != 0 || tc.name != "mixed")
							}
							if i == 0 {
								if err == nil || time.Since(start) != limit {
									t.Errorf("first waiter %v at %v", err, time.Since(start))
								}
								return
							}
							if err != nil {
								t.Errorf("second waiter %v", err)
							}
						} else {
							p.recover(ctx, "input stalled, backup available")
						}
						t.Logf("viewer %d switched after %v", i, time.Since(start))
						if ss.inputSource.ID != fmt.Sprint(want) || time.Since(start) > tc.limit {
							t.Errorf("viewer %d on %s after %v", i, ss.inputSource.ID, time.Since(start))
						}
					})
					synctest.Wait()
					time.Sleep(time.Millisecond)
				}
				wg.Wait()
				expected := tc.dead
				if first {
					expected = 0
				}

				if (tc.name == "cold" || tc.name == "mixed" || tc.name == "two viewers" || tc.name == "slow first" || tc.name == "hourly") && good.Load() != 1 {
					t.Errorf("slow backup attempts %d", good.Load())
				}
				if int(dead.Load()) != expected {
					t.Errorf("asked silent inputs %d times", dead.Load())
				}
			})
		})
	}
}

// A running copy has three cuts in its opening playlist, then no more bytes.
type stalledRelayCuts struct{ fakeHLS }

func (*stalledRelayCuts) ServePlaylist(w http.ResponseWriter, _ *http.Request) {
	fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:1.5,\n00000.ts\n#EXTINF:1.5,\n00001.ts\n#EXTINF:1.5,\n00002.ts\n")
}

func TestRelaySeesBackupAddedAfterTune(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		client := &http.Client{Transport: lifecycleTransport(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path != "/second.m3u8" {
				return nil, fmt.Errorf("unexpected input %s", r.URL.Path)
			}
			res := &http.Response{Request: r, StatusCode: 200, Header: make(http.Header)}
			res.Header.Set("Content-Type", "application/vnd.apple.mpegurl")
			res.Body = io.NopCloser(strings.NewReader(emptyBackupList + "#EXTINF:2,\npiece.ts\n"))
			return res, nil
		})}
		db := standbyAccounts(t)
		if _, err := db.Exec(`CREATE TABLE livetv_channels (id TEXT PRIMARY KEY, data TEXT);
			CREATE TABLE schema_migrations (component TEXT, version INTEGER);
			INSERT INTO schema_migrations VALUES (?, 1)`, streamArchiveBackfill); err != nil {
			t.Fatal(err)
		}
		s := &Service{ctx: ctx, o: Options{DB: db, Transcoder: &relayWaitProbe{fakeTranscoder: &fakeTranscoder{}}, HTTPClient: client, Now: time.Now, Logger: slog.New(slog.DiscardHandler)},
			inputRelay: inputRelay{host: "unused.test", grants: make(map[[32]byte]*inputGrant), bySess: make(map[*session]*inputGrant)}}
		s.history.s = s
		first := StreamSource{ID: "first", URL: "http://provider.test/first.ts", Enabled: true}
		second := StreamSource{ID: "second", URL: "http://provider.test/second.m3u8", Enabled: true}
		c := Channel{ID: "channel", Kind: "iptv", Enabled: true, OwnerStreamSources: true, StreamSources: []StreamSource{first}}
		save := func() {
			raw, err := marshalStoredChannel(c)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec("INSERT OR REPLACE INTO livetv_channels VALUES (?, ?)", c.ID, raw); err != nil {
				t.Fatal(err)
			}
		}
		save()
		ss := &session{ctx: ctx, info: SessionInfo{ID: "viewer", Channel: c}, inputSource: first, inputURL: first.URL}
		if err := s.grantSteadyInput(ss, first, nil); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.revokeInput(ss) })
		g := s.sessionGrant(ss)
		g.snap.Store(&healthSnap{h: UpstreamHealth{Kind: "ts"}})
		dec := core.Decision{Container: "mpegts", VideoCopy: true, AudioCopy: true}
		const cut = 1500 * time.Millisecond
		p := s.newRelayProducer(ss, core.MediaInfo{}, ss.caps, dec, cut)
		p.tl.slates = nil
		if err := p.adopt("primary", &stalledRelayCuts{}, func() {}, core.MediaInfo{}, dec, cut, true); err != nil {
			t.Fatal(err)
		}
		ss.owned = s.runRelay(ss, p)
		t.Cleanup(ss.owned.close)
		if err := ss.owned.tl.waitStarted(ctx); err != nil {
			t.Fatal(err)
		}
		c.StreamSources = append(c.StreamSources, second)
		save()
		silence := tapStallAfter + tapWatchInterval
		time.Sleep(silence)
		g.snap.Store(&healthSnap{h: UpstreamHealth{Kind: "ts", Stalled: true, Stalls: 1, DataAge: silence}})
		time.Sleep(200 * time.Millisecond)
		synctest.Wait()
		if got := ss.owned.relay.inputID(); got != second.ID {
			t.Fatalf("still on %q at the first stall, before any hard failure", got)
		}
	})
}
