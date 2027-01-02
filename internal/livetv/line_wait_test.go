package livetv

import (
	"context"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"
)

// A new stream waits only when every line of its account is taken, or was until a moment
// ago, and it counts from the end of the stream whose line it takes.
func TestANewStreamWaitsOnlyForALineJustFreed(t *testing.T) {
	const gap = time.Second
	// What a viewer does: play (a channel opens and delivers), stop (it ends), and fail
	// (one is opened and delivers nothing). wait is what the next opening waits.
	type step struct {
		play, stop, fail string
		after, wait      time.Duration
	}
	for name, tc := range map[string]struct {
		limit int
		steps []step
	}{
		"two lines: the second channel starts beside the first at once": {2, []step{{play: "a"}, {play: "b"}}},
		"one line: the next channel a second after the last has ended": {1, []step{
			{play: "a"}, {stop: "a", after: 10 * time.Minute}, {play: "b", wait: gap}}},
		"one line: what is left of that second": {1, []step{
			{play: "a"}, {stop: "a", after: time.Hour}, {play: "b", after: 300 * time.Millisecond, wait: 700 * time.Millisecond}}},
		"one line: long after its end nobody waits": {1, []step{
			{play: "a"}, {stop: "a"}, {play: "b", after: gap}}},
		"two lines, both taken until just now": {2, []step{
			{play: "a"}, {play: "b"}, {stop: "a", after: time.Minute}, {play: "c", wait: gap}}},
		"two lines, one of them free all along": {2, []step{
			{play: "a"}, {stop: "a", after: time.Minute}, {play: "b"}}},
		"a stream the provider never delivered is none": {1, []step{{fail: "a"}, {play: "b"}}},
		"no stated number: after any end": {0, []step{
			{play: "a"}, {play: "b"}, {stop: "a", after: time.Minute}, {play: "c", wait: gap}}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				s := &Service{ctx: ctx, o: Options{Now: time.Now, Logger: slog.New(slog.DiscardHandler)}}
				s.authCache.m = map[string]authEntry{"login": {limit: tc.limit, gap: gap}}
				ends := map[string]func(){}
				open := func(channel string) (*inputGrant, time.Duration) {
					release, err := s.holdProviderInput("login", channel, tc.limit)
					if err != nil {
						t.Fatal(err)
					}
					ends[channel] = release
					g := &inputGrant{ctx: ctx, source: "login", inputRef: providerInputRef{"login", channel}, releaseSlot: release,
						histChannel: channel, histSrc: StreamSource{ID: "one"},
						resources: map[string]*relayResource{"0": {url: "http://provider.test/" + channel}}}
					waited, err := s.paceGrant(ctx, g)
					if err != nil {
						t.Fatal(err)
					}
					return g, waited
				}
				for i, st := range tc.steps {
					time.Sleep(st.after)
					switch {
					case st.stop != "":
						ends[st.stop]()
					case st.fail != "":
						open(st.fail)
						ends[st.fail]()
					default:
						g, waited := open(st.play)
						if waited != st.wait {
							t.Fatalf("step %d: %q waited %s, want %s", i, st.play, waited, st.wait)
						}
						s.inputRelay.taps.noteDelivered(g.inputRef)
					}
				}
			})
		})
	}
}

// The wait is per sign-in of a pool, and a sign-in whose stream has just ended is asked
// after the free ones.
func TestAPooledSignInIsWaitedForByItself(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &Service{}
		e := authEntry{gap: time.Second, limit: 2}
		s.loginPool.ended = map[string]time.Time{"pool\x00primary": time.Now()}
		grant := func(account string) *inputGrant {
			return &inputGrant{source: "pool", login: &loginLease{source: "pool", accountID: account, limit: 1}}
		}
		if wait := time.Until(s.newStreamAt(grant("primary"), e, time.Now())); wait != time.Second {
			t.Fatalf("the sign-in that was just full: %s", wait)
		}
		if wait := time.Until(s.newStreamAt(grant("second"), e, time.Now())); wait != 0 {
			t.Fatalf("a free sign-in waited %s", wait)
		}
		logins := []ProviderLogin{{ID: "primary"}, {ID: "second"}}
		if order := s.loginPool.loginOrder("pool", logins, time.Now(), e.gap); order[0] != 1 {
			t.Fatalf("order %v: the free sign-in first", order)
		}
		time.Sleep(time.Second)
		if order := s.loginPool.loginOrder("pool", logins, time.Now(), e.gap); order[0] != 0 {
			t.Fatalf("order %v: then as listed again", order)
		}
		// A sign-in with two lines is waited for only when both were just in use, and
		// as long as the source is set to.
		two := []ProviderLogin{{ID: "two", Account: &ProviderAccount{MaxConnections: 2}}, {ID: "second"}}
		lease := &inputGrant{source: "pool", login: &loginLease{source: "pool", accountID: "two", limit: 2}}
		s.loginPool.noteEndLocked("pool\x00two", time.Now())
		if wait := time.Until(s.newStreamAt(lease, e, time.Now())); wait != 0 {
			t.Fatalf("one of two lines just freed: %s", wait)
		}
		if order := s.loginPool.loginOrder("pool", two, time.Now(), e.gap); order[0] != 0 {
			t.Fatalf("order %v: a line of the first is free", order)
		}
		s.loginPool.noteEndLocked("pool\x00two", time.Now())
		if wait := time.Until(s.newStreamAt(lease, e, time.Now())); wait != time.Second {
			t.Fatalf("both lines just freed: %s", wait)
		}
		time.Sleep(2 * time.Second)
		if order := s.loginPool.loginOrder("pool", two, time.Now(), 5*time.Second); order[0] != 1 {
			t.Fatalf("order %v: the set wait holds the first back", order)
		}
	})
}

// Reading what a film is uses the line for a moment and is no stream: the next press on a
// one-line account waits for nothing.
func TestReadingAboutAFilmCostsNoWait(t *testing.T) {
	s := &Service{ctx: t.Context()}
	s.authCache.m = map[string]authEntry{"one": {limit: 1, gap: time.Minute}}
	release, err := s.reserveVODForViewer(t.Context(), "one", 1, false)
	if err != nil {
		t.Fatal(err)
	}
	release()
	if s.lineWaits(t.Context(), "one", time.Now()) {
		t.Fatal("a lookup is waited for")
	}
	s.filmEnded("one", authEntry{})
	if !s.lineWaits(t.Context(), "one", time.Now()) {
		t.Fatal("a film that was played is not")
	}
}
