package playback

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptrace"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/segcache"
)

// Concurrent ranges share one simulated downstream link. The manager
// serves the player through the engine and its ordinary disk cache.
type previewLine struct {
	size, bps int64
	link      chan struct{}
}

func (l *previewLine) RoundTrip(req *http.Request) (*http.Response, error) {
	var a, b int64
	if _, err := fmt.Sscanf(req.Header.Get("Range"), "bytes=%d-%d", &a, &b); err != nil {
		return nil, err
	}
	ctx := req.Context()
	if trace := httptrace.ContextClientTrace(ctx); trace != nil && trace.GotConn != nil {
		trace.GotConn(httptrace.GotConnInfo{})
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(80 * time.Millisecond):
	}
	return &http.Response{Request: req, StatusCode: 206, ContentLength: b - a + 1,
		Header: http.Header{"Content-Range": {fmt.Sprintf("bytes %d-%d/%d", a, b, l.size)}},
		Body:   io.NopCloser(io.LimitReader(previewBody{ctx, l}, b-a+1))}, nil
}

type previewBody struct {
	ctx  context.Context
	line *previewLine
}

func (b previewBody) Read(p []byte) (int, error) {
	l := b.line
	select {
	case <-b.ctx.Done():
		return 0, b.ctx.Err()
	case l.link <- struct{}{}:
	}
	defer func() { <-l.link }()
	// Rotate competing flows at least every 10 ms. A fixed 64 KiB
	// turn on a 6 Mbit/s line adds 87 ms of scheduling noise per flow.
	n := min(len(p), 64<<10, int(l.bps/100))
	select {
	case <-b.ctx.Done():
		return 0, b.ctx.Err()
	case <-time.After(time.Second * time.Duration(n) / time.Duration(l.bps)):
	}
	clear(p[:n])
	return n, nil
}

type previewCase struct{ film, line, ahead int64 }
type previewRun struct {
	allowed           [3]int
	looks, stalls     int
	start, wait, jump time.Duration
	cost              core.PreviewCost
}

func TestPreviewLine(t *testing.T) {
	for _, tc := range []previewCase{{4, 100, 20}, {8, 100, 60}, {25, 1000, 5}, {80, 120, 5}, {25, 30, 20}} {
		t.Run(fmt.Sprintf("%d/%d/%d", tc.film, tc.line, tc.ahead), func(t *testing.T) {
			var r, with previewRun
			synctest.Test(t, func(t *testing.T) { r = runPreviewLine(t, tc, false) })
			synctest.Test(t, func(t *testing.T) { with = runPreviewLine(t, tc, true) })
			t.Logf("base %+v with %+v", r, with)
			if r.stalls != 0 || with.stalls > r.stalls || with.start > r.start+100*time.Millisecond || with.jump > r.jump+100*time.Millisecond {
				t.Error("play delayed")
			}
			struggling := tc.line*4 < tc.film*5
			if struggling {
				if with.cost.Requests != 0 {
					t.Error("sent during trouble")
				}
			} else if with.cost.Asked != 32<<20 || with.cost.Received == 0 {
				t.Error("did not exercise the full allowance")
			}
			for _, run := range []previewRun{r, with} {
				for _, n := range run.allowed {
					if struggling && n != 0 || !struggling && n*10 < run.looks*9 {
						t.Errorf("approved %d of %d checks", n, run.looks)
					}
				}
			}
		})
	}
}

func fetchOnLine(m *Manager, src core.PreviewSource, i int64) core.PreviewCost {
	ctx, err := m.PreviewBudget(m.ctx, previewTestInput, 10*time.Minute)
	if err != nil {
		return core.PreviewCost{}
	}
	// Ask for distinct whole runs beyond the player and the read-ahead.
	off := (src.Size() / 2) &^ ((1 << 20) - 1)
	cost, _ := src.FillPreview(ctx, off+i*(4<<20), 4<<20)
	return cost
}

func runPreviewLine(t *testing.T, tc previewCase, load bool) (r previewRun) {
	const seconds = 1800
	rate := tc.film * 125000
	line := &previewLine{size: rate * seconds, bps: tc.line * 125000, link: make(chan struct{}, 1)}
	log := slog.New(slog.DiscardHandler)
	disk, err := segcache.Open(t.TempDir(), 4<<30, log)
	if err != nil {
		t.Fatal(err)
	}
	defer disk.Close()
	if err := disk.Account(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := disk.Pin("A", "playback:live"); err != nil {
		t.Fatal(err)
	}
	svc := debrid.NewService(config.Debrid{Providers: []config.DebridProvider{{ID: "account", Kind: config.DebridRealDebrid, Enabled: true, APIKey: "fixture"}}}, debrid.Options{})
	eng := debrid.NewEngine(svc, debrid.EngineOptions{Cache: disk, Logger: log, HedgeDelay: -1, WrapMediaTransport: func(http.RoundTripper) http.RoundTripper { return line }})
	defer eng.Close()
	payload := debrid.Payload{ReleaseID: "A", Provider: "account", Kind: config.DebridRealDebrid, InfoHash: "0123456789012345678901234567890123456789", Path: "film.mkv", Size: line.size, URL: "https://media.example/film", Expires: time.Now().Add(time.Hour)}
	src, err := eng.Open(t.Context(), "A", payload.Encode())
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	src.(core.PlaybackDurationSetter).SetPlaybackDuration(seconds * time.Second)
	s := newSession("play", identity{}, &core.User{}, core.ClientCaps{}, &core.Title{}, "", time.Now())
	defer s.stopCancel()
	s.registered = true
	s.viewing.watched = 2 * time.Minute // credit carried over from an earlier source
	s.decision = core.DecisionDirectPlay
	info := core.MediaInfo{Size: line.size, Duration: seconds * time.Second}
	for i := int64(0); i < seconds; i += 2 {
		info.Keyframes = append(info.Keyframes, core.KeyframePoint{Time: time.Duration(i) * time.Second, Offset: i * rate})
	}
	g := &generation{sess: s, res: &core.Resolution{Release: core.Release{ID: "A", Protocol: core.ProtocolTorrent}}, src: src, info: info, ctx: t.Context()}
	s.cur, s.virtualGen = g, g
	g.warmReads = new(core.WarmReadWindow)
	g.tmap = TimeMap{Size: line.size, Duration: info.Duration, Points: indexPointsOf(info.Keyframes)}
	m := &Manager{ctx: t.Context(), log: log, sessions: map[string]*session{s.id: s}, tokens: map[string]*generation{"play/one": g}, now: time.Now}
	m.opts.defaults()
	m.deps.Cache = disk
	m.deps.Engine = eng
	defer m.wg.Wait()
	defer s.reserve.stop()
	m.bufs.New = func() any { buf := make([]byte, m.opts.ChunkSize); return &buf }
	var h *bufferedHLS
	m.deps.HLSLookup = func(string) (core.HLSSession, bool) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if h == nil {
			return nil, false
		}
		return h, true
	}
	const ticks = 90
	// Keep one HTTP response open. The pipe applies player backpressure
	// independently of the engine's own read-ahead.
	player, writer := io.Pipe()
	defer player.Close()
	ctx := core.WithPlaybackDelivery(t.Context())
	go func() {
		err := m.streamClient(ctx, writer, s, 0, (tc.ahead+ticks)*rate)
		writer.CloseWithError(err)
	}()
	before := time.Now()
	if _, err := io.CopyN(io.Discard, player, 1); err != nil {
		t.Fatal(err)
	}
	r.start = time.Since(before)
	if _, err := io.CopyN(io.Discard, player, tc.ahead*rate-1); err != nil {
		t.Fatal(err)
	}
	// Refills can take several seconds. Viewer reports continue while
	// the player still has pictures to show.
	demand := make(chan struct{}, ticks)
	arrivals := make(chan time.Duration, ticks)
	go func() {
		for range demand {
			at := time.Now()
			if _, err := io.CopyN(io.Discard, player, rate); err != nil {
				t.Error(err)
				arrivals <- -1
				return
			}
			arrivals <- time.Since(at)
		}
	}()
	defer close(demand)
	buffered := tc.ahead
	arrive := func() {
		waited := <-arrivals
		if waited < 0 {
			t.Fatal("player refill failed")
		}
		r.wait = max(r.wait, waited)
		buffered++
	}
	done := make(chan core.PreviewCost, 1)
	var pending bool
	var next time.Time
	collect := func(c core.PreviewCost) {
		r.cost.Requests += c.Requests
		r.cost.Asked += c.Asked
		r.cost.Received += c.Received
		pending = false
		if c.Requests == 0 {
			next = time.Time{}
		}
	}
	reasons := map[string]int{}
	for i := int64(0); i < ticks; i++ {
		pos := time.Duration(i) * time.Second
		synctest.Wait()
		for len(arrivals) > 0 {
			arrive()
		}
		if buffered == 0 {
			r.stalls++
			m.PlaybackSessionProgress(s.id, pos, "buffering")
			arrive()
		}
		m.PlaybackSessionProgress(s.id, pos, "playing")
		if pos%m.opts.SpeedCheckInterval == 0 {
			m.speedEvidence(s, g, time.Now())
		}
		for j, kind := range []core.DecisionKind{core.DecisionDirectPlay, core.DecisionRemux, core.DecisionTranscode} {
			s.mu.Lock()
			s.decision = kind
			if j > 0 {
				// Publish four seconds at a time on the direct delivery
				// trace. This checks the reserve gate without running an encoder.
				h = &bufferedHLS{buffer: core.RecoveryBuffer{Position: pos, ReadyUntil: (pos/(4*time.Second) + 3) * 4 * time.Second}}
			}
			s.mu.Unlock()
			reason := m.PreviewFetchReason(previewTestInput)
			if i < 30 {
				if reason == "" {
					t.Fatal("allowed during startup")
				}
				continue
			}
			if reason == "" {
				r.allowed[j]++
			} else if j == 0 {
				reasons[reason]++
			}
		}
		s.mu.Lock()
		s.decision, h = core.DecisionDirectPlay, nil
		s.mu.Unlock()
		if i >= 30 {
			r.looks++
		}
		demand <- struct{}{}
		buffered--
		// Offer a turn four times per second. Only sends spend
		// the five-second place. A local refusal leaves the turn open.
		for range 4 {
			time.Sleep(time.Second / 4)
			if !load || i < 30 {
				continue
			}
			synctest.Wait()
			select {
			case c := <-done:
				collect(c)
			default:
			}
			if !pending && !time.Now().Before(next) && r.cost.Asked < 32<<20 {
				pending = true
				next = time.Now().Add(5 * time.Second)
				slot := int64(r.cost.Requests)
				go func() { done <- fetchOnLine(m, src.(core.PreviewSource), slot) }()
				synctest.Wait()
			}
		}
	}
	for buffered < tc.ahead {
		arrive()
	}
	if _, err := io.Copy(io.Discard, player); err != nil {
		t.Fatal(err)
	}
	before = time.Now()
	if err := m.streamClient(ctx, io.Discard, s, 400*rate, rate); err != nil {
		t.Fatal(err)
	}
	r.jump = time.Since(before)
	if pending {
		collect(<-done)
	}
	t.Logf("direct refusals %v", reasons)
	return r
}
