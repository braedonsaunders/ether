package livetv

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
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

func TestInputWithoutPictureIsNotOpenedAgainAndAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var d openingDoor
		start := time.Now()
		var opened []time.Duration
		// Three readers ask again as soon as they are refused.
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
		defer cancel()
		results := make(chan time.Duration)
		for range 3 {
			go func() {
				for ctx.Err() == nil {
					if d.enter(ctx, "c\x00one") == nil {
						results <- time.Since(start)
						d.failed("c\x00one", core.ErrNotAvailable)
					} else {
						sleepCtx(ctx, 10*time.Millisecond)
					}
				}
			}()
		}
		for ctx.Err() == nil {
			select {
			case at := <-results:
				opened = append(opened, at)
			case <-ctx.Done():
			}
		}
		minute := 0
		for i, at := range opened {
			if at < time.Minute {
				minute++
			}
			if i > 0 && at-opened[i-1] < openingGap || i >= openingBurst && at-opened[i-1] < openingRest {
				t.Errorf("opening %d came %s after the one before", i+1, at-opened[i-1])
			}
		}
		if minute > 8 || len(opened) > 25 {
			t.Fatalf("%d openings in a minute, %d in five", minute, len(opened))
		}
		if last := opened[len(opened)-1]; last < 5*time.Minute-2*openingRest {
			t.Fatalf("the input was given up after %s", last)
		}

		// Another input is not held up, and a picture or a quiet minute
		// makes this one as new.
		if err := d.enter(t.Context(), "c\x00two"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(openingGap)
		var early *earlyOpeningError
		var tune *TuneError
		if err := d.enter(t.Context(), "c\x00one"); !errors.As(err, &early) || !errors.As(err, &tune) || tune.RetryAfter <= 0 || tune.RetryAfter > openingRest {
			t.Fatalf("a resting input was opened: %v", err)
		}
		time.Sleep(openingForget + time.Second)
		for range openingBurst {
			if err := d.enter(t.Context(), "c\x00one"); err != nil {
				t.Fatalf("not as new after a quiet minute: %v", err)
			}
		}
		d.plays("c\x00one")
		if at := time.Now(); d.enter(t.Context(), "c\x00one") != nil || time.Since(at) != 0 {
			t.Fatal("an input that plays was held up")
		}
	})
}

// ffmpeg asks again as soon as an answer ends. A provider that says "too many
// connections" with status 200 was opened a thousand times a second.
func TestTextAnswerIsARefusal(t *testing.T) {
	for _, ctype := range []string{"text/plain", "video/mp2t", ""} {
		t.Run(ctype, func(t *testing.T) {
			t.Parallel()
			var opened atomic.Int32
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				opened.Add(1)
				if ctype != "" {
					w.Header().Set("Content-Type", ctype)
				}
				_, _ = w.Write([]byte("Too many connections"))
			}))
			defer up.Close()
			s := testService(t, Options{HTTPClient: up.Client()})
			ss := &session{info: SessionInfo{ID: "s", Channel: Channel{ID: "c", Name: "News"}}}
			ss.ctx, ss.cancel = context.WithCancel(s.serviceContext())
			defer ss.cancel()
			if err := s.grantInput(ss, StreamSource{ID: "one", URL: up.URL + "/one", Enabled: true}, http.Header{}); err != nil {
				t.Fatal(err)
			}
			defer s.revokeInput(ss)
			input, err := s.relayInput(ss)
			if err != nil {
				t.Fatal(err)
			}
			began := time.Now()
			for range 4 {
				res, err := http.Get(input)
				if err != nil {
					t.Fatal(err)
				}
				body, _ := io.ReadAll(res.Body)
				_ = res.Body.Close()
				if res.StatusCode < 400 {
					t.Fatalf("the text went on as media: %d %q", res.StatusCode, body)
				}
			}
			if n := opened.Load(); int(n) > 1+int(time.Since(began)/openingGap) {
				t.Fatalf("%d openings in %s", n, time.Since(began))
			}
		})
	}
}

// openAgain asks for an input at once each time an answer is over, as some
// players do, and returns how often the provider was opened in a minute.
func openAgain(t *testing.T, stays time.Duration, answer ...string) (opened int) {
	synctest.Test(t, func(t *testing.T) {
		var d openingDoor
		for end := time.Now().Add(time.Minute); time.Now().Before(end); {
			if d.enter(t.Context(), "c\x00one") != nil {
				time.Sleep(100 * time.Millisecond)
				continue
			}
			opened++
			r, w := io.Pipe()
			b := &openingBody{ReadCloser: r, door: &d, key: "c\x00one", input: "http://panel.invalid/live/john/secretword/7.ts", opened: time.Now()}
			go func() {
				for _, part := range answer {
					_, _ = w.Write([]byte(part))
				}
				if stays == 0 {
					_ = w.Close()
				}
			}()
			go io.Copy(io.Discard, b)
			// The reader stands in Read when the connection is closed.
			time.Sleep(stays)
			synctest.Wait()
			_ = b.Close()
			_ = w.Close()
			synctest.Wait()
			time.Sleep(10 * time.Millisecond)
		}
	})
	return opened
}

func TestOnlyAPictureClearsTheOpenings(t *testing.T) {
	media := "G\x40\x11\x10" + strings.Repeat("\xff", 400)
	for _, tc := range []struct {
		name   string
		stays  time.Duration
		answer []string
		often  bool
	}{
		{"silent and left after half a second", time.Second / 2, nil, false},
		{"nothing and closed", 0, nil, false},
		{"blanks and closed", 0, []string{"\r\n", " \r\n        "}, false},
		{"a text", 0, []string{"Too many", " connections"}, false},
		{"a text and left at once", time.Second / 2, []string{"Too many connections"}, false},
		{"an error page in XML", 0, []string{"<?xml version=\"1.0\"?><error>full</error>"}, false},
		{"a little media and closed", 0, []string{media}, false},
		{"media, and the viewer goes on to another channel", time.Second / 2, []string{media}, true},
		{"a playlist", 0, []string{"#EXT", "M3U\n#EXTINF:2,\n1.ts\n"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if n := openAgain(t, tc.stays, tc.answer...); n > 8 != tc.often {
				t.Fatalf("%d openings in a minute", n)
			}
		})
	}
}

func TestTextAnswerAndItsWords(t *testing.T) {
	const input = "http://panel.invalid/live/john/secretword/7.ts?pin=blue"
	for _, stream := range []string{
		"\xff\xf1\x50\x80\x2e\x7f\xfc\x21", // ADTS
		"\xff\xf1PLAINLETTERS",
		"\xff\xfb\x90dINFOINFO", // MP3
		"G@@@@@@@@@@@",
		"#EXTM3U\n#EXTINF:2,\n",
		"\r\n",
		"",
	} {
		if err := textAnswer([]byte(stream), input); err != nil {
			t.Errorf("%q is taken for a refusal", stream)
		}
	}
	err := textAnswer([]byte("Hello John, blue line http://panel.invalid/x mail@john.invalid 10.1.2.3: Zu viele Verbindungen für secretword token=abcdef"), input)
	if err == nil {
		t.Fatal("no refusal")
	}
	var tune *TuneError
	if !errors.As(err, &tune) {
		t.Fatal(err)
	}
	words := fmt.Sprint(tune.LogAttrs())
	for _, secret := range []string{"John", "john", "blue", "panel", "mail", "10.1", "secretword", "abcdef"} {
		if strings.Contains(words, secret) {
			t.Errorf("%q is in the log: %s", secret, words)
		}
	}
	for _, text := range []string{
		`{"username":"john","message":"expired"} - and more`,
		`{"line":"john","message":"expired"} - and more`,
		"<b>john</b> - and more",
		"user=john - and more",
		"for:JOHNs - and more",
	} {
		if got := providerWords([]byte(text), "http://panel.invalid//john/x/"); strings.Contains(strings.ToLower(got), "john") || !strings.HasSuffix(got, " - and more") {
			t.Errorf("%q became %q", text, got)
		}
	}
	if !strings.Contains(words, "viele Verbindungen") {
		t.Errorf("the provider's words are gone: %s", words)
	}
}

// The playlists an input names have no door. They are never given up either.
func TestARefusedPlaylistIsAskedAgainForEver(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := &inputGrant{}
		var asked []time.Duration
		start := time.Now()
		for time.Since(start) < 5*time.Minute {
			if g.reserveUpstreamAttempt(t.Context()) {
				asked = append(asked, time.Since(start))
				g.finishUpstreamAttempt(true)
			}
			time.Sleep(100 * time.Millisecond)
		}
		if last := asked[len(asked)-1]; len(asked) > 25 || last < 5*time.Minute-2*openingRest {
			t.Fatalf("asked %d times, last after %s", len(asked), last)
		}
		time.Sleep(openingRest)
		if !g.reserveUpstreamAttempt(t.Context()) {
			t.Fatal("given up")
		}
		g.finishUpstreamAttempt(false)
		for range 10 { // a good answer ends it, for several at once too
			if at := time.Now(); !g.reserveUpstreamAttempt(t.Context()) || time.Since(at) != 0 {
				t.Fatal("held up after a good answer")
			}
		}
	})
}

// A ladder that has nothing but a refusing provider waits for the door.
func TestTheLadderOpensWhenTheDoorDoes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &Service{}
		p := &providerBroadcastPlanner{s: s, channel: Channel{ID: "c"}, ladder: newSteadyLadder()}
		p.ladder.next = "one"
		for range openingBurst {
			if err := s.inputRelay.door.enter(t.Context(), openingKey("c", "one")+"\x00login"); err != nil {
				t.Fatal(err)
			}
		}
		now := time.Now()
		if at := p.nextOpening(now.Add(time.Second), now); at.Sub(now) != openingRest {
			t.Fatalf("the next try is in %s", at.Sub(now))
		}
		p.ladder.next = "two"
		if at := p.nextOpening(now, now); at != now {
			t.Fatalf("another input waits %s", at.Sub(now))
		}
	})
}

// Leaving a channel and pressing it again is what everybody does after an
// outage. What failed before only puts an input behind the others.
func TestOldFailuresNeverRefuseANewPress(t *testing.T) {
	var well atomic.Bool
	var third atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/second" {
			if !well.Load() {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
		} else if r.URL.Path == "/third" {
			third.Add(1)
		}
		fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\nmedia.ts\n")
	}))
	defer up.Close()
	s := testService(t, Options{HTTPClient: up.Client()})
	refused := providerResponseError(http.StatusServiceUnavailable)
	channel := func(id string, inputs ...string) Channel {
		c := Channel{ID: id, Name: id, Number: id, Kind: "iptv", Enabled: true}
		for i, input := range inputs {
			c.StreamSources = append(c.StreamSources, StreamSource{ID: input, URL: up.URL + "/" + input, Enabled: true, Priority: i})
		}
		c, err := s.SaveChannel(t.Context(), c)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	press := func(c Channel, user int64, want string) {
		t.Helper()
		info, err := s.Tune(t.Context(), &core.User{ID: user}, c.ID, core.ClientCaps{})
		if err != nil || info.ActiveSourceID != want {
			t.Fatalf("plays %q, want %q: %v", info.ActiveSourceID, want, err)
		}
		s.Stop(t.Context(), info.ID, &core.User{ID: user})
	}

	one := channel("1", "first")
	for range 5 {
		s.recordSourceHealth(one.ID, one.StreamSources[0], refused, false)
	}
	press(one, 1, "first")
	s.recordSourceHealth(one.ID, one.StreamSources[0], refused, false)
	press(one, 2, "first")

	// An input that rests waits behind one that does not.
	well.Store(true)
	two := channel("2", "third", "second")
	s.recordSourceHealth(two.ID, two.StreamSources[0], refused, false)
	press(two, 1, "second")
	if third.Load() != 0 {
		t.Fatal("the resting input was asked before the one that is well")
	}
	// It is asked where the other brings nothing.
	well.Store(false)
	s.inputRelay.door.inputs = nil
	press(two, 1, "third")

	// An early no is no answer of the provider.
	s.recordSourceHealth(one.ID, one.StreamSources[0], nil, false)
	s.recordSourceHealth(one.ID, one.StreamSources[0], fmt.Errorf("open: %w", &earlyOpeningError{until: time.Now().Add(openingRest), why: refused}), false)
	if st := s.sourceStatus(one.ID, one.StreamSources[0]); st.Failures != 0 || !st.RetryAfter.IsZero() {
		t.Fatalf("an early no was written down: %+v", st)
	}
}

// A channel that changes to its backup still names the input it leaves. The
// backup's openings are its own all the same.
func TestABackupHasItsOwnCount(t *testing.T) {
	var second atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/two" {
			http.Error(w, "full", http.StatusServiceUnavailable)
			return
		}
		second.Add(1)
		_, _ = w.Write(append([]byte{0x47, 0x1f, 0xff, 0x10}, make([]byte, tsPacket-4)...))
	}))
	defer up.Close()
	s := testService(t, Options{HTTPClient: up.Client()})
	one := StreamSource{ID: "one", URL: up.URL + "/one", Enabled: true}
	two := StreamSource{ID: "two", URL: up.URL + "/two", Enabled: true, Priority: 1}
	ss := &session{info: SessionInfo{ID: "s", Channel: Channel{ID: "c", Name: "News", StreamSources: []StreamSource{one, two}}}, inputSource: one, inputURL: one.URL}
	ss.ctx, ss.cancel = context.WithCancel(s.serviceContext())
	defer ss.cancel()
	s.inputRelay.door.inputs = map[string]*openings{openingKey("c", "one"): {failed: openingBurst, last: time.Now(), why: core.ErrNotAvailable}}
	// What it does is written down for it, whatever address it has this time.
	for _, address := range []string{"/two?token=1", "/two?token=2", "/two"} {
		opened := two
		opened.URL = up.URL + address
		if err := s.grantInput(ss, opened, http.Header{}); err != nil {
			t.Fatal(err)
		}
		if g := s.sessionGrant(ss); sourceHealthKey("c", g.histSrc) != sourceHealthKey("c", two) {
			t.Fatalf("%s goes into the history of %s", address, g.histSrc.URL)
		}
	}
	defer s.revokeInput(ss)
	if _, _, err := s.sniffInput(t.Context(), ss, 7); err != nil || second.Load() != 1 {
		t.Fatalf("the backup was opened %d times: %v", second.Load(), err)
	}
}

// A login with one place gives it to the backup a moment after the input that
// was silent has left it. Until then some say so in plain text.
func TestABackupIsAskedAgainWhenThePlaceIsNotFreeYet(t *testing.T) {
	var first, second atomic.Int32
	var full atomic.Bool
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/two" {
			first.Add(1)
		} else if second.Add(1) != 1 && !full.Load() {
			_, _ = w.Write(append([]byte{0x47, 0x1f, 0xff, 0x10}, make([]byte, tsPacket-4)...))
			return
		}
		_, _ = w.Write([]byte("Too many connections"))
	}))
	defer up.Close()
	s := testService(t, Options{HTTPClient: up.Client()})
	one := StreamSource{ID: "one", URL: up.URL + "/one", Enabled: true}
	two := StreamSource{ID: "two", URL: up.URL + "/two", Enabled: true, Priority: 1}
	ss := &session{info: SessionInfo{ID: "s", Channel: Channel{ID: "c", Name: "News", Kind: "iptv", StreamSources: []StreamSource{one, two}}}, inputSource: one, inputURL: one.URL}
	ss.ctx, ss.cancel = context.WithCancel(s.serviceContext())
	defer ss.cancel()
	p := &relayProducer{s: s, log: slog.New(slog.DiscardHandler)}
	p.sess.Store(ss)
	p.recover(t.Context(), "input failed")
	if n := second.Load(); n != 2 {
		t.Fatalf("the backup was asked %d times", n)
	}

	// One that goes on refusing is asked twice and then left alone.
	full.Store(true)
	s.inputRelay.door.inputs = nil
	first.Store(0)
	second.Store(0)
	p.recover(t.Context(), "input failed")
	if first.Load() != 1 || second.Load() != 2 {
		t.Fatalf("the input was asked %d times, the backup %d times", first.Load(), second.Load())
	}
}

// A person presses once. Where Ether may not ask the provider yet the start
// waits and then asks, once for everybody who pressed meanwhile.
func TestAPressWaitsUntilItsInputMayBeAsked(t *testing.T) {
	for _, tc := range []struct {
		name    string
		rested  time.Duration // how long ago the input was opened last
		away    bool          // the provider goes on refusing
		people  int64
		app     core.Protocol
		inputs  []string
		plays   string
		first   int32 // openings of the first input
		atLeast time.Duration
	}{
		{"soon", openingRest - 2700*time.Millisecond, false, 1, "", []string{"first"}, "first", 1, 2 * time.Second},
		{"a link app, soon", openingRest - 2700*time.Millisecond, false, 1, "xtream", []string{"first"}, "first", 1, 2 * time.Second},
		{"a link app, later", openingRest - 9*time.Second, false, 1, "xtream", []string{"first"}, "", 0, 0},
		{"just opened", 0, false, 1, "", []string{"first"}, "first", 1, openingRest - time.Second},
		{"two people", openingRest - 3*time.Second, false, 2, "", []string{"first"}, "first", 2, // a list is read by each
			2 * time.Second},
		{"still away", openingRest - 3*time.Second, true, 3, "", []string{"first"}, "", 1, 2 * time.Second},
		{"away for long", 3 * time.Second, false, 1, "long", []string{"first"}, "first", 1, 0},
		{"another input is well", 0, false, 1, "", []string{"first", "second"}, "second", 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var first atomic.Int32
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/first" {
					first.Add(1)
					if tc.away {
						http.Error(w, "unavailable", http.StatusServiceUnavailable)
						return
					}
				}
				fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\nmedia.ts\n")
			}))
			t.Cleanup(up.Close)
			s := testService(t, Options{HTTPClient: up.Client()})
			c := Channel{ID: "c", Name: "News", Number: "1", Kind: "iptv", Enabled: true}
			for i, input := range tc.inputs {
				c.StreamSources = append(c.StreamSources, StreamSource{ID: input, URL: up.URL + "/" + input, Enabled: true, Priority: i})
			}
			c, err := s.SaveChannel(t.Context(), c)
			if err != nil {
				t.Fatal(err)
			}
			s.inputRelay.door.inputs = map[string]*openings{openingKey(c.ID, "first"): {
				failed: openingBurst, last: time.Now().Add(-tc.rested), why: providerResponseError(http.StatusServiceUnavailable)}}
			if tc.app == "long" {
				s.inputRelay.door.inputs[openingKey(c.ID, "first")].failed = openingLong
			}
			began := time.Now()
			var pressed sync.WaitGroup
			for user := range tc.people {
				pressed.Go(func() {
					info, err := s.Tune(t.Context(), &core.User{ID: user + 1}, c.ID, core.ClientCaps{Protocol: tc.app})
					if info.ActiveSourceID != tc.plays || (err == nil) != (tc.plays != "") {
						t.Errorf("plays %q, want %q: %v", info.ActiveSourceID, tc.plays, err)
					}
				})
			}
			pressed.Wait()
			if took := time.Since(began); took < tc.atLeast {
				t.Errorf("asked after %v", took)
			}
			if n := first.Load(); n != tc.first {
				t.Errorf("the input was opened %d times, want %d", n, tc.first)
			}
		})
	}
}

// The wait ends 15 seconds after the press, also where one start hands over to
// another, and a start that falls over does not hold the next one up.
func TestAPressWaitsOnceAndLeavesNoMark(t *testing.T) {
	s := testService(t, Options{})
	early := func(in time.Duration) error {
		return &earlyOpeningError{until: time.Now().Add(in), why: core.ErrNotAvailable}
	}
	ss := &session{info: SessionInfo{Channel: Channel{ID: "c"}}, tuneStartedAt: time.Now().Add(-13 * time.Second)}
	starts := 0
	err := s.startWhenOpen(t.Context(), ss, func() error { starts++; return early(5 * time.Second) })
	if err == nil || starts != 1 {
		t.Fatalf("started %d times: %v", starts, err)
	}
	starts = 0
	func() {
		defer func() { _ = recover() }()
		_ = s.startWhenOpen(t.Context(), ss, func() error {
			if starts++; starts == 2 {
				panic("a start that falls over")
			}
			return early(0)
		})
	}()
	if starts != 2 || len(s.inputRelay.door.waits) != 0 {
		t.Fatalf("started %d times, %d marks left", starts, len(s.inputRelay.door.waits))
	}
}

// Channels on one login take turns. One whose input rests must not take a turn it
// cannot use, nor one of the login's hourly starts.
func TestARestingInputTakesNoTurnOnItsLogin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		s := &Service{ctx: ctx, o: Options{Now: time.Now, Logger: slog.New(slog.DiscardHandler)}}
		s.authCache.m = map[string]authEntry{"login": {gap: 5 * time.Second, perHour: 50}}
		grant := func(channel string) *inputGrant {
			return &inputGrant{ctx: ctx, source: "login", histChannel: channel, histSrc: StreamSource{ID: "one"},
				resources: map[string]*relayResource{"0": {url: "http://provider.test/" + channel}}}
		}
		opened := func() int { return len(s.inputRelay.taps.pace["login"].opens) }
		door := &s.inputRelay.door
		key := grant("a").openingKey("http://provider.test/a")
		for range openingBurst {
			if err := door.enter(ctx, key); err != nil {
				t.Fatal(err)
			}
			door.failed(key, &TuneError{UpstreamStatus: http.StatusServiceUnavailable})
		}
		rests := door.inputs[key].next()

		// Another channel of the login waits for its own turn only.
		if _, err := s.paceGrant(ctx, grant("b")); err != nil {
			t.Fatal(err)
		}
		before := s.inputRelay.taps.pace["login"].next
		a := grant("a")
		for range 6 {
			_, err := s.paceGrant(ctx, a)
			var early *earlyOpeningError
			if !errors.As(err, &early) || a.paced.Load() {
				t.Fatalf("an input that rests was let into the queue: %v", err)
			}
			if want := rests.Add(-s.inputRelay.taps.queued("login", time.Now())); !early.until.Equal(want) {
				t.Fatalf("asked again at %s, want %s", early.until, want)
			}
		}
		if opened() != 1 || !s.inputRelay.taps.pace["login"].next.Equal(before) || door.inputs[key].failed != openingBurst {
			t.Fatal("a start that was refused was counted")
		}
		if _, err := s.paceGrant(ctx, grant("c")); err != nil {
			t.Fatal(err)
		}
		if opened() != 2 {
			t.Fatalf("%d starts booked, want 2", opened())
		}

		// Its own start waits for the door or the login's queue, not for both.
		_, err := s.paceGrant(ctx, a)
		for err != nil {
			if !waitForOpening(ctx, err) {
				t.Fatal(err)
			}
			_, err = s.paceGrant(ctx, a)
		}
		if err := door.enter(ctx, key); err != nil {
			t.Fatal(err)
		}
		if late := time.Since(rests); late > 0 {
			t.Fatalf("opened %s after its input might be asked", late)
		}
	})
}

// However often an app or a person starts a channel whose provider is away, the
// provider is not asked more than its accounts bear, and once it has been away for
// a while a start asks at once.
func TestNewStartsAskEarlierNotMore(t *testing.T) {
	for name, every := range map[string]time.Duration{
		"nobody": time.Hour, "every 2 s": 2 * time.Second, "every 3 s": 3 * time.Second, "every 5 s": 5 * time.Second,
		"every 8 s": 8 * time.Second, "every 15 s": 15 * time.Second, "every 17 s": 17 * time.Second, "every 40 s": 40 * time.Second,
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var d openingDoor
				key := openingKey("c", "one")
				ctx, cancel := context.WithTimeout(t.Context(), 11*time.Minute)
				defer cancel()
				var mu sync.Mutex
				var asked []time.Time
				ask := func() error {
					err := d.enter(ctx, key)
					if err == nil {
						mu.Lock()
						asked = append(asked, time.Now())
						mu.Unlock()
						d.failed(key, &TuneError{UpstreamStatus: http.StatusServiceUnavailable})
					}
					return err
				}
				var running sync.WaitGroup
				running.Go(func() { // what Ether asks by itself
					for ctx.Err() == nil {
						if ask() != nil {
							sleepCtx(ctx, 10*time.Millisecond)
						}
					}
				})
				running.Go(func() {
					for sleepCtx(ctx, every) {
						d.press("c")
						_ = ask()
					}
				})
				running.Wait()
				within := func(span time.Duration) (most int) {
					for i := range asked {
						n := 0
						for _, at := range asked[i:] {
							if at.Sub(asked[i]) < span {
								n++
							}
						}
						most = max(most, n)
					}
					return most
				}
				t.Logf("%d in a minute, %d in five", within(time.Minute), within(5*time.Minute))
				if within(time.Minute) > 8 || within(5*time.Minute) > 25 {
					t.Error("asked more than an account bears")
				}
			})
		})
	}
	synctest.Test(t, func(t *testing.T) {
		var d openingDoor
		key := openingKey("c", "one")
		began := time.Now()
		for time.Since(began) < 90*time.Second {
			if d.enter(t.Context(), key) != nil {
				sleepCtx(t.Context(), 10*time.Millisecond)
			}
		}
		sleepCtx(t.Context(), openingGap)
		pressed := time.Now()
		if d.press("other"); d.enter(t.Context(), key) == nil {
			t.Fatal("another channel's start had it")
		}
		if d.press("c"); d.enter(t.Context(), key) != nil || time.Since(pressed) > 0 {
			t.Fatal("a start after a long outage waits")
		}
		// The next one waits no longer than it did before there were such starts.
		if at := d.press("c"); time.Until(at) > openingRest || at.IsZero() {
			t.Fatalf("the next start waits %s", time.Until(at))
		}
		// A backup whose place has just been given up for it does not pay for that.
		for range 2 {
			d.besideOnly("c", "one")
			if at := d.inputs[key].next(); at.Sub(pressed) > openingGap {
				t.Fatalf("the backup waits %s", at.Sub(pressed))
			}
			d.inputs[key].failed, d.inputs[key].ahead = openingLong, true
		}
	})
}

type withoutDeadline struct{ context.Context }

func (withoutDeadline) Deadline() (time.Time, bool) { return time.Time{}, false }

// A start whose time ends while it waits for the provider says what the provider answered
// last, not that its own time was over. One that was left says only that.
func TestAStartWithoutTimeKeepsTheProvidersAnswer(t *testing.T) {
	refused := &TuneError{Code: "upstream_unavailable", Stage: "upstream_headers", UpstreamStatus: http.StatusBadGateway, cause: core.ErrNotAvailable}
	for _, tc := range []struct {
		name  string
		left  time.Duration // of the start's time
		leave bool
		early time.Duration // after which the answer comes
		says  bool
	}{
		{"its time ends as the wait does", openingGap, false, 0, true},
		{"its time ends before", openingGap - time.Millisecond, false, 0, true},
		{"its time ends in between, unforeseen", openingGap / 2, false, openingGap / 2, true},
		{"it is left", time.Minute, true, time.Second, false},
	} {
		synctest.Test(t, func(t *testing.T) {
			var d openingDoor
			if err := d.enter(t.Context(), "c\x00one"); err != nil {
				t.Fatal(err)
			}
			d.failed("c\x00one", refused)
			ctx, cancel := context.WithTimeout(t.Context(), tc.left)
			defer cancel()
			if tc.early > 0 {
				ctx = withoutDeadline{ctx}
			}
			if tc.leave {
				time.AfterFunc(tc.early, cancel)
			}
			at := time.Now()
			err := d.enter(ctx, "c\x00one")
			var tune *TuneError
			if err == nil || time.Since(at) != tc.early || errors.As(err, &tune) != tc.says || tc.says && tune.UpstreamStatus != http.StatusBadGateway {
				t.Errorf("%s: after %v: %v", tc.name, time.Since(at), err)
			}
			if tc.leave && !errors.Is(err, context.Canceled) {
				t.Errorf("%s: %v", tc.name, err)
			}
		})
	}
}
