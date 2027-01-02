package livetv

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// leftChannels starts channels for an app for lists that asks for nothing after that, and
// returns a later press of the same sign-in.
func leftChannels(t *testing.T, s *Service, names ...string) (context.Context, *deviceSwitch) {
	t.Helper()
	for _, name := range names {
		caps := iptvCaps("xtream", name)
		caps.App = "one"
		info, err := s.Tune(t.Context(), &core.User{ID: 1}, strictChannel(t, s, name), caps)
		if err != nil {
			t.Fatal(name, err)
		}
		s.mu.Lock()
		ss := s.sessions[info.ID]
		s.mu.Unlock()
		ss.mu.Lock()
		long := time.Now().Add(-time.Hour)
		ss.readyAt = long
		ss.heard.Store(&long)
		ss.mu.Unlock()
	}
	caps := iptvCaps("xtream", "next")
	caps.App = "one"
	ctx, tx := s.beginDeviceSwitch(t.Context(), 1, caps, "next")
	t.Cleanup(tx.abort)
	return ctx, tx
}

func (s *Service) channelsOpen() int { s.mu.Lock(); defer s.mu.Unlock(); return len(s.sessions) }

// A press that was given up ends nothing any more. Another sign-in ends nothing of this one.
func TestAPressThatIsOverEndsNothing(t *testing.T) {
	o, media := strictMedia(t)
	s := strictService(t, o, newStrictProvider(t, media, 3, http.StatusForbidden, 0), 3, false)
	_, tx := leftChannels(t, s, "C0")
	over, cancel := context.WithCancel(t.Context())
	cancel()
	if tx.endLeft(over, need{}) || s.channelsOpen() != 1 {
		t.Error("a press that was given up ended a channel")
	}
	tx.caps.App = "two"
	if tx.endLeft(t.Context(), need{}) || s.channelsOpen() != 1 {
		t.Error("a press of another sign-in ended the channel")
	}
	tx.caps.App = "one"
	if !tx.endLeft(t.Context(), need{}) || s.channelsOpen() != 0 {
		t.Error("the press ended nothing")
	}
}

// Several inputs are tried at once for one press. Together they end one channel.
func TestInputsTriedAtOnceEndOneChannel(t *testing.T) {
	o, media := strictMedia(t)
	s := strictService(t, o, newStrictProvider(t, media, 4, http.StatusForbidden, 0), 4, false)
	ctx, _ := leftChannels(t, s, "C0", "C1", "C2", "C3")
	var at sync.WaitGroup
	var all sync.WaitGroup
	at.Add(1)
	var made atomic.Int32
	for range 4 {
		all.Go(func() {
			at.Wait()
			if s.makeRoom(ctx, need{}) {
				made.Add(1)
			}
		})
	}
	at.Done()
	all.Wait()
	if made.Load() != 1 || s.channelsOpen() != 3 {
		t.Errorf("%d inputs got a place, %d of four channels are left", made.Load(), s.channelsOpen())
	}
}

// Three inputs of one account find it full while a channel of the viewer may still be left.
func TestThreeInputsWaitForOneLine(t *testing.T) {
	o, media := strictMedia(t)
	p := newStrictProvider(t, media, 1, 458, 0)
	l := newListServer(t, o, p, "xtream", 0, 0, 0)
	c, err := l.s.Channel(t.Context(), strictChannel(t, l.s, "C1"))
	if err != nil {
		t.Fatal(err)
	}
	c.Transcode = true
	c.StreamSources = nil
	for _, path := range []string{"/1.ts", "/2.ts", "/3.ts"} {
		c.StreamSources = append(c.StreamSources, StreamSource{Name: path, URL: p.URL + path, Enabled: true, AuthSourceID: "p"})
	}
	if _, err := l.s.SaveChannel(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	l.television("C0", "index.m3u8").stop()
	if next := l.television("C1", "index.m3u8"); next.status != http.StatusOK {
		t.Errorf("%d %s", next.status, next.text)
	}
}

// The inputs of one press that find an account full share one wait.
func TestTheInputsOfAPressShareOneWait(t *testing.T) {
	o, media := strictMedia(t)
	s := strictService(t, o, newStrictProvider(t, media, 4, http.StatusForbidden, 0), 4, false)
	ctx, tx := leftChannels(t, s, "C0", "C1")
	var wait leaving
	var all sync.WaitGroup
	for range 4 {
		all.Go(func() {
			for range 50 {
				wait.worth(ctx, tx, need{})
			}
		})
	}
	all.Wait()
}

// An app reads a channel in one long answer and goes on with it in pieces.
func TestAnAppGoesOnInPieces(t *testing.T) {
	o, media := strictMedia(t)
	s := strictService(t, o, newStrictProvider(t, media, 1, http.StatusForbidden, 0), 1, false)
	caps := iptvCaps("m3u", "C0")
	caps.HLSContainers = []string{"mpegts"}
	info, err := s.Tune(t.Context(), &core.User{ID: 1}, strictChannel(t, s, "C0"), caps)
	if err != nil {
		t.Fatal(err)
	}
	reading, leave := context.WithCancel(t.Context())
	tv := &slowTelevision{ResponseRecorder: httptest.NewRecorder(), began: make(chan struct{}), goOn: make(chan struct{})}
	close(tv.goOn)
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.ServeContinuous(tv, httptest.NewRequestWithContext(reading, http.MethodGet, "/stream.ts", nil), info.ID, &core.User{ID: 1})
	}()
	<-tv.began
	leave()
	<-done
	defer playsList(t.Context(), s, info.ID, 1)()
	sleepCtx(t.Context(), leftFor+2*time.Second)
	if !s.Running(info.ID) {
		t.Error("the channel ended while its app went on reading it")
	}
}

// Channels of an account keep ending. Whoever waits for its line asks for it all the same.
func TestClosingsPutATurnOffOnlyForAWhile(t *testing.T) {
	s := testService(t, Options{})
	taps := &s.inputRelay.taps
	ctx, stop := context.WithTimeout(t.Context(), time.Minute)
	defer stop()
	go func() {
		for ctx.Err() == nil {
			taps.noteProviderRelease("p", false, time.Now())
			time.Sleep(lineNoticed / 4)
		}
	}()
	since := time.Now()
	if _, err := s.awaitTurn(ctx, Channel{ID: "c", SourceID: "p"}, StreamSource{ID: "c"}, lineTurn{since: since, at: since.Add(lineNoticed), err: ErrProviderBusy}); err != nil {
		t.Error("its turn never came:", err)
	}
}

// "Too many requests" says nothing of a channel.
func TestTooManyRequestsIsNoFaultOfTheChannel(t *testing.T) {
	o, media := strictMedia(t)
	for _, convert := range []bool{false, true} {
		p := newStrictProvider(t, media, 0, http.StatusTooManyRequests, 0)
		s := strictService(t, o, p, 0, convert)
		id := strictChannel(t, s, "C0")
		if _, err := s.Tune(t.Context(), &core.User{ID: 1}, id, strictCaps); err == nil {
			t.Fatal("it plays")
		}
		c, err := s.Channel(t.Context(), id)
		if err == nil {
			err = normalizeStreamSources(&c)
		}
		if err != nil {
			t.Fatal(err)
		}
		s.sourceMu.Lock()
		h := s.sourceHealth[sourceHealthKey(id, c.StreamSources[0])]
		s.sourceMu.Unlock()
		if h.Failures != 0 || !h.RetryAfter.IsZero() {
			t.Errorf("converted=%t: noted as a fault of the channel: %+v", convert, h)
		}
	}
}

// The session of a converted recording ends. Its converting place stays its own, though a
// film asks for one all the time, and its next session takes it over.
func TestAConvertedRecordingKeepsItsPlaceInBetween(t *testing.T) {
	media, stream := strictMedia(t)
	mockDVRFreeSpace(t)
	_, ffmpeg := steadyBridgeTestManager(t)
	ffprobe, _ := exec.LookPath("ffprobe")
	m, err := transcode.New(config.Transcode{FFmpegPath: ffmpeg, FFprobePath: ffprobe, MaxTranscodes: 1, TempDir: t.TempDir()}, slog.New(slog.DiscardHandler), transcode.WithoutHWDetection())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	media.Transcoder = m
	dir := t.TempDir()
	o := media
	owner := &core.User{ID: 1, IsOwner: true}
	o.DVR = func() DVRSettings { return DVRSettings{Dir: dir} }
	o.InputUser = func(context.Context) (*core.User, error) { return owner, nil }
	s := strictService(t, o, newStrictProvider(t, stream, 2, http.StatusForbidden, 0), 2, true)
	written, recording := recordsNow(t, s, "C1")
	films, end := context.WithCancel(t.Context())
	var got atomic.Int32
	var film sync.WaitGroup
	for range 4 {
		film.Go(func() {
			for films.Err() == nil {
				if grant, err := m.ReserveChannelEncoder(films, transcode.ChannelWork{Codec: "h264", Height: 72, WorkingHeight: 72, FPSNum: 25, FPSDen: 1}, ""); err == nil {
					got.Add(1)
					grant.Release()
				}
			}
		})
	}
	for range 3 {
		id := recording()
		if err := s.Stop(t.Context(), id, owner); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "its next session", func() bool { now := recording(); return now != "" && now != id })
		size := written()
		waitFor(t, "the recording goes on", func() bool { return written() > size })
	}
	end()
	film.Wait()
	if n := got.Load(); n != 0 {
		t.Errorf("a film got the only converting place %d times", n)
	}
}

// hangs is an output that nobody watches and that was told to end, but doesn't.
func hangs(s *Service, channel string) (over func()) {
	ctx, cancel := context.WithCancel(context.Background())
	b := &broadcast{ctx: ctx, cancel: cancel, logger: slog.New(slog.DiscardHandler), hadViewer: true}
	b.wg.Add(1)
	s.broadcasts.mu.Lock()
	defer s.broadcasts.mu.Unlock()
	if s.broadcasts.outputs == nil {
		s.broadcasts.outputs = map[broadcastKey]*broadcast{}
	}
	s.broadcasts.outputs[broadcastKey{channelID: channel}] = b
	return b.wg.Done
}

// Two converters hang that were told to end, one encoder of an output that is watched, and an
// output on the provider's only line. A press waits for them all together only as long as such
// an end may take, whichever it asks for, and also with several inputs at once. Later presses
// don't wait for them any more.
func TestAPressWaitsOnceForAllThatHangs(t *testing.T) {
	for _, inputs := range []int{1, 3} {
		t.Run(fmt.Sprint(inputs), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := testService(t, Options{})
				defer s.Close()
				for _, channel := range []string{"one", "two", "line"} {
					defer hangs(s, channel)()
				}
				if _, err := s.trackBroadcastProvider("p", "line", "line"); err != nil {
					t.Fatal(err)
				}
				encoder := make(chan struct{})
				defer close(encoder)
				ctx, cancel := context.WithCancel(context.Background())
				watched := &broadcast{ctx: ctx, cancel: cancel, logger: slog.New(slog.DiscardHandler), hadViewer: true, viewers: 1,
					renditions: map[string]*broadcastRendition{"small": {id: "small", cancel: func() {}, encoder: hangingEncoder{exits: encoder}}}}
				defer cancel()
				s.broadcasts.outputs[broadcastKey{channelID: "watched"}] = watched
				press, tx := s.beginDeviceSwitch(context.Background(), 1, core.ClientCaps{ClientID: "tv"}, "press")
				defer tx.abort()
				began := time.Now()
				var all sync.WaitGroup
				for range inputs {
					all.Go(func() {
						for s.makeRoom(press, need{account: "p", channel: "new"}) {
						}
						for s.makeRoom(press, need{encoder: true}) {
						}
					})
				}
				all.Wait()
				if waited := time.Since(began); waited != 2*placeComes { // for the line, and for a converter
					t.Errorf("the press waited %v", waited)
				}
				began = time.Now()
				if s.makeRoom(press, need{encoder: true}) || time.Since(began) != 0 {
					t.Errorf("it waited %v more", time.Since(began))
				}
				// Somebody else's presses, of which the app hangs up.
				for name, waits := range map[string]func(context.Context) bool{
					"a line":      func(ctx context.Context) bool { return s.makeRoom(ctx, need{account: "p"}) },
					"a converter": func(ctx context.Context) bool { return s.makeRoom(ctx, need{encoder: true}) },
					"its turn": func(ctx context.Context) bool {
						_, err := s.awaitTurn(ctx, Channel{ID: "new", SourceID: "p"}, StreamSource{}, lineTurn{ending: time.Now().Add(time.Hour), err: ErrProviderBusy})
						return !errors.Is(err, context.Canceled)
					},
				} {
					began := time.Now()
					later, other := s.beginDeviceSwitch(context.Background(), 2, core.ClientCaps{ClientID: "phone"}, name)
					time.AfterFunc(time.Second, func() { other.cancel(context.Canceled) })
					want := map[bool]time.Duration{true: time.Second}[name == "its turn"]
					if waits(later) || time.Since(began) != want {
						t.Errorf("for %s it waited %v, not %v", name, time.Since(began), want)
					}
					other.abort()
				}
				// A turn that doesn't come within the time of a press.
				began = time.Now()
				turn, third := s.beginDeviceSwitch(context.Background(), 3, core.ClientCaps{ClientID: "tablet"}, "turn")
				defer third.abort()
				if _, err := s.awaitTurn(turn, Channel{ID: "new", SourceID: "p"}, StreamSource{}, lineTurn{ending: began.Add(time.Hour), err: ErrProviderBusy}); !errors.As(err, new(*notClosed)) || time.Since(began) != pressWait {
					t.Errorf("a turn that doesn't come: %v after %v", err, time.Since(began))
				}
			})
		})
	}
}

type hangingEncoder struct {
	transcode.ContinuousEncoder
	exits chan struct{}
}

func (e hangingEncoder) Close() error                   { <-e.exits; return nil }
func (hangingEncoder) Segments() transcode.SegmentIndex { return fakeBroadcastIndex{} }

// A press is given up while it waits, or just as it is about to end a channel. Nobody is
// there any more to take the place, and the channel goes on.
func TestAPressGivenUpMeanwhileEndsNothing(t *testing.T) {
	for _, way := range []string{"its own", "a list's", "left", "gone", "silent"} {
		t.Run(way, func(t *testing.T) {
			s := testService(t, Options{})
			caps := core.ClientCaps{ClientID: "tv", ClientIP: "192.0.2.1"}
			if way == "a list's" {
				caps.Protocol, caps.App = "m3u", "list"
			}
			old := &session{info: SessionInfo{ID: "old", UserID: 1, Channel: Channel{ID: "old", SourceID: "p"}}, caps: caps, ready: true, broadcast: &broadcastLease{closed: true},
				view: core.PlaySession{ID: "old"}}
			old.ctx, old.cancel = context.WithCancel(t.Context())
			defer old.cancel()
			long := time.Now().Add(-time.Hour)
			old.readyAt = long
			old.heard.Store(&long)
			n := need{encoder: true}
			switch way {
			case "a list's":
				caps.ClientID = "another"
			case "left", "gone":
				caps.ClientID = "another"
				old.signs.left.Store(long.UnixNano())
			case "silent":
				caps.ClientID, n = "another", need{account: "p"}
				old.info.UserID = 2
				old.pendingDeliveries.Store(1)
				old.owned = &ownedLease{tl: newOwnedTimeline("old", slog.New(slog.DiscardHandler), nil, 0, nil)}
			}
			s.sessions["old"] = old
			ctx, tx := s.beginDeviceSwitch(t.Context(), 1, caps, "press")
			defer tx.abort()
			tx.previous = map[string]bool{"old": way == "its own"}
			if way != "its own" {
				tx.previous = nil
			}
			looked := make(chan struct{})
			look, reclaim := sync.OnceFunc(func() { close(looked) }), s.broadcasts.reclaimViewers
			s.broadcasts.reclaimViewers = func(ctx context.Context, group string) bool { look(); return reclaim(ctx, group) }
			s.mu.Lock() // it waits here, past every earlier look at whether it was given up
			done := make(chan bool)
			go func() {
				switch way {
				case "left":
					done <- s.endLeft(ctx, old, long.UnixNano())
				case "silent":
					done <- s.endLongestPaused(ctx, n, true)
				default:
					done <- s.makeRoom(ctx, n)
				}
			}()
			if way != "left" && way != "silent" {
				<-looked
			}
			tx.cancel(context.Canceled)
			s.mu.Unlock()
			if made := <-done; made || !s.Running("old") {
				t.Errorf("place made: %t, the channel runs: %t", made, s.Running("old"))
			}
			s.mu.Lock()
			delete(s.sessions, "old")
			s.mu.Unlock()
		})
	}
}

// A channel is refused although a line should be free: it may not be in the package. The
// channel that its viewer has left can be the reason, and ends. One that is still asked for
// goes on, and the press doesn't wait for more than its app may be about to tell.
func TestARefusalBesideAFreeLineEndsOnlyWhatWasLeft(t *testing.T) {
	for old, left := range map[string]bool{"closed": true, "quiet": true, "asked for": false} {
		t.Run(old, func(t *testing.T) {
			t.Parallel()
			s := testService(t, Options{})
			caps := core.ClientCaps{ClientID: "old", ClientIP: "192.0.2.1", Protocol: "m3u", App: "list"}
			was := old
			old := &session{info: SessionInfo{ID: "old", UserID: 1, Channel: Channel{ID: "old", SourceID: "p"}}, caps: caps, ready: true,
				view: core.PlaySession{ID: "old"}}
			old.ctx, old.cancel = context.WithCancel(t.Context())
			defer old.cancel()
			long := time.Now().Add(-time.Hour)
			old.readyAt = long
			old.heard.Store(&long)
			if was == "asked for" {
				now := time.Now()
				old.heard.Store(&now)
			}
			if was == "closed" {
				old.signs.left.Store(long.UnixNano())
			}
			s.mu.Lock()
			s.sessions["old"] = old
			s.mu.Unlock()
			caps.ClientID = "new"
			ctx, tx := s.beginDeviceSwitch(t.Context(), 1, caps, "press")
			defer tx.abort()
			turn := lineTurn{err: ErrProviderBusy, left: &leaving{only: true}}
			if _, err := s.awaitTurn(ctx, Channel{ID: "new", SourceID: "p"}, StreamSource{}, turn); !errors.As(err, new(*notClosed)) {
				t.Errorf("no line came, and still: %v", err)
			}
			if s.Running("old") == left {
				t.Errorf("the old channel runs: %t", !left)
			}
			s.mu.Lock()
			delete(s.sessions, "old")
			s.mu.Unlock()
		})
	}
}

// A press has its picture and is about to end the channel it replaces, but is given up while
// it waits for that one.
func TestAReplacementGivenUpEndsNothing(t *testing.T) {
	s := testService(t, Options{})
	caps := core.ClientCaps{ClientID: "tv"}
	old := &session{info: SessionInfo{ID: "old", UserID: 1}, caps: caps, ready: true, velaLive: &core.VelaLivePlayback{SessionID: "public"}}
	ctx, tx := s.beginDeviceSwitch(t.Context(), 1, caps, "press")
	defer tx.abort()
	ss := &session{info: SessionInfo{ID: "press", UserID: 1}, caps: caps, velaLive: &core.VelaLivePlayback{SessionID: "public"}}
	s.mu.Lock()
	s.sessions["old"], s.sessions["press"] = old, ss
	tx.previous = map[string]bool{"old": true}
	s.mu.Unlock()
	old.mu.Lock()
	done := make(chan error)
	go func() { done <- tx.commit(ctx, ss, nil) }()
	for held := 0; held < 20; time.Sleep(time.Millisecond) { // until it waits for old, holding s.mu
		if held++; s.mu.TryLock() {
			s.mu.Unlock()
			held = 0
		}
	}
	tx.cancel(context.Canceled)
	old.mu.Unlock()
	if err := <-done; !errors.Is(err, context.Canceled) || !s.Running("old") {
		t.Errorf("%v, the old channel runs: %t", err, s.Running("old"))
	}
	s.mu.Lock()
	clear(s.sessions)
	s.mu.Unlock()
}

// An encoder of a watched output was told to end and doesn't. Whoever joins the picture that
// runs has it at once. Whoever needs another one waits no longer than a press may, and not
// after the app hung up.
func TestAHungEncoderHoldsNobodyUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := testService(t, Options{})
		defer s.Close()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		encoder := make(chan struct{})
		defer close(encoder)
		runner := &slotAwareFakeRunner{startEnc: func(transcode.EncoderRequest) (transcode.ContinuousEncoder, error) {
			return nil, transcode.ErrTooManyTranscodes
		}}
		b := &broadcast{ctx: ctx, cancel: cancel, logger: slog.New(slog.DiscardHandler), runner: runner, hadViewer: true, viewers: 1, renditions: map[string]*broadcastRendition{
			"small": {id: "small", cancel: func() {}, encoder: hangingEncoder{exits: encoder}},
			"full":  {id: "full", viewers: 1, cancel: func() {}, encoder: hangingEncoder{exits: encoder}},
		}}
		s.broadcasts.mu.Lock()
		s.broadcasts.outputs = map[broadcastKey]*broadcast{{channelID: "watched"}: b}
		s.broadcasts.mu.Unlock()
		first, one := s.beginDeviceSwitch(context.Background(), 1, core.ClientCaps{ClientID: "one"}, "one")
		defer one.abort()
		go s.makeRoom(first, need{encoder: true})
		synctest.Wait()
		attach := func(name, id string, hangsUp, want time.Duration, good func(error) bool) {
			t.Helper()
			ctx, tx := s.beginDeviceSwitch(context.Background(), 2, core.ClientCaps{ClientID: name}, name)
			defer tx.abort()
			if hangsUp > 0 {
				time.AfterFunc(hangsUp, func() { tx.cancel(context.Canceled) })
			}
			began := time.Now()
			if _, _, err := b.attachRendition(ctx, id, core.Decision{}); !good(err) || time.Since(began) != want {
				t.Errorf("%s: %v after %v", name, err, time.Since(began))
			}
		}
		full := func(err error) bool { return errors.Is(err, transcode.ErrTooManyTranscodes) }
		attach("joins", "full", 0, 0, func(err error) bool { return err == nil })
		attach("hangs up", "new", time.Second, time.Second, func(err error) bool { return errors.Is(err, context.Canceled) })
		attach("waits", "new", 0, placeComes-time.Second, full)
		attach("comes later", "new", 0, 0, full)

		// 34 seconds are spent when a recording is about to ask for its line again.
		r := &dvrRecorder{accounts: []string{"p"}, asking: make(chan struct{})}
		recorder := &dvrRuntime{s: s, active: map[string]*dvrRecorder{"job": r}}
		late, tx := s.beginDeviceSwitch(context.Background(), 3, core.ClientCaps{ClientID: "late"}, "late")
		defer tx.abort()
		tx.patience.spent = pressWait - time.Second
		began := time.Now()
		recorder.letRecordingAsk(late, "p")
		recorder.letRecordingAsk(late, "p")
		if waited := time.Since(began); waited != time.Second {
			t.Errorf("it waited %v for the recording", waited)
		}
	})
}

// A press has waited as long as it may. A line has just closed, and the provider says that it
// is still full: it is asked once more, and that is it.
func TestAnExhaustedPressAsksOnceMore(t *testing.T) {
	o, media := strictMedia(t)
	p := newStrictProvider(t, media, 1, 458, 0)
	var log strings.Builder
	var mu sync.Mutex
	o.Logger = slog.New(slog.NewTextHandler(writerFunc(func(b []byte) (int, error) { mu.Lock(); defer mu.Unlock(); return log.Write(b) }), nil))
	s := strictService(t, o, p, 1, false)
	p.mu.Lock()
	p.taken = 1 // by somebody else, for good
	p.mu.Unlock()
	c, err := s.Channel(t.Context(), strictChannel(t, s, "C1"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, tx := s.beginDeviceSwitch(t.Context(), 1, core.ClientCaps{ClientID: "tv"}, "press")
	defer tx.abort()
	tx.patience.spent = pressWait
	s.inputRelay.taps.noteProviderRelease("p", false, time.Now())
	ss := &session{info: SessionInfo{ID: "press", UserID: 1, Channel: c}, ctx: ctx}
	defer s.revokeInput(ss)
	if err := s.startIPTV(ctx, ss, nil); err == nil {
		t.Fatal("it plays")
	}
	p.mu.Lock()
	asked := 0
	for path, n := range p.asked {
		t.Log(path, n)
		if path != "/list.m3u" {
			asked += n
		}
	}
	p.mu.Unlock()
	mu.Lock()
	defer mu.Unlock()
	if again := strings.Count(log.String(), "asking again"); asked < 1 || asked > 2 || again > 1 {
		t.Errorf("the provider was asked %d times in %d more rounds", asked, again)
	}
}

// The session of a recording ends, and it goes on with another input. Its sign-in of a pool
// stays its own until it runs: also while a viewer has the old input, while the other sign-in
// is taken, and after a start that failed.
func TestARecordingTakesItsSignInAlong(t *testing.T) {
	s := testService(t, Options{})
	src := Source{ID: "pool", Name: "Provider", LoginPool: true, Auth: &SourceAuth{Type: "xtream", Server: "http://provider.test", Username: "first", Password: "secret"}, Account: &ProviderAccount{Status: "Active", MaxConnections: 1},
		Logins: []ProviderLogin{{ID: "second", Username: "second", Password: "secret", Account: &ProviderAccount{Status: "Active", MaxConnections: 1}}}}
	e := authEntry{pool: &src, limit: 1, at: time.Now()}
	lease := func(ctx context.Context, n string) (*loginLease, error) {
		return s.leaseLoginFor(ctx, e, "pool", "http://provider.test/live/first/secret/"+n+".ts", nil, n)
	}
	l, err := lease(t.Context(), "1")
	if err != nil || l == nil {
		t.Fatal(l, err)
	}
	s.loginPool.mu.Lock()
	l.grants[&inputGrant{histChannel: "c"}] = struct{}{}
	s.loginPool.mu.Unlock()
	r := &dvrRecorder{d: &dvrRuntime{s: s}}
	r.keepLogin("pool", "c", nil)
	recording := context.WithValue(t.Context(), dvrTuneKey{}, r)
	other, err := lease(t.Context(), "3") // somebody plays with the other sign-in
	if err != nil {
		t.Fatal(err)
	}
	taken := func() (n int) {
		if err := s.o.DB.QueryRow(`SELECT COUNT(*) FROM livetv_login_slots WHERE holder=?`, l.holder).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// l is still a viewer's, too.
	if got, err := lease(recording, "2"); !errors.Is(err, ErrProviderBusy) {
		t.Fatal(got, err)
	}
	s.releaseLogin(l) // the viewer goes
	if taken() != 1 {
		t.Fatal("the recording has lost its sign-in while the other one was taken")
	}
	for _, input := range []string{"2", "1", "2"} {
		got, err := lease(recording, input)
		if err != nil || got != l || !strings.HasSuffix(got.raw, "/"+input+".ts") {
			t.Fatal("input", input, "has another sign-in:", err)
		}
		s.releaseLogin(got) // it doesn't start
		if taken() != 1 {
			t.Fatal("the start of input", input, "failed, and the sign-in is gone")
		}
	}
	r.endPlaces()
	s.releaseLogin(other)
	if taken() != 0 {
		t.Error("the sign-in stays taken after the recording")
	}
}

// The session of a recording ends. Its sign-in of a pool stays taken for every server, until
// the recording goes on with another one or is over.
func TestARecordingKeepsItsSignIn(t *testing.T) {
	s := testService(t, Options{})
	src := Source{ID: "pool", Name: "Provider", LoginPool: true, Auth: &SourceAuth{Type: "xtream", Server: "http://provider.test", Username: "first", Password: "secret"}, Account: &ProviderAccount{Status: "Active", MaxConnections: 1}}
	e := authEntry{pool: &src, limit: 1, at: time.Now()}
	l, err := s.leaseLoginFor(t.Context(), e, "pool", "http://provider.test/live/first/secret/1.ts", nil, "one")
	if err != nil || l == nil {
		t.Fatal(l, err)
	}
	g := &inputGrant{histChannel: "c"}
	s.loginPool.mu.Lock()
	l.grants[g] = struct{}{}
	s.loginPool.mu.Unlock()
	r := &dvrRecorder{d: &dvrRuntime{s: s}}
	taken := func() (n int) {
		if err := s.o.DB.QueryRow(`SELECT COUNT(*) FROM livetv_login_slots`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	r.keepLogin("pool", "c", nil)
	s.releaseLogin(l)
	if n := taken(); n != 1 {
		t.Errorf("%d places are taken while the recording has no session", n)
	}
	again, err := s.leaseLoginFor(context.WithValue(t.Context(), dvrTuneKey{}, r), e, "pool", "http://provider.test/live/first/secret/1.ts", nil, "one")
	if err != nil || again != l {
		t.Fatalf("its next session got another sign-in: %v", err)
	}
	r.endPlaces()
	if n := taken(); n != 1 {
		t.Errorf("%d places are taken by its next session", n)
	}
	s.releaseLogin(again)
	if n := taken(); n != 0 {
		t.Errorf("%d places are taken after it", n)
	}
}

// A viewer plays another input of the channel with the first sign-in. A recording whose
// session ends keeps the one of its own picture.
func TestARecordingKeepsTheSignInOfItsPicture(t *testing.T) {
	s := testService(t, Options{})
	src := Source{ID: "pool", Name: "Provider", LoginPool: true, Auth: &SourceAuth{Type: "xtream", Server: "http://provider.test", Username: "first", Password: "secret"}, Account: &ProviderAccount{Status: "Active", MaxConnections: 1},
		Logins: []ProviderLogin{{ID: "second", Username: "second", Password: "secret", Account: &ProviderAccount{Status: "Active", MaxConnections: 1}}}}
	e := authEntry{pool: &src, limit: 1, at: time.Now()}
	var leases []*loginLease
	for _, input := range []string{"1", "2"} {
		l, err := s.leaseLoginFor(t.Context(), e, "pool", "http://provider.test/live/first/secret/"+input+".ts", nil, input)
		if err != nil || l == nil {
			t.Fatal(l, err)
		}
		s.loginPool.mu.Lock()
		l.grants[&inputGrant{histChannel: "c"}] = struct{}{}
		s.loginPool.mu.Unlock()
		leases = append(leases, l)
	}
	for _, own := range leases {
		for range 8 {
			ss := &session{info: SessionInfo{ID: "recording", Channel: Channel{ID: "c", SourceID: "pool"}},
				outputProvider: &providerChange{active: providerForInput(authEntry{name: "Provider"}, StreamSource{ID: "input"}, own)}}
			r := &dvrRecorder{d: &dvrRuntime{s: s}, job: dvr.Job{ID: "job"}}
			r.running.Store(true)
			ss.mu.Lock()
			r.interruptedLocked(ss)
			ss.mu.Unlock()
			if kept := r.login.Load(); kept != own {
				t.Errorf("it keeps another sign-in than its own")
			}
			r.endPlaces()
		}
	}
	for _, l := range leases {
		s.releaseLogin(l)
	}
}

// Two channels are the same address, and one connection feeds both. One is watched, the other
// recorded. The connection is silent, and the answer for its replacement takes its time: a
// press doesn't get that line, whichever of the two the replacement was opened for.
func TestAReplacementServesEveryChannelOfItsConnection(t *testing.T) {
	answer := make(chan struct{})
	asked := make(chan struct{}, 1)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked <- struct{}{}
		select {
		case <-answer:
		case <-r.Context().Done():
			return
		}
		packet := make([]byte, 188)
		packet[0] = 0x47
		w.Write(bytes.Repeat(packet, 50))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer provider.Close()
	s := testService(t, Options{HTTPClient: provider.Client()})
	s.recorder = &dvrRuntime{s: s}
	recording := &dvrRecorder{d: s.recorder, job: dvr.Job{ID: "job", Programme: dvr.Programme{ChannelID: "recorded"}}}
	recording.running.Store(true)
	s.recorder.active = map[string]*dvrRecorder{"job": recording}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	grant := func(channel string) *inputGrant {
		return &inputGrant{ctx: ctx, cancel: func() {}, source: "p", histChannel: channel, origin: provider.URL, headers: http.Header{}, log: slog.New(slog.DiscardHandler)}
	}
	watched, recorded := grant("watched"), grant("recorded")
	recorded.copyInput = &sharedCopyInput{} // the replacement is opened for the other one
	silent := time.Now().Add(-time.Minute)
	tap := &upstreamTap{svc: s, reg: &s.inputRelay.taps, ctx: ctx, cancel: cancel, rawURL: provider.URL + "/0.ts", body: io.NopCloser(strings.NewReader("")), ts: newTSSplicer(),
		refs: map[*inputGrant]struct{}{watched: {}, recorded: {}}, active: map[*tapReader]struct{}{}, lastData: silent, stalled: true}
	if !s.startTapRace(tap, tapStallDecision{lastData: silent}) {
		t.Fatal("no replacement is opened")
	}
	<-asked
	press, tx := s.beginDeviceSwitch(t.Context(), 1, core.ClientCaps{ClientID: "tv"}, "press")
	defer tx.abort()
	if s.makeRoom(press, need{account: "p", channel: "new"}) {
		t.Error("the press got the line of the recording's replacement")
	}
	close(answer)
	until(t, "the replacement", func() bool {
		tap.mu.Lock()
		defer tap.mu.Unlock()
		return tap.raceWinner != nil || !tap.raceActive
	})
	tap.mu.Lock()
	defer tap.mu.Unlock()
	if tap.raceWinner == nil {
		t.Error("the recording has lost its replacement")
	}
}

// No converter is free, and somebody watches a channel in 4K. Another one joins it with a
// device without 4K. If the app hangs up before its turn comes, the 4K picture stays. If the
// 4K converter hangs while it ends, the press waits no longer than such an end may take.
func TestA4KPictureEndsOnlyForWhoStaysAndNotForever(t *testing.T) {
	made := func(t *testing.T, exits chan struct{}) (*Service, *broadcast, func(context.Context) error) {
		s := testService(t, Options{})
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		b := &broadcast{ctx: ctx, cancel: cancel, logger: slog.New(slog.DiscardHandler), hadViewer: true, viewers: 1,
			runner: &slotAwareFakeRunner{startEnc: func(transcode.EncoderRequest) (transcode.ContinuousEncoder, error) {
				return nil, transcode.ErrTooManyTranscodes
			}},
			picture:     libraryPicture{hardware: true, height: 2160, kbps: uhdKbps, upgraded: true},
			renditionID: func(height, kbps int, _ core.AudioEffects) string { return fmt.Sprintf("%d-%d", height, kbps) },
			renditions: map[string]*broadcastRendition{"uhd": {id: "uhd", viewers: 1, cancel: func() {}, own: pictureStep{height: 2160, kbps: uhdKbps},
				encoder: hangingEncoder{exits: exits}}}}
		b.ladder = b.picture.ladder()
		return s, b, func(ctx context.Context) error {
			_, err := b.attachReduced(ctx, core.Decision{VideoCodec: "h264", MaxHeight: 1080, BitrateKbps: 8000}, core.ClientCaps{MaxHeight: 1080}, transcode.ErrTooManyTranscodes)
			return err
		}
	}
	for _, waits := range []string{"for its turn", "to look at the picture"} {
		t.Run("hangs up while it waits "+waits, func(t *testing.T) {
			exits := make(chan struct{})
			close(exits)
			s, b, join := made(t, exits)
			press, tx := s.beginDeviceSwitch(t.Context(), 2, core.ClientCaps{ClientID: "tv"}, "press")
			defer tx.abort()
			done, lock := make(chan error), &b.startMu // somebody else's picture is being started
			if waits != "for its turn" {
				lock = &b.mu
			}
			lock.Lock()
			go func() { done <- join(press) }()
			if lock == &b.mu {
				until(t, "it has its turn", func() bool {
					if b.startMu.TryLock() {
						b.startMu.Unlock()
						return false
					}
					return true
				})
			}
			sleepCtx(t.Context(), 50*time.Millisecond)
			tx.cancel(context.Canceled)
			lock.Unlock()
			err := <-done
			b.mu.Lock()
			defer b.mu.Unlock()
			if !errors.Is(err, context.Canceled) || b.renditions["uhd"] == nil {
				t.Errorf("%v, 4K goes on: %t", err, b.renditions["uhd"] != nil)
			}
		})
	}
	t.Run("hangs", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			exits := make(chan struct{})
			s, b, join := made(t, exits)
			defer s.Close()
			defer b.cancel()
			for _, hangsUp := range []time.Duration{time.Second, 0} {
				press, tx := s.beginDeviceSwitch(context.Background(), 2, core.ClientCaps{ClientID: "tv"}, "press")
				want := placeComes - time.Second
				if hangsUp > 0 {
					want = hangsUp
					time.AfterFunc(hangsUp, func() { tx.cancel(context.Canceled) })
				} else {
					time.AfterFunc(pressWait+time.Minute, func() { close(exits) })
				}
				began := time.Now()
				if err := join(press); err == nil || time.Since(began) != want {
					t.Errorf("%v after %v", err, time.Since(began))
				}
				tx.abort()
			}
			<-exits
		})
	})
}

// A line that is only held ready takes 40 seconds to close. The press waits for it no longer
// than such an end may take, and not after its app hung up. The next one doesn't wait.
func TestASpareLineThatHangsHoldsNobodyUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := testService(t, Options{})
		defer s.Close()
		release, err := s.inputRelay.taps.reserveSpare("p", 1, true)
		if err != nil {
			t.Fatal(err)
		}
		forget := s.inputRelay.taps.holdSpare("p", func() { time.Sleep(40 * time.Second); release() })
		defer forget()
		start := time.Now()
		for _, hangsUp := range []time.Duration{time.Second, 0, 0} {
			press, tx := s.beginDeviceSwitch(context.Background(), 1, core.ClientCaps{ClientID: "tv"}, "press")
			want := max(0, placeComes-time.Since(start))
			if hangsUp > 0 {
				want = hangsUp
				time.AfterFunc(hangsUp, func() { tx.cancel(context.Canceled) })
			}
			began := time.Now()
			if _, err := s.acquireProviderInput(press, "p", "new", 1); err == nil || time.Since(began) != want {
				t.Errorf("%v after %v", err, time.Since(began))
			}
			tx.abort()
		}
		time.Sleep(40*time.Second - time.Since(start))
		synctest.Wait() // now it is free
		press, tx := s.beginDeviceSwitch(context.Background(), 1, core.ClientCaps{ClientID: "tv"}, "later")
		defer tx.abort()
		began := time.Now()
		free, err := s.acquireProviderInput(press, "p", "new", 1)
		if err != nil || time.Since(began) != 0 {
			t.Fatalf("%v after %v", err, time.Since(began))
		}
		free()
	})
}

// A line hangs while it closes, and a hundred presses are given up meanwhile. Nothing of
// them stays.
func TestPressesGivenUpLeaveNothingBehind(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := testService(t, Options{})
		defer s.Close()
		release, err := s.inputRelay.taps.reserveSpare("p", 1, true)
		if err != nil {
			t.Fatal(err)
		}
		hangs := make(chan struct{})
		defer s.inputRelay.taps.holdSpare("p", func() { <-hangs; release() })()
		before := 0
		for n := range 101 {
			press, tx := s.beginDeviceSwitch(context.Background(), 1, core.ClientCaps{ClientID: "tv"}, "press")
			time.AfterFunc(time.Second, func() { tx.cancel(context.Canceled) })
			if _, err := s.acquireProviderInput(press, "p", "new", 1); err == nil {
				t.Fatal("a line that nobody gave back")
			}
			tx.abort()
			synctest.Wait()
			if n == 0 {
				before = runtime.NumGoroutine()
			}
		}
		if after := runtime.NumGoroutine(); after > before+20 {
			t.Errorf("%d waiting after one press, %d after a hundred more", before, after)
		}
		close(hangs)
		synctest.Wait()
	})
}

// Two films may run. One ends in the last moment of a press's wait, when the other would just
// count as left. The press takes the free place, and the other film goes on.
func TestAFilmEndsInTheLastMoment(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &listFilms{on: true, idle: true, other: true, limit: 2, leftAt: time.Now().Add(pressWait)}
		o, _ := f.limited(Options{}, false)
		s := testService(t, o)
		defer s.Close()
		time.AfterFunc(pressWait-time.Millisecond, func() { f.set(func() { f.other = false }) })
		caps := core.ClientCaps{ClientID: "tv", Product: "Plex", Protocol: "plex"}
		began := time.Now()
		err := s.OpenFilm(context.Background(), &core.User{ID: 1}, caps, func(context.Context) error {
			if n := len(f.Sessions()); n >= 2 {
				return &core.ViewerStreamLimitError{Limit: 2, InUse: n}
			}
			return nil
		})
		if err != nil || !f.playing() || time.Since(began) != pressWait {
			t.Errorf("%v after %v, the other film goes on: %t", err, time.Since(began), f.playing())
		}
	})
}
