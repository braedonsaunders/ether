package livetv

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type countedBody struct {
	io.ReadCloser
	closed func()
}

func (b *countedBody) Close() error { b.closed(); return b.ReadCloser.Close() }

// A provider sold by the connection sees one connection per playing
// channel: the sniff, the probe, ffmpeg and every other viewer of that
// channel share it, the account's limit refuses a further channel, and
// stopping the last viewer closes the connection before Stop returns.
func TestOneProviderConnectionPerChannel(t *testing.T) {
	var open, total atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !authenticated(r) {
			http.Error(w, "denied", http.StatusUnauthorized)
			return
		}
		total.Add(1)
		w.Header().Set("Content-Type", "video/mp2t")
		for i := 0; ; i++ {
			if _, err := fmt.Fprintf(w, "PKT\x00%04d", i); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(2 * time.Millisecond):
			}
		}
	}))
	defer up.Close()
	tc := &fakeTranscoder{}
	// Open is what Ether holds open. The provider hears of a closed connection later.
	client := &http.Client{Transport: lifecycleTransport(func(r *http.Request) (*http.Response, error) {
		res, err := up.Client().Transport.RoundTrip(r)
		if err == nil && res.Header.Get("Content-Type") == "video/mp2t" {
			open.Add(1)
			res.Body = &countedBody{ReadCloser: res.Body, closed: sync.OnceFunc(func() { open.Add(-1) })}
		}
		return res, err
	})}
	s := testService(t, Options{Transcoder: tc, HTTPClient: client})
	ctx := context.Background()
	playlist := "#EXTM3U\n#EXTINF:-1 tvg-id=\"one\",One\n" + up.URL + "/live/1.ts\n#EXTINF:-1 tvg-id=\"two\",Two\n" + up.URL + "/live/2.ts\n"
	if _, err := s.ImportSource(ctx, Source{ID: "provider", Name: "Provider", Auth: relayAuth(), Playlist: playlist}); err != nil {
		t.Fatal(err)
	}
	// The account allows one connection (an Xtream panel reports it).
	e, err := s.sourceEntry(ctx, "provider")
	if err != nil {
		t.Fatal(err)
	}
	e.limit = 1
	s.setSourceEntry("provider", e)
	cs, _ := s.Channels(ctx)
	one, two := cs[0], cs[1]

	first, err := s.Tune(ctx, &core.User{ID: 1}, one.ID, core.ClientCaps{})
	if err != nil {
		t.Fatal(err)
	}
	// ffprobe and ffmpeg both read the relay input from the first byte.
	input := tc.requests[0].InputURL
	for range 2 {
		res, err := http.Get(input)
		if err != nil {
			t.Fatal(err)
		}
		head := make([]byte, 8)
		_, err = io.ReadFull(res.Body, head)
		res.Body.Close()
		if err != nil || string(head) != "PKT\x000000" {
			t.Fatalf("reader started at %q: %v", head, err)
		}
	}
	// Leave one response unread while another subscriber reads from the
	// same tap. Reader backpressure is isolated from the producer.
	stalled, err := http.Get(input)
	if err != nil {
		t.Fatal(err)
	}
	defer stalled.Body.Close()
	fast, err := http.Get(input)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 16)
	_, err = io.ReadFull(fast.Body, buf)
	fast.Body.Close()
	if err != nil {
		t.Fatal("unread subscriber blocked another reader", err)
	}
	stalled.Body.Close()
	second, err := s.Tune(ctx, &core.User{ID: 2}, one.ID, core.ClientCaps{})
	if err != nil {
		t.Fatal(err)
	}
	if total.Load() != 1 {
		t.Fatalf("one channel, two viewers, %d provider connections", total.Load())
	}
	if _, err := s.Tune(ctx, &core.User{ID: 3}, two.ID, core.ClientCaps{}); !errors.Is(err, ErrProviderBusy) || !errors.Is(err, core.ErrStreamLimit) {
		t.Fatalf("second channel on a one-connection account: %v", err)
	}
	s.Stop(ctx, first.ID, &core.User{ID: 1})
	if s.inputRelay.taps.open("provider") != 1 {
		t.Fatal("the remaining viewer lost the shared connection")
	}
	s.Stop(ctx, second.ID, &core.User{ID: 2})
	if s.inputRelay.taps.open("provider") != 0 {
		t.Fatal("the connection outlived its last viewer")
	}
	if n := open.Load(); n != 0 {
		t.Fatalf("%d provider connections still open after the last viewer stopped", n)
	}
	third, err := s.Tune(ctx, &core.User{ID: 3}, two.ID, core.ClientCaps{})
	if err != nil {
		t.Fatalf("freed connection not reusable: %v", err)
	}
	s.Stop(ctx, third.ID, &core.User{ID: 3})
	if total.Load() != 2 {
		t.Fatalf("provider connections = %d", total.Load())
	}
}

// New provider streams are capped per hour.
func TestTapCapsNewProviderStreamsPerHour(t *testing.T) {
	var r tapRegistry
	now := time.Unix(1_000_000, 0)
	for i := range 3 {
		if err := r.reserveOpen("p", 3, now, now); err != nil {
			t.Fatalf("open %d: %v", i, err)
		}
	}
	if err := r.reserveOpen("p", 3, now.Add(time.Minute), now.Add(time.Minute)); !errors.Is(err, ErrProviderPaced) {
		t.Fatalf("fourth open in the hour: %v", err)
	}
	if err := r.reserveOpen("p", 3, now.Add(time.Hour+5*time.Second), now.Add(time.Hour+5*time.Second)); err != nil {
		t.Fatalf("after the hour: %v", err)
	}
}

// A booking that is given back leaves the hour as it was: the start of almost an hour ago
// still counts until its hour is over.
func TestABookingGivenBackForgetsNoEarlierStart(t *testing.T) {
	var r tapRegistry
	now := time.Now()
	for _, ago := range []time.Duration{time.Hour - 5*time.Second, time.Minute} {
		if err := r.reserveOpen("p", 2, now.Add(-ago), now.Add(-ago)); err != nil {
			t.Fatal(err)
		}
	}
	later := now.Add(10 * time.Second)
	if err := r.reserveOpen("p", 2, now, later); err == nil {
		r.giveBack("p", later, now)
	}
	if err := r.reserveOpen("p", 2, now, now); !errors.Is(err, ErrProviderPaced) {
		t.Fatalf("a third start within the hour: %v", err)
	}
}

// A slow background sourceEntry fill started before ImportSource/DeleteSource
// or setSourceEntry must not overwrite a fresher authCache entry once its DB
// query returns (PostgreSQL multi-connection pool race).
func TestAuthCacheRejectsStaleConcurrentFill(t *testing.T) {
	s := testService(t, Options{})
	ctx := context.Background()
	if _, err := s.ImportSource(ctx, Source{
		ID:       "provider",
		Name:     "Provider",
		Auth:     relayAuth(),
		Playlist: "#EXTM3U\n#EXTINF:-1 tvg-id=\"one\",One\nhttp://example.invalid/live/1.ts\n",
	}); err != nil {
		t.Fatal(err)
	}
	s.forgetSourceAuth("provider")

	// Simulate a background loop reading authCache.gen before a mutation, then
	// losing the race to setSourceEntry while its DB read is in flight.
	s.authCache.mu.Lock()
	staleGen := s.authCache.gen
	s.authCache.mu.Unlock()

	fresh := authEntry{limit: 1, at: s.o.Now()}
	s.setSourceEntry("provider", fresh)

	stale := authEntry{limit: 0, at: s.o.Now()}
	s.authCache.mu.Lock()
	if s.authCache.gen == staleGen {
		s.authCache.m["provider"] = stale
	}
	s.authCache.mu.Unlock()

	if got := s.sourceConnectionLimit(t.Context(), "provider"); got != 1 {
		t.Fatalf("stale background fill overwrote connection limit: got %d, want 1", got)
	}
}

func TestTapIgnoresIdleCallbackFromPreviousReader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tap := &upstreamTap{closedDone: make(chan struct{})}
		tap.cond = sync.NewCond(&tap.mu)
		defer tap.close(nil)
		tap.attach()
		tap.detach()
		previous := tap.idle

		tap.attach()
		tap.detach()
		// Simulate the old callback already queued as the tap lost and
		// regained its last reader. It cannot expire this idle period.
		previous.Reset(0)
		synctest.Wait()
		select {
		case <-tap.closedDone:
			t.Fatal("old idle callback closed the tap during a new idle period")
		default:
		}

		time.Sleep(tapIdle)
		synctest.Wait()
		select {
		case <-tap.closedDone:
		default:
			t.Fatal("tap did not close after its current idle period")
		}
	})
}

func TestSameKeyReopenWaitsForRetiringTap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var r tapRegistry
		tap, _, err := r.acquire("same", "provider", 1, &inputGrant{})
		if err != nil {
			t.Fatal(err)
		}
		body := &tapCloseBarrier{entered: make(chan struct{}), finish: make(chan struct{})}
		tap.body = body
		go tap.close(nil)
		<-body.entered
		release := sync.OnceFunc(func() { close(body.finish) })
		defer func() {
			release()
			<-tap.closedDone
		}()

		if joined, err := r.canJoinOrOpen("same", "provider", 1); joined || err != nil {
			t.Fatalf("same-key preflight = %t, %v", joined, err)
		}
		if _, err := r.canJoinOrOpen("other", "provider", 1); !errors.Is(err, ErrProviderBusy) {
			t.Fatalf("different-key preflight = %v", err)
		}

		done := make(chan error, 1)
		go func() {
			next, created, err := r.acquire("same", "provider", 1, &inputGrant{})
			if err == nil && (!created || next == tap) {
				err = errors.New("reopen did not create a new tap")
			}
			done <- err
		}()
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("reopen completed before the old body closed: %v", err)
		default:
		}
		release()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}

type tapCloseBarrier struct {
	entered, finish chan struct{}
}

func TestTapAllowsFirstTwoSecondBurstGap(t *testing.T) {
	tap := upstreamTap{ts: newTSSplicer()}
	if threshold := tap.stallThresholdLocked(0); threshold <= 2*time.Second {
		t.Fatalf("unmeasured cadence stalls before the second burst can arrive: %v", threshold)
	}
	tap.stallAfter = 3 * time.Second
	if threshold := tap.stallThresholdLocked(0); threshold != 3*time.Second {
		t.Fatalf("measured cadence deadline = %v, want 3s", threshold)
	}
}

func (b *tapCloseBarrier) Close() error {
	close(b.entered)
	<-b.finish
	return nil
}

// Using pipes for both sockets keeps reads, reconnects and watchdog ticks on
// the fake clock. The initial ring models media already indexed by the tap.
func TestTapBurstPauseRecovery(t *testing.T) {
	for _, tc := range []struct {
		name       string
		depth      time.Duration
		disconnect bool
		deadline   time.Duration
		noBytes    bool
		paceAhead  time.Duration
		learned    time.Duration
	}{
		{name: "learned short rhythm with runway", depth: 8 * time.Second, deadline: tapStallDeadline, learned: 5 * time.Second},
		{name: "learned short rhythm at floor", depth: 6 * time.Second, deadline: 5 * time.Second, learned: 5 * time.Second},
		{name: "deep reserve", depth: 17 * time.Second},
		{name: "unknown rhythm with runway", depth: 17 * time.Second, deadline: tapStallDeadline, learned: tapStallAfter},
		{name: "shallow reader", depth: time.Second, deadline: tapStallMax},
		{name: "empty reserve", deadline: tapStallMax},
		{name: "runway above floor", depth: 7 * time.Second, deadline: tapStallDeadline},
		{name: "runway at floor", depth: 6 * time.Second, deadline: tapStallMax},
		{name: "paced runway drains to the floor", depth: 5 * time.Second, paceAhead: 3 * time.Second, deadline: tapStallMax},
		{name: "hard deadline", depth: 17 * time.Second, deadline: tapStallDeadline},
		{name: "no bytes on new socket", depth: 17 * time.Second, deadline: tapStallMax, noBytes: true},
		{name: "dead socket", depth: 17 * time.Second, disconnect: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				primary, burst := io.Pipe()
				defer burst.Close()
				replacement, replacementWriter := io.Pipe()
				defer replacementWriter.Close()
				var opens atomic.Int32
				client := &http.Client{Transport: lifecycleTransport(func(r *http.Request) (*http.Response, error) {
					opens.Add(1)
					body := struct {
						io.Reader
						io.Closer
					}{io.MultiReader(strings.NewReader("G"), replacement), replacement}
					return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: body, Request: r}, nil
				})}
				s := &Service{o: Options{HTTPClient: client, Now: time.Now}, ctx: ctx}
				g := &inputGrant{ctx: ctx}
				now := time.Now()
				tap := &upstreamTap{
					svc: s, ctx: ctx, body: primary, rawURL: "http://provider.test/live.ts",
					ts: newTSSplicer(), refs: map[*inputGrant]struct{}{g: {}},
					lastData: now, epochStart: now, epochBytes: 4 * tsPacket, stallAfter: tapStallMax,
					ring: make([]byte, 3*tsPacket), written: 3 * tsPacket,
				}
				tap.cond = sync.NewCond(&tap.mu)
				tap.ts.clock = 17 * tsClockHz
				tap.marks = []tsMark{{off: 0}, {off: tsPacket, clock: tap.ts.clock - int64(tc.depth/time.Second)*tsClockHz}, {off: 2 * tsPacket, clock: tap.ts.clock}}
				if tc.noBytes {
					tap.epochBytes = 0
				}
				if tc.learned > 0 {
					tap.stallAfter = tc.learned
				}
				reader := &tapReader{g: g, off: tsPacket}
				tap.active = map[*tapReader]struct{}{{g: g}: {}, reader: {}}
				if tc.paceAhead > 0 {
					reader.pace = &tapPace{
						anchored: true, wall: now,
						clock: tap.marks[1].clock - int64(tc.paceAhead/time.Second)*tsClockHz,
					}
					decision := tap.stallDecisionLocked(now)
					if decision.minDepth != tc.depth+tc.paceAhead || decision.threshold != tapStallDeadline || decision.pictureThreshold != tapStallMax {
						t.Fatalf("unexpected paced stall decision: %+v", decision)
					}
				}
				if tc.depth == 0 {
					tap.active[&tapReader{g: g, off: tap.written}] = struct{}{}
				}
				defer tap.close(nil)
				go s.pumpTap(tap, tap.rawURL, primary)
				go tap.watch()
				synctest.Wait()

				if tc.disconnect {
					burst.CloseWithError(io.ErrUnexpectedEOF)
				} else {
					checkAt := tc.deadline
					if checkAt == 0 {
						checkAt = tapStallMax
					}
					time.Sleep(checkAt - 250*time.Millisecond)
					synctest.Wait()
					if opens.Load() != 0 {
						t.Fatalf("opened %d replacements before the expected decision", opens.Load())
					}
					time.Sleep(250 * time.Millisecond)
				}
				synctest.Wait()
				wantSplice := tc.disconnect || tc.deadline != 0
				if got := tap.reconnectCount(); (got != 0) != wantSplice || got != int(opens.Load()) {
					t.Fatalf("reconnects = %d, replacement opens = %d, want splice = %v", got, opens.Load(), wantSplice)
				}
				if !wantSplice {
					time.Sleep(time.Second)
					if _, err := burst.Write([]byte{0x47}); err != nil {
						t.Fatal(err)
					}
					synctest.Wait()
					if h, _ := g.snapHealth(); h.Stalled || opens.Load() != 0 {
						t.Fatalf("recovered burst: stalled = %v, replacement opens = %d", h.Stalled, opens.Load())
					}
				}
			})
		})
	}
}

func TestConcurrentTapReadersDoNotSharePaceAnchor(t *testing.T) {
	tap := &upstreamTap{
		active: map[*tapReader]struct{}{},
		ring:   make([]byte, 8192),
		ts:     &tsSplicer{clock: 4 * tsClockHz},
		marks: []tsMark{
			{off: 0, entry: 0, clock: 0, key: true},
			{off: 1880, entry: 1880, clock: 2 * tsClockHz, key: true},
			{off: 3760, entry: 3760, clock: 4 * tsClockHz, key: true},
		},
		written: 5640,
	}
	tap.cond = sync.NewCond(&tap.mu)
	g := &inputGrant{reserve: 12 * time.Second, tap: tap, ctx: context.Background()}
	tap.mu.Lock()
	rd1 := tap.addReaderLocked(g, 0)
	rd2 := tap.addReaderLocked(g, 1880)
	joinOff := tap.joinLocked(g, "keyframe")
	tap.mu.Unlock()

	if rd1.pace == nil || rd2.pace == nil {
		t.Fatalf("expected paced readers: rd1=%v rd2=%v", rd1.pace, rd2.pace)
	}
	if rd1.pace == rd2.pace {
		t.Fatal("concurrent readers on the same grant aliased the same tapPace anchor")
	}
	if joinOff != 1880 {
		t.Fatalf("join=keyframe picked offset %d, want 1880 (2s behind 4s head)", joinOff)
	}

	// Only the isolated reader is at the end of its current allowance.
	now := time.Now().Add(time.Minute)
	*rd1.pace = tapPace{anchored: true, wall: now}
	*rd2.pace = tapPace{anchored: true, wall: now, clock: -2 * tsClockHz}
	s := &Service{}
	ss := &session{}
	s.inputRelay.health.Store(ss, g)
	s.refillSteadyInput(ss)

	if rd2.pace.anchored || !rd1.pace.anchored {
		t.Fatalf("after refill, first reader anchored = %v, isolated reader anchored = %v", rd1.pace.anchored, rd2.pace.anchored)
	}
}

// A reader more than a minute behind catches up at a keyframe. While the source
// has sent none for that long, it reads on instead of starting over.
func TestALateReaderNeverGoesBack(t *testing.T) {
	const second = 188
	tap := &upstreamTap{active: map[*tapReader]struct{}{}, ring: make([]byte, 200*second), ts: &tsSplicer{clock: 100 * tsClockHz}, written: 100 * second}
	tap.cond = sync.NewCond(&tap.mu)
	for i := range int64(100) {
		tap.marks = append(tap.marks, tsMark{off: i * second, entry: i * second, clock: i * tsClockHz, key: i == 5})
	}
	rd := &tapReader{g: &inputGrant{steady: true}}
	buf := make([]byte, 10*second)
	off := int64(5 * second)
	for range 3 {
		_, next, err := tap.readAs(t.Context(), rd, off, buf)
		if err != nil || next != off+int64(len(buf)) {
			t.Fatalf("read at %d went on at %d, %v", off, next, err)
		}
		off = next
	}
	tap.marks[90].key = true
	if _, next, _ := tap.readAs(t.Context(), rd, off, buf); next != 100*second {
		t.Fatalf("with a keyframe near the live edge it went on at %d", next)
	}
}

// A burst larger than the buffer pushes out nothing a reader has still to get. One that
// fell too far behind gets no room, and neither does a buffer nobody reads.
func TestTapMakesRoomForABurst(t *testing.T) {
	for name, tc := range map[string]struct {
		behind time.Duration
		reads  bool
		want   bool
	}{
		"reader keeps up": {behind: 20 * time.Second, reads: true, want: true},
		"reader doesn't":  {behind: 2 * tapUnreadMax, reads: true},
		"nobody reads":    {},
	} {
		t.Run(name, func(t *testing.T) {
			tap := &upstreamTap{ts: newTSSplicer(), active: map[*tapReader]struct{}{}}
			tap.allocRingLocked(100 * tsPacket)
			defer func() { tapRingInUse.Add(-tap.ringBytes) }()
			tap.writeLocked(bytes.Repeat([]byte{1}, 90*tsPacket))
			tap.ts.clock = int64(tc.behind/time.Second) * tsClockHz
			tap.marks = []tsMark{{}, {off: 89 * tsPacket, entry: 89 * tsPacket, clock: tap.ts.clock}}
			if tc.reads {
				tap.active[&tapReader{g: &inputGrant{}}] = struct{}{}
			}
			burst := bytes.Repeat([]byte{2}, 150*tsPacket)
			tap.roomLocked(len(burst))
			tap.writeLocked(burst)
			if kept := tap.ringStartLocked() == 0; kept != tc.want {
				t.Fatalf("kept everything = %v with %d bytes, want %v", kept, len(tap.ring), tc.want)
			}
			if tc.want && (tap.ring[0] != 1 || tap.ring[90*tsPacket-1] != 1 || tap.ring[90*tsPacket] != 2) {
				t.Fatal("the bytes moved")
			}
		})
	}
}

// A larger buffer doesn't bring back what was pushed out before it grew: a reader that
// had missed it skips forward, and is never given empty bytes.
func TestTapGrowthKeepsWhatIsGone(t *testing.T) {
	tap := &upstreamTap{ts: newTSSplicer(), active: map[*tapReader]struct{}{}}
	tap.cond = sync.NewCond(&tap.mu)
	tap.allocRingLocked(100 * tsPacket)
	defer func() { tapRingInUse.Add(-tap.ringBytes) }()
	tap.writeLocked(bytes.Repeat([]byte{1}, 150*tsPacket))
	tap.enlargeLocked(400 * tsPacket)
	if start := tap.ringStartLocked(); start != 50*tsPacket {
		t.Fatalf("the buffer begins at packet %d, want 50", start/tsPacket)
	}
	p := make([]byte, 4*tsPacket)
	n, _, err := tap.read(context.Background(), 10*tsPacket, p)
	if err != nil || n == 0 || bytes.IndexByte(p[:n], 0) >= 0 {
		t.Fatalf("read %d bytes with empty ones among them, error %v", n, err)
	}
}
