package livetv

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/transcode"
)

// standbyTestDecoder has a picture ready at once until it is closed.
type standbyTestDecoder struct {
	mu     sync.Mutex
	closed bool
	served int
}

func (d *standbyTestDecoder) Next(ctx context.Context) (transcode.RawFrame, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return transcode.RawFrame{}, errors.New("decoder closed")
	}
	if err := ctx.Err(); err != nil {
		return transcode.RawFrame{}, err
	}
	d.served++
	return transcode.RawFrame{Video: []byte{1}}, nil
}

func (d *standbyTestDecoder) frames() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.served
}

func (d *standbyTestDecoder) Close() error {
	d.mu.Lock()
	d.closed = true
	d.mu.Unlock()
	return nil
}

// waitParked waits until the standby has decoded one frame more than its
// buffer holds beyond the read ones: it is then blocked handing that frame
// over, which is where an unadopted standby rests.
func waitParked(t *testing.T, sb *steadyStandby, read int) {
	t.Helper()
	synctest.Wait()
	if got, want := sb.decoder.(*standbyTestDecoder).frames(), read+cap(sb.frames)+1; got != want {
		t.Fatalf("the standby rests after %d frames, want %d", got, want)
	}
}

// newParkedStandby opens a standby on a live planner context and waits until
// it is parked on its full frame buffer.
func newParkedStandby(t *testing.T, ctx context.Context) *steadyStandby {
	t.Helper()
	sb := startSteadyStandby(ctx, StreamSource{ID: "backup"}, nil, &standbyTestDecoder{}, 1)
	waitParked(t, sb, 0)
	return sb
}

// closeAtOnce runs close, which must wait for nothing. On a hang the planner
// context is cancelled so the goroutine does not outlive the test.
func closeAtOnce(t *testing.T, cancel context.CancelFunc, stop func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		stop()
		close(done)
	}()
	synctest.Wait()
	select {
	case <-done:
	default:
		cancel()
		<-done
		t.Fatal("close did not return while the standby's frame buffer was full")
	}
}

// Dropping a standby nobody adopted returns at once, though its decoder is
// parked on a full frame buffer while the broadcast keeps running.
func TestSteadyStandbyCloseWithFullBuffer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		sb := newParkedStandby(t, ctx)
		closeAtOnce(t, cancel, func() { sb.close(nil) })
	})
}

// An adopted standby keeps handing out the frames it buffered, and closing
// it while nobody reads returns at once and ends with an error, never a
// zero frame.
func TestSteadyStandbyAdoptedCloseWithFullBuffer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		sb := newParkedStandby(t, ctx)
		d := sb.adopt()
		if _, err := d.Next(ctx); err != nil {
			t.Fatalf("adopted standby: %v", err)
		}
		if _, err := d.Next(ctx); err != nil {
			t.Fatalf("adopted standby after the buffered frame: %v", err)
		}
		waitParked(t, sb, 2)
		closeAtOnce(t, cancel, func() { d.Close() })
		for range cap(sb.frames) + 1 {
			frame, err := d.Next(ctx)
			if err != nil {
				return
			}
			if frame.Video == nil {
				t.Fatal("closed standby returned a zero frame without an error")
			}
		}
		t.Fatal("closed standby kept returning frames")
	})
}

func TestWatchStandbyUsesReserveAndSocketHealth(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		// The fake decoder never reads the relay URL. No listener or provider
		// socket is needed to exercise opening and parking the standby.
		s := &Service{
			ctx: ctx, o: Options{Now: time.Now, Logger: slog.New(slog.DiscardHandler)},
			inputRelay: inputRelay{
				host: "unused.test", grants: make(map[[32]byte]*inputGrant), bySess: make(map[*session]*inputGrant),
			},
		}
		primary := StreamSource{ID: "primary", URL: "http://provider.test/primary.ts", Enabled: true}
		backup := StreamSource{ID: "backup", URL: "http://provider.test/backup.ts", Enabled: true}
		ss := &session{}
		g := &inputGrant{ctx: ctx}
		s.inputRelay.health.Store(ss, g)
		decoder := &providerBroadcastDecoder{}
		decoder.decodedAt.Store(time.Now().UnixNano())
		var opens atomic.Int32
		p := &providerBroadcastPlanner{
			s: s, channel: Channel{ID: "channel", StreamSources: []StreamSource{primary, backup}},
			ladder: &steadyLadder{}, format: transcode.RawFormat{FPSNum: 30, FPSDen: 1},
			attempt: &steadyAttempt{src: primary, link: &steadyLink{ss: ss}, decoder: decoder},
			runner: &broadcastFakeRunner{decoder: func(context.Context, transcode.DecoderRequest) (transcode.Decoder, error) {
				opens.Add(1)
				return &standbyTestDecoder{}, nil
			}},
		}
		defer func() {
			cancel()
			synctest.Wait()
			p.standby.close(s)
		}()
		h := UpstreamHealth{Kind: "ts", Connected: true, LiveSocket: true, StallAfter: 12 * time.Second, DataAge: 9 * time.Second, ReserveDepth: 17 * time.Second}
		g.snap.Store(&healthSnap{h: h})
		go p.watchStandby(ctx)
		time.Sleep(9 * time.Second)
		synctest.Wait()
		if opens.Load() != 0 {
			t.Fatalf("opened %d standbys during a buffered burst pause", opens.Load())
		}

		h.Connected, h.Stalled, h.DataAge = false, true, 12*time.Second
		g.snap.Store(&healthSnap{h: h})
		decoder.decodedAt.Store(time.Now().UnixNano()) // still decoding the buffered reserve
		time.Sleep(250 * time.Millisecond)
		synctest.Wait()
		if opens.Load() != 0 {
			t.Fatalf("opened %d standbys for a stalled socket with reserve", opens.Load())
		}

		h.LiveSocket, h.bufferedEOFReconnect = false, true
		g.snap.Store(&healthSnap{h: h})
		time.Sleep(250 * time.Millisecond)
		synctest.Wait()
		if opens.Load() != 0 {
			t.Fatalf("opened %d standbys during a buffered EOF reconnect", opens.Load())
		}

		h.bufferedEOFReconnect = false
		g.snap.Store(&healthSnap{h: h})
		time.Sleep(250 * time.Millisecond)
		synctest.Wait()
		if opens.Load() != 1 {
			t.Fatalf("opened %d standbys after the first EOF reconnect failed, want 1", opens.Load())
		}
	})
}

// One login often has one place, and the silent input holds it. A backup that is
// refused beside it is asked once, then the input is left for it, and stays closed
// until the backup shows a picture. An input that sends again within four seconds
// keeps its place.
func TestASilentInputIsLeftForABackupThatNeedsItsPlace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		s := &Service{
			ctx: ctx, o: Options{Now: time.Now, Logger: slog.New(slog.DiscardHandler)},
			inputRelay: inputRelay{
				host: "unused.test", grants: make(map[[32]byte]*inputGrant), bySess: make(map[*session]*inputGrant),
			},
		}
		s.history.s = s
		primary := StreamSource{ID: "primary", URL: "http://provider.test/primary.ts", Enabled: true}
		backup := StreamSource{ID: "backup", URL: "http://provider.test/backup.ts", Enabled: true}
		ss := &session{}
		g := &inputGrant{ctx: ctx}
		s.inputRelay.health.Store(ss, g)
		var opens, left atomic.Int32
		answers := func(status int) {
			door := &s.inputRelay.door
			_ = door.enter(ctx, openingKey("channel", backup.ID))
			door.failed(openingKey("channel", backup.ID), &TuneError{UpstreamStatus: status})
		}
		answers(http.StatusServiceUnavailable)
		p := &providerBroadcastPlanner{
			s: s, channel: Channel{ID: "channel", StreamSources: []StreamSource{primary, backup}},
			ladder: newSteadyLadder(), format: transcode.RawFormat{FPSNum: 30, FPSDen: 1}, retry: func() { left.Add(1) },
			runner: &broadcastFakeRunner{decoder: func(context.Context, transcode.DecoderRequest) (transcode.Decoder, error) {
				opens.Add(1)
				return &standbyTestDecoder{closed: true}, nil // refused
			}},
		}
		defer func() {
			cancel()
			synctest.Wait()
		}()
		plays := func(src StreamSource, at time.Time) {
			decoder := &providerBroadcastDecoder{}
			if !at.IsZero() {
				decoder.decodedAt.Store(at.UnixNano())
			}
			p.mu.Lock()
			p.attempt = &steadyAttempt{src: src, link: &steadyLink{ss: ss}, decoder: decoder}
			p.mu.Unlock()
		}
		silent := func(from, to time.Duration) {
			for age := from; age <= to; age += 250 * time.Millisecond {
				g.snap.Store(&healthSnap{h: UpstreamHealth{Kind: "ts", Stalled: true, LiveSocket: true, DataAge: age}})
				time.Sleep(250 * time.Millisecond)
				synctest.Wait()
			}
		}
		expect := func(when string, wantOpens, wantLeft int32) {
			t.Helper()
			if opens.Load() != wantOpens || left.Load() != wantLeft {
				t.Fatalf("%s: the backup was opened %d times and the input left %d times, want %d and %d", when, opens.Load(), left.Load(), wantOpens, wantLeft)
			}
		}
		plays(primary, time.Now())
		go p.watchStandby(ctx)
		silent(2250*time.Millisecond, 3*time.Second)
		expect("silent for three seconds", 1, 0)
		g.snap.Store(&healthSnap{h: UpstreamHealth{Kind: "ts", Connected: true, LiveSocket: true, ReserveDepth: 5 * time.Second}})
		plays(primary, time.Now())
		time.Sleep(500 * time.Millisecond)
		synctest.Wait()
		expect("sends again", 1, 0)

		plays(primary, time.Now())
		silent(2250*time.Millisecond, 5*time.Second)
		expect("silent for good", 2, 1)
		if p.attempt != nil || p.ladder.next != backup.ID {
			t.Fatalf("goes on with %q", p.ladder.next)
		}

		g.snap.Store(&healthSnap{h: UpstreamHealth{Kind: "ts"}})
		plays(backup, time.Time{})
		time.Sleep(3 * time.Second)
		synctest.Wait()
		expect("the backup opens", 2, 1)
		plays(backup, time.Now())
		time.Sleep(time.Second)
		synctest.Wait()
		if opens.Load() == 2 {
			t.Fatal("the input left is no backup any more")
		}
	})
}

// A backup that is worth nothing must not cost the input that was only silent.
func TestASilentInputIsLeftOnceForABackupThatShowsNothing(t *testing.T) {
	for name, tc := range map[string]struct {
		why  error
		left int32
	}{
		"no place":       {&TuneError{UpstreamStatus: http.StatusServiceUnavailable}, 1},
		"refused":        {&TuneError{UpstreamStatus: 458}, 1},
		"no such stream": {&TuneError{UpstreamStatus: http.StatusNotFound}, 0},
		"no answer":      {errors.New("connection refused"), 0},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				s := &Service{
					ctx: ctx, o: Options{Now: time.Now, Logger: slog.New(slog.DiscardHandler)},
					inputRelay: inputRelay{
						host: "unused.test", grants: make(map[[32]byte]*inputGrant), bySess: make(map[*session]*inputGrant),
					},
				}
				s.history.s = s
				primary := StreamSource{ID: "primary", URL: "http://provider.test/primary.ts", Enabled: true}
				backup := StreamSource{ID: "backup", URL: "http://provider.test/backup.ts", Enabled: true}
				ss := &session{}
				g := &inputGrant{ctx: ctx}
				s.inputRelay.health.Store(ss, g)
				_ = s.inputRelay.door.enter(ctx, openingKey("channel", backup.ID))
				s.inputRelay.door.failed(openingKey("channel", backup.ID), tc.why)
				var left atomic.Int32
				p := &providerBroadcastPlanner{
					s: s, channel: Channel{ID: "channel", StreamSources: []StreamSource{primary, backup}}, firstAired: true,
					ladder: newSteadyLadder(), format: transcode.RawFormat{FPSNum: 30, FPSDen: 1}, retry: func() { left.Add(1) },
					runner: &broadcastFakeRunner{decoder: func(context.Context, transcode.DecoderRequest) (transcode.Decoder, error) {
						return &standbyTestDecoder{closed: true}, nil
					}},
				}
				defer func() {
					cancel()
					synctest.Wait()
				}()
				silent := func() {
					decoder := &providerBroadcastDecoder{planner: p}
					decoder.decodedAt.Store(time.Now().UnixNano())
					p.mu.Lock()
					p.attempt = &steadyAttempt{src: primary, link: &steadyLink{ss: ss}, decoder: decoder}
					p.mu.Unlock()
					for age := 2250 * time.Millisecond; age <= 10*time.Second; age += 250 * time.Millisecond {
						g.snap.Store(&healthSnap{h: UpstreamHealth{Kind: "ts", Stalled: true, LiveSocket: true, DataAge: age}})
						time.Sleep(250 * time.Millisecond)
						synctest.Wait()
					}
				}
				go p.watchStandby(ctx)
				silent()
				if left.Load() != tc.left {
					t.Fatalf("left %d times, want %d", left.Load(), tc.left)
				}
				if tc.left == 0 {
					return
				}
				p.mu.Lock()
				p.attempt = &steadyAttempt{src: backup, link: &steadyLink{ss: &session{}}, decoder: &providerBroadcastDecoder{planner: p}}
				p.mu.Unlock()
				p.failed(errors.New("refused"))
				if p.ladder.next != primary.ID {
					t.Fatalf("goes on with %q", p.ladder.next)
				}

				// Refused as well: the place is not free yet, and it is the
				// backup's turn as long as the ladder says.
				p.mu.Lock()
				p.attempt = &steadyAttempt{src: primary, link: &steadyLink{ss: ss}, decoder: &providerBroadcastDecoder{planner: p}}
				p.mu.Unlock()
				time.Sleep(time.Second)
				synctest.Wait()
				if left.Load() != tc.left {
					t.Fatal("given up without an answer")
				}
				_ = s.inputRelay.door.enter(ctx, openingKey("channel", primary.ID))
				s.inputRelay.door.failed(openingKey("channel", primary.ID), tc.why)
				time.Sleep(250 * time.Millisecond)
				synctest.Wait()
				if left.Load() != tc.left+1 || p.ladder.next != backup.ID {
					t.Fatalf("goes on with %q while the place is taken", p.ladder.next)
				}
				p.mu.Lock()
				p.attempt = &steadyAttempt{src: backup, link: &steadyLink{ss: &session{}}, decoder: &providerBroadcastDecoder{planner: p}}
				p.mu.Unlock()
				p.failed(errors.New("refused"))
				if p.ladder.next != backup.ID {
					t.Fatalf("a good backup gets one try only, then %q", p.ladder.next)
				}

				silent()
				if left.Load() != tc.left+1 {
					t.Fatal("left again for a backup that showed nothing")
				}
			})
		})
	}
}
