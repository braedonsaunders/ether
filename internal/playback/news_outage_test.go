package playback

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/archive/archivetest"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/iso/isotest"
	"github.com/braedonsaunders/ether/internal/par2/par2test"
	"github.com/braedonsaunders/ether/internal/stream"
	"github.com/braedonsaunders/ether/internal/transcode"
	"github.com/braedonsaunders/ether/internal/usenet"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

// newsEngine opens the release "news" through the real news layer.
type newsEngine struct {
	core.Engine
	news *stream.Engine
	doc  []byte
}

func (e newsEngine) Open(ctx context.Context, id string, doc []byte) (core.MediaSource, error) {
	if id == "news" {
		return e.news.Open(ctx, id, e.doc)
	}
	return e.Engine.Open(ctx, id, doc)
}

func (e newsEngine) Prefetch(context.Context, string, []byte, int64, int64) error { return nil }

func damagedNewsPost(t *testing.T, layout, fault string) (newsEngine, func(), []byte) {
	t.Helper()
	const name = "Example.1999.mkv"
	film := decoyMKV(time.Minute, 1_100_000)
	files := make(map[string][]byte)
	part, file, slot := 256<<10, 0, 0
	switch layout {
	case "PAR2":
		// An index without recovery blocks lets repair start but cannot fill the gap.
		files[name] = film
		files["Example.1999.par2"], _ = par2test.Index(64<<10, []par2test.File{{Name: name, Data: film}})
	case "RAR4":
		volumes, err := archivetest.BuildRAR([]archivetest.RARFile{{Name: name, Data: film}},
			archivetest.RAROptions{Version: 4, VolumeSize: 150_000})
		if err != nil {
			t.Fatal(err)
		}
		for i, vol := range volumes {
			files[fmt.Sprintf("f%02dq9Xk3Pq9LmZr7Tb2Wc8Hn4", i)] = vol
		}
		part, file = 50_000, len(volumes)/2
	case "ISO", "ISO subdirectory":
		path := name
		part, slot = 18*2048, 1 // the root directory starts at sector 18
		if layout == "ISO subdirectory" {
			// The disc walker skips an unreadable subdirectory.
			path, part = "Movies/"+name, 19*2048
		}
		files["disc.iso"] = isotest.Build("DISC", []isotest.File{{Path: path, Data: film}})
	}
	a := nntptest.Start(t, nntptest.Options{Pipe: true})
	b := nntptest.Start(t, nntptest.Options{Pipe: true})
	post, err := a.Post(files, part, nntptest.PostOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Post(files, part, nntptest.PostOptions{}); err != nil {
		t.Fatal(err)
	}
	id := post.Files[file].Segments[slot].MessageID
	drop := func(cmd, arg string) nntptest.Fault {
		return nntptest.Fault{Drop: cmd == "BODY" && arg == id}
	}
	if fault == "both drop" {
		a.SetFault(drop)
	} else if fault == "absent and drop" {
		a.SetMissing(true, id)
	} else if err := a.Corrupt(id); err != nil {
		t.Fatal(err)
	}
	if fault == "confirmed" {
		b.SetMissing(true, id)
	} else {
		b.SetFault(drop)
	}
	restore := func() {
		a.SetFault(nil)
		b.SetFault(nil)
	}
	second := b.Provider("backup", 4)
	second.Priority = 1
	silent := slog.New(slog.NewTextHandler(io.Discard, nil))
	fetcher := usenet.New([]config.UsenetProvider{a.Provider("primary", 4), second}, usenet.Options{
		Logger: silent, MinIdle: -1, KeepAlive: -1, Retries: -1, FailThreshold: 100, DialContext: nntptest.Dialer(a, b),
	})
	t.Cleanup(func() { fetcher.Close() })
	engine := stream.New(fetcher, nil, stream.Options{Repair: config.Repair{Enabled: layout == "PAR2"}}, silent)
	t.Cleanup(func() { engine.Close() })
	return newsEngine{news: engine, doc: post.NZB}, restore, film
}

func TestNewsLayoutDuringOutage(t *testing.T) {
	for _, layout := range []string{"RAR4", "ISO", "ISO subdirectory"} {
		for _, fault := range []string{"damaged and drop", "both drop", "absent and drop", "confirmed"} {
			t.Run(layout+"/"+fault, func(t *testing.T) {
				e, restore, film := damagedNewsPost(t, layout, fault)
				src, err := e.Open(t.Context(), "news", nil)
				if err == nil {
					src.Close()
					t.Fatal("opened despite unreadable layout")
				}
				if !permanentSourceFailure(err) || core.ConclusiveDamage(err) != (fault == "confirmed") {
					t.Errorf("layout verdict: %v, conclusive=%t", err, core.ConclusiveDamage(err))
				}
				if fault == "confirmed" {
					return
				}
				restore()
				src, err = e.Open(t.Context(), "news", nil)
				if err != nil {
					t.Fatal(err)
				}
				defer src.Close()
				got := make([]byte, len(film))
				if n, err := src.ReadAt(got, 0); err != nil || n != len(film) || !bytes.Equal(got, film) {
					t.Fatalf("read after recovery: %d bytes, %v, exact bytes: %v", n, err, bytes.Equal(got, film))
				}
			})
		}
	}
}

func TestDamagedArticleDuringNewsOutage(t *testing.T) {
	for _, layout := range []string{"PAR2", "RAR4", "ISO"} {
		for _, fault := range []string{"damaged and drop", "both drop", "confirmed"} {
			if layout == "PAR2" && fault == "both drop" {
				continue
			}
			t.Run(layout+"/"+fault, func(t *testing.T) {
				e, restore, film := damagedNewsPost(t, layout, fault)
				size := int64(len(film))
				h := newHarness(t, []*fakeRelease{mkv("news", size, time.Minute)}, []string{"news"}, func(h *harness, _ *Options) {
					e.Engine = h.engine
					h.testEngine = e
					h.nativeProbe = func(ctx context.Context, src core.MediaSource) (*core.MediaInfo, error) {
						return transcode.ProbeSource(ctx, src, src.Size())
					}
				})
				h.resolver.candidates[0].Protocol = core.ProtocolUsenet
				if _, err := h.m.Prepare(t.Context(), owner, movieKey, defaultCaps("tv")); err == nil {
					t.Fatal("opened despite unreadable article")
				}
				if layout == "PAR2" && e.news.Stats().RepairAttempts == 0 {
					t.Error("no PAR2 repair attempt")
				}
				confirmed := fault == "confirmed"
				if bad := h.resolver.isBad("news"); bad != confirmed {
					t.Errorf("bad mark = %t, want %t", bad, confirmed)
				}
				if confirmed {
					return
				}

				restore()
				h.clock.Advance(6 * time.Second) // past the ordinary five-second prepare failure
				ps := h.prepare(owner, movieKey, "tv")
				h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionDirectPlay})
				var got bytes.Buffer
				if err := h.m.streamClient(t.Context(), &got, h.m.lookup(ps.ID), 0, size); err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(got.Bytes(), film) {
					t.Fatalf("wrong film after provider recovery (%d bytes)", got.Len())
				}
			})
		}
	}
}

// lineConn is a connection that is cut, or goes silent, while the line is out.
type lineConn struct {
	net.Conn
	out   func() time.Duration
	quiet bool
	done  chan struct{}
}

func (c *lineConn) Read(p []byte) (int, error) {
	if d := c.out(); d > 0 {
		if !c.quiet {
			return 0, syscall.ECONNRESET
		}
		select {
		case <-c.done:
			return 0, net.ErrClosed
		case <-time.After(d):
		}
	}
	return c.Conn.Read(p)
}

func (c *lineConn) Close() error {
	select {
	case <-c.done:
	default:
		close(c.done)
	}
	return c.Conn.Close()
}

// An unpublished first segment must keep its GET while the encoder waits
// for the news connection. NoteStalledInput would end that GET with a 503.
type openingNewsHLS struct {
	*fakeHLS
	t *testing.T
}

func (*openingNewsHLS) RecoveryBuffer() core.RecoveryBuffer { return core.RecoveryBuffer{} }
func (h *openingNewsHLS) NoteStalledInput(_ string, _ time.Duration, _ time.Time, pending func() bool) {
	if pending() {
		h.t.Error("first segment refused during the outage")
	}
}

// A film whose news server goes away in the middle. The watch over reads that bring
// nothing leaves the read alone while it can only wait for a connection, and the watch
// over the encoder of a converted film knows why nothing comes.
func TestAFilmWaitsForANewsServerThatWentAway(t *testing.T) {
	const size, from, n = 24 << 20, 16 << 20, 2 << 20
	for _, tc := range []struct {
		name      string
		out       time.Duration
		hangs     bool          // a new connection isn't refused, it gets no answer
		slow      time.Duration // the first articles after that take so long
		quiet     bool          // the connections stay and nothing comes
		late      bool          // the old server goes away after a switch
		opening   bool
		reported  bool
		converted bool          // an encoder reads the film, not the player
		openAfter time.Duration // how long the alternate takes to open
		lacks     bool          // the service doesn't have the other copy
		torrent   bool          // another copy, not on the news server
		whole     bool          // the response has all its bytes
		after, by time.Duration // when it ends, or the other copy plays
		plays     string
	}{
		{name: "refused for 10 s", out: 10 * time.Second, whole: true, after: 10 * time.Second, by: 16 * time.Second, plays: "news"},
		{name: "refused for 35 s", out: 35 * time.Second, whole: true, after: 35 * time.Second, by: 41 * time.Second, plays: "news"},
		{name: "no answer for 35 s", out: 35 * time.Second, hangs: true, whole: true, after: 35 * time.Second, by: 41 * time.Second, plays: "news"},
		{name: "back, but slow at first", out: 12 * time.Second, slow: 4 * time.Second, whole: true, after: 16 * time.Second, by: 22 * time.Second, plays: "news"},
		{name: "converted start two seconds into 35 s outage", opening: true, converted: true, out: 35 * time.Second, whole: true, after: 35 * time.Second, by: 41 * time.Second, plays: "news"},
		{name: "converted provisional play during outage", opening: true, reported: true, converted: true, out: 35 * time.Second, whole: true, after: 35 * time.Second, by: 41 * time.Second, plays: "news"},
		{name: "converted, refused for 25 s", out: 25 * time.Second, converted: true, whole: true, after: 25 * time.Second, by: 31 * time.Second, plays: "news"},
		{name: "converted with a torrent before outage", late: true, after: time.Second, converted: true, out: 35 * time.Second, torrent: true, by: 2 * time.Second, plays: "other"},
		{name: "converted with a torrent", converted: true, out: 35 * time.Second, torrent: true, by: 20 * time.Second, plays: "other"},
		{name: "converted opening with a torrent", opening: true, converted: true, out: 35 * time.Second, torrent: true, by: 20 * time.Second, plays: "other"},
		{name: "with a torrent", out: 35 * time.Second, torrent: true, by: 20 * time.Second, plays: "other"},
		{name: "with a torrent that opens later", out: 35 * time.Second, torrent: true, openAfter: 4 * time.Second, after: 4 * time.Second, by: 8 * time.Second, plays: "other"},
		{name: "with a torrent the service lacks", out: 35 * time.Second, torrent: true, lacks: true, whole: true, after: 35 * time.Second, by: 41 * time.Second, plays: "news"},
		{name: "connections that stay silent", out: 35 * time.Second, quiet: true, after: 8 * time.Second, by: 12 * time.Second, plays: "news"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv := nntptest.Start(t, nntptest.Options{Pipe: true, Latency: 20 * time.Millisecond})
				film := decoyMKV(time.Minute, size)
				posted, err := srv.Post(map[string][]byte{"The.Signal.1999.1080p.mkv": film}, 256<<10, nntptest.PostOptions{})
				if err != nil {
					t.Fatal(err)
				}
				var back, retiredDials, retiredBodies atomic.Int64
				var watched atomic.Pointer[generation]
				out := func() time.Duration { return time.Until(time.Unix(0, back.Load())) }
				silent := slog.New(slog.NewTextHandler(io.Discard, nil))
				fetcher := usenet.New([]config.UsenetProvider{srv.Provider("news", 4)}, usenet.Options{Logger: silent, MinIdle: -1, KeepAlive: -1,
					DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
						if old := watched.Load(); old != nil && old.ctx.Err() != nil {
							retiredDials.Add(1)
						}
						if d := out(); d > 0 {
							if !tc.hangs {
								return nil, &net.OpError{Op: "dial", Net: network, Err: syscall.ECONNREFUSED}
							}
							if err := sleepWithin(ctx, nil, d); err != nil {
								return nil, err
							}
						}
						c, err := srv.Dial(ctx, network, addr)
						if err != nil {
							return nil, err
						}
						return &lineConn{Conn: c, out: out, quiet: tc.quiet, done: make(chan struct{})}, nil
					}})
				defer fetcher.Close()
				engine := stream.New(fetcher, nil, stream.Options{}, silent)
				defer engine.Close()
				copies := []*fakeRelease{mkv("news", size, time.Minute)}
				ids := []string{"news"}
				if tc.torrent {
					copies, ids = append(copies, mkv("other", size, time.Minute)), append(ids, "other")
				}
				h := newBubbleHarness(t, copies, ids, func(h *harness, o *Options) {
					o.Now, o.SpeedCheckInterval = time.Now, 2*time.Second
					h.testEngine = newsEngine{Engine: h.engine, news: engine, doc: posted.NZB}
					h.nativeProbe = func(ctx context.Context, src core.MediaSource) (*core.MediaInfo, error) {
						info := &core.MediaInfo{Container: "mkv", Size: size, Duration: time.Minute}
						if src.ReleaseID() == "news" {
							read, err := transcode.ProbeSource(ctx, src, src.Size())
							if err != nil {
								return nil, err
							}
							info = read
						}
						info.Streams = []core.StreamInfo{{Type: "video", Codec: "h264", Height: 1080}, {Index: 1, Type: "audio", Codec: "aac"}}
						return info, nil
					}
				})
				h.resolver.candidates[0].Protocol = core.ProtocolUsenet
				if tc.torrent {
					h.resolver.candidates[1].Protocol = core.ProtocolTorrent
				}
				h.m.deps.FetchNZB = func(ctx context.Context, r core.Release) ([]byte, error) {
					if tc.openAfter > 0 && r.ID == "other" {
						if err := sleepWithin(ctx, nil, tc.openAfter); err != nil {
							return nil, err
						}
					}
					if tc.lacks && r.ID == "other" {
						return nil, core.ErrNotAvailable
					}
					return []byte("nzb-" + r.ID), nil
				}
				ps := h.prepare(owner, movieKey, "tv")
				h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionDirectPlay})
				s := h.m.lookup(ps.ID)
				<-s.current().indexReady
				if tc.opening {
					output := &openingNewsHLS{h.tr.addHLS(ps.ID), t}
					h.m.deps.HLSLookup = func(string) (core.HLSSession, bool) { return output, true }
					if tc.reported {
						// A provisional playing timeline can precede the first segment.
						h.m.PlaybackSessionProgress(ps.ID, 0, "playing")
					}
				} else {
					if err := h.m.streamClient(t.Context(), io.Discard, s, 0, 1<<20); err != nil {
						t.Fatal(err)
					}
					s.mu.Lock()
					s.viewerState = "playing"
					s.mu.Unlock()
				}

				began := time.Now()
				var outageStarted chan struct{}
				var bodiesBefore int
				if tc.late {
					outageStarted = make(chan struct{})
					bodiesBefore = srv.Stats().Commands["BODY"]
					g := s.current()
					watched.Store(g)
					// Start the old encoder range before changing copies. The
					// provider would still be holding it when the outage begins.
					srv.SetFault(func(cmd, _ string) nntptest.Fault {
						if cmd == "BODY" {
							if s.current() != g {
								retiredBodies.Add(1)
							}
							return nntptest.Fault{Delay: 4 * time.Second}
						}
						return nntptest.Fault{}
					})
					time.AfterFunc(time.Second, func() {
						if g.waitsForConnection() || !h.m.startDownFailover(s, g, 40*time.Second, failoverOpts{reason: "switch before outage", hardStall: true}) {
							t.Error("could not switch while connected")
						}
					})
					time.AfterFunc(3*time.Second, func() {
						defer close(outageStarted)
						if s.current() == g {
							t.Error("outage preceded the switch")
						}
						back.Store(began.Add(tc.out).UnixNano())
						fetcher.Redial()
					})
				} else {
					back.Store(began.Add(tc.out).UnixNano())
				}
				if !tc.quiet && !tc.late {
					fetcher.Redial() // the server closed what was open
				}
				if tc.slow > 0 {
					srv.SetFault(func(cmd, _ string) nntptest.Fault {
						if cmd == "BODY" && time.Since(began) < tc.out+tc.slow-time.Second {
							return nntptest.Fault{Delay: tc.slow}
						}
						return nntptest.Fault{}
					})
				}
				var got bytes.Buffer
				if tc.converted {
					h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionTranscode})
					wait := tc.out
					if tc.opening {
						time.Sleep(2 * time.Second)
						wait -= 2 * time.Second
						h.m.NotePlayRequest(ps.ID, time.Now())
					}
					err = encoderReads(t, h, s, &got, from, n, wait)
				} else {
					err = h.m.streamClient(t.Context(), &got, s, from, n)
				}
				if tc.opening && h.m.lookup(ps.ID) == nil {
					t.Fatal("play ended before the first segment")
				}
				asked := 0
				for tc.torrent && s.current().releaseID() != "other" && time.Since(began) < tc.out {
					time.Sleep(time.Second) // and the player asks again
					got.Reset()
					asked, err = asked+1, h.m.streamClient(t.Context(), &got, s, from, n)
					if err == nil {
						break
					}
				}
				if asked > 1 && tc.lacks {
					t.Errorf("the player had to ask %d times more", asked)
				}
				if took := time.Since(began); took < tc.after || took > tc.by {
					t.Errorf("it took %v and ended with %v, want %v to %v", took, err, tc.after, tc.by)
				}
				if whole := err == nil && s.current().releaseID() == "news" && bytes.Equal(got.Bytes(), film[from:from+n]); whole != tc.whole {
					t.Errorf("%d bytes, then %v", got.Len(), err)
				}
				if tc.late {
					if err != nil || srv.Stats().Commands["BODY"] <= bodiesBefore {
						t.Fatalf("old encoder range did not retire after a provider read: %v", err)
					}
					<-outageStarted
					var replacement bytes.Buffer
					err := encoderReads(t, h, s, &replacement, from, n, 0)
					if err != nil || replacement.Len() != n {
						t.Errorf("replacement encoder range during the outage: %d bytes, %v", replacement.Len(), err)
					}
					synctest.Wait()
					if bodies, opened := retiredBodies.Load(), retiredDials.Load(); bodies != 0 || opened != 0 {
						t.Errorf("retired provider received %d article requests and %d dial attempts", bodies, opened)
					}
				}
				if tc.quiet && !errors.Is(err, core.ErrSourceUnavailable) {
					t.Errorf("the response ended with %v", err)
				}
				if id := s.current().releaseID(); id != tc.plays {
					t.Errorf("plays %s, want %s", id, tc.plays)
				}
				if h.m.releaseNeedsStallVerification(movieKey, "news") != tc.quiet {
					t.Error("the copy is taken for one that stalls, or a silent one isn't")
				}
			})
		})
	}
}

// encoderReads reads a part of the film as FFmpeg does. While the news server is out its
// watch has to hear that the input waits for it.
func encoderReads(t *testing.T, h *harness, s *session, w *bytes.Buffer, from, n int64, out time.Duration) error {
	g := s.current()
	scope := inputLease(t, h.m, s.id, s.sources)
	if err := scope.ClaimInput(func(error) {}); err != nil {
		return err
	}
	input := h.m.urlFor(g)
	headers, err := scope.HeadersForInput(input)
	if err != nil {
		return err
	}
	r := httptest.NewRequest(http.MethodGet, input, nil)
	r.SetPathValue("session", s.id)
	r.SetPathValue("token", g.token)
	r.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", from, from+n-1))
	for name, value := range headers {
		r.Header.Set(name, value)
	}
	if out > 0 {
		for _, at := range []time.Duration{5 * time.Second, out - time.Second, out + 10*time.Second} {
			time.AfterFunc(at, func() {
				if waits := scope.EncoderInputRefused(); waits != (at < out && s.current() == g) && (at != 5*time.Second || s.current() == g) {
					t.Errorf("after %v the encoder's input waits for the server: %v", at, waits)
				}
			})
		}
	}
	answer := httptest.NewRecorder()
	answer.Body = w
	h.m.serveLoopback(answer, r)
	if out == 0 && answer.Code != http.StatusPartialContent {
		return fmt.Errorf("replacement encoder range returned HTTP %d", answer.Code)
	}
	return nil
}

type intermittentNews struct {
	core.MediaSource
	outages map[int64]time.Duration
	away    atomic.Bool
}

func (s *intermittentNews) WaitsForConnection() bool   { return s.away.Load() }
func (*intermittentNews) UsesUsenetReadCallback() bool { return true }
func (s *intermittentNews) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	if d := s.outages[off]; d > 0 {
		if try := core.UsenetPlaybackDemandFrom(ctx).Elsewhere; try != nil {
			s.away.Store(true)
			defer s.away.Store(false)
			try()
			try()
			if err := sleepWithin(ctx, nil, d); err != nil {
				return 0, err
			}
		}
	}
	return s.ReadAt(p, off)
}

type slowNewsViewer struct{}

func (slowNewsViewer) Write(p []byte) (int, error) { time.Sleep(time.Second); return len(p), nil }

func TestNewsSwitchBelongsToBlockedRead(t *testing.T) {
	const size = 32 << 20
	for _, tc := range []struct {
		name    string
		outages map[int64]time.Duration
		opens   int32
		change  bool
	}{
		{"resumes", map[int64]time.Duration{4 << 20: 2 * time.Second}, 1, false},
		{"stays away", map[int64]time.Duration{8 << 20: 20 * time.Second}, 1, true},
		{"adjacent", map[int64]time.Duration{4 << 20: 2 * time.Second, (4 << 20) + (256 << 10): 20 * time.Second}, 1, true},
		{"slow success", map[int64]time.Duration{8 << 20: 20 * time.Second}, 1, true},
		{"slow adjacent", map[int64]time.Duration{4 << 20: 2 * time.Second, (4 << 20) + (256 << 10): 20 * time.Second}, 1, true},
		{"slow miss", map[int64]time.Duration{4 << 20: 2 * time.Second, (4 << 20) + (256 << 10): 20 * time.Second}, 2, true},
		{"first misses", map[int64]time.Duration{4 << 20: 2 * time.Second, (4 << 20) + (256 << 10): 20 * time.Second}, 2, true},
		{"both miss", map[int64]time.Duration{4 << 20: 2 * time.Second, (4 << 20) + (256 << 10): 9 * time.Second}, 2, false},
		{"twice", map[int64]time.Duration{4 << 20: 2 * time.Second, 12 << 20: 20 * time.Second}, 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				slow := tc.name == "slow success" || tc.name == "slow miss" || tc.name == "slow adjacent"
				h := newBubbleHarness(t, []*fakeRelease{mkv("news", size, time.Minute), mkv("other", size, time.Minute)}, []string{"news", "other"}, func(h *harness, o *Options) {
					o.Now = time.Now
					if slow {
						o.SpeedCheckInterval = 250 * time.Millisecond
					}
					o.ChunkSize = 256 << 10
					o.ReadAhead = 1
					h.engine.wrap = func(id string, src core.MediaSource) core.MediaSource {
						if id == "news" {
							return &intermittentNews{MediaSource: src, outages: tc.outages}
						}
						return src
					}
				})
				h.resolver.candidates[0].Protocol = core.ProtocolUsenet
				h.resolver.candidates[1].Protocol = core.ProtocolTorrent
				var opens atomic.Int32
				h.m.deps.FetchNZB = func(ctx context.Context, r core.Release) ([]byte, error) {
					if r.ID == "other" {
						attempt := opens.Add(1)
						delay := 4 * time.Second
						if tc.name == "slow success" || tc.name == "slow adjacent" {
							delay = 12 * time.Second
						}
						if tc.name == "slow miss" {
							delay = 6 * time.Second
						}
						if err := sleepWithin(ctx, nil, delay); err != nil {
							return nil, err
						}
						if tc.name == "both miss" || (tc.name == "first misses" || tc.name == "slow miss") && attempt == 1 {
							return nil, core.ErrNotAvailable
						}
					}
					return []byte("nzb-" + r.ID), nil
				}
				ps := h.prepare(owner, movieKey, "tv")
				h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionDirectPlay})
				s := h.m.lookup(ps.ID)
				g := s.current()
				<-g.indexReady
				synctest.Wait()
				s.mu.Lock()
				s.startupReady = true // the viewer is already in the film
				// Production returns a nil interface on a miss. The fake
				// returns a typed nil that the stall watch takes for HLS.
				h.m.deps.HLSLookup = func(string) (core.HLSSession, bool) { return nil, false }
				s.mu.Unlock()
				var log bytes.Buffer
				h.m.log = slog.New(slog.NewTextHandler(&log, nil))
				n, re, we := h.m.copyRange(t.Context(), slowNewsViewer{}, g, 0, 16<<20, func(int) {}, false, nil)
				synctest.Wait()
				if (s.current() != g) != tc.change || opens.Load() != tc.opens || !tc.change && n != 16<<20 {
					t.Errorf("got %d bytes, %v %v, opens %d, changed %v", n, re, we, opens.Load(), s.current() != g)
				}
				if slow && g.awayAt.Load() == 0 {
					t.Error("stall watch never ran")
				}
				if tc.change && s.directRestartAt != g.directFailureTime(n) {
					t.Errorf("wanted switch at %v for byte %d, log %s", g.directFailureTime(n), n, log.String())
				}
			})
		})
	}
}

func TestDepartingNewsReaderLeavesSharedArticleWaiting(t *testing.T) {
	for _, mode := range []string{"none", "leave", "switch", "late refusal", "encoder leave", "encoder switch", "alone"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const size, part = 24 << 20, 256 << 10
				srv := nntptest.Start(t, nntptest.Options{Pipe: true})
				film := decoyMKV(time.Minute, size)
				posted, err := srv.Post(map[string][]byte{"The.Signal.1999.1080p.mkv": film}, part, nntptest.PostOptions{})
				if err != nil {
					t.Fatal(err)
				}
				release := make(chan struct{})
				var down atomic.Bool
				fetcher := usenet.New([]config.UsenetProvider{srv.Provider("news", 4)}, usenet.Options{MinIdle: -1, KeepAlive: -1, DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
					if down.Load() {
						select {
						case <-release:
						case <-ctx.Done():
							return nil, ctx.Err()
						}
						return nil, &net.OpError{Op: "dial", Net: network, Err: syscall.ECONNREFUSED}
					}
					return srv.Dial(ctx, network, addr)
				}})
				defer fetcher.Close()
				engine := stream.New(fetcher, nil, stream.Options{}, slog.New(slog.DiscardHandler))
				defer engine.Close()
				copies, ids := []*fakeRelease{mkv("news", size, time.Minute)}, []string{"news"}
				if mode != "none" {
					copies = append(copies, mkv("other", size, time.Minute))
					ids = append(ids, "other")
				}
				h := newBubbleHarness(t, copies, ids, func(h *harness, o *Options) {
					o.Now = time.Now
					h.testEngine = newsEngine{Engine: h.engine, news: engine, doc: posted.NZB}
					h.nativeProbe = func(context.Context, core.MediaSource) (*core.MediaInfo, error) {
						return &core.MediaInfo{Container: "mkv", Size: size, Duration: time.Minute, Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Height: 1080}, {Index: 1, Type: "audio", Codec: "aac"}}}, nil
					}
				})
				h.resolver.candidates[0].Protocol = core.ProtocolUsenet
				if mode != "none" {
					h.resolver.candidates[1].Protocol = core.ProtocolTorrent
				}
				ps := h.prepare(owner, movieKey, "tv")
				h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionDirectPlay})
				g := h.m.lookup(ps.ID).current()
				<-g.indexReady
				synctest.Wait()
				// Each viewer owns its source handle, even on the same article.
				other, err := engine.Open(t.Context(), "news", posted.NZB)
				if err != nil {
					t.Fatal(err)
				}
				defer other.Close()
				down.Store(true)
				fetcher.Redial()
				const off = 16 << 20
				ctx, leave := context.WithCancelCause(t.Context())
				defer leave(nil)
				encoder := mode == "encoder leave" || mode == "encoder switch"
				a, done := h.m.withUsenetPlaybackDemand(ctx, g, encoder, off, leave, new(atomic.Pointer[int64]))
				first := make(chan error, 1)
				read := g.src.(core.ContextReaderAt).ReadAtContext
				go func() { _, err := read(a, make([]byte, part), off); first <- err }()
				synctest.Wait()
				if mode == "alone" {
					leave(context.Canceled)
					synctest.Wait()
					select {
					case <-first:
					case <-time.After(time.Second):
						t.Fatal("last reader waited")
					}
					close(release)
					return
				}
				before := engine.Stats().Coalesced
				got := make([]byte, part)
				second := make(chan error, 1)
				go func() { _, err := other.(core.ContextReaderAt).ReadAtContext(t.Context(), got, off); second <- err }()
				synctest.Wait()
				if engine.Stats().Coalesced == before {
					t.Fatal("second reader did not join")
				}
				if mode != "none" && !h.m.playsElsewhere(g.sess) {
					t.Fatal("alternate unavailable before departure")
				}
				if mode == "switch" || mode == "encoder switch" || mode == "late refusal" {
					if mode == "late refusal" {
						// A different range of the same film changes copy while the
						// first range still waits for its first refusal.
						if !g.acquire() {
							t.Fatal("old range already retired")
						}
						defer g.release()
						otherCtx, stop := context.WithCancelCause(t.Context())
						defer stop(nil)
						otherRange, end := h.m.withUsenetPlaybackDemand(otherCtx, g, false, off+part, stop, new(atomic.Pointer[int64]))
						defer end()
						go func() { _, _ = read(otherRange, make([]byte, part), off+part) }()
						synctest.Wait()
						core.UsenetPlaybackDemandFrom(otherRange).Elsewhere()
						synctest.Wait()
						if core.UsenetPlaybackDemandFrom(a).Elsewhere() {
							t.Error("late callback affected shared fetch")
						}
					} else if encoder {
						if !h.m.startDownFailover(g.sess, g, g.directFailureTime(off), failoverOpts{hardStall: true, strictDirect: true}) {
							t.Fatal("switch refused")
						}
					} else {
						core.UsenetPlaybackDemandFrom(a).Elsewhere()
					}
					synctest.Wait()
					if g.sess.current() == g {
						t.Fatal("did not switch")
					}
					if !encoder {
						select {
						case <-first:
						case <-time.After(time.Second):
							t.Fatal("switched reader not woken")
						}
					}
				} else {
					leave(context.Canceled)
					<-first
					if done != nil {
						done()
					}
				}
				close(release)
				if core.UsenetPlaybackDemandFrom(a).Elsewhere() {
					t.Error("departed reader claims another copy")
				}
				time.AfterFunc(2*time.Second, func() { down.Store(false) })
				if err := <-second; err != nil || !bytes.Equal(got, film[off:off+part]) {
					t.Fatalf("second reader lost article: %v", err)
				}
			})
		})
	}
}
