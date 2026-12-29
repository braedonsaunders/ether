package usenet

import (
	"context"
	"errors"
	"fmt"
	"net"
	"runtime"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

func TestParseConnLimit(t *testing.T) {
	for msg, want := range map[string]int{
		"connection limit (50) reached":                       50,
		"Connection limit 8 exceeded":                         8,
		"too many connections (20)":                           20,
		"Max 30 connections per user":                         30,
		"maximum of 12 simultaneous connections reached":      12,
		"connections limit: 40":                               40,
		"account limited to 25 concurrent connections":        25,
		"10 connections allowed":                              10,
		"too many connections":                                0,
		"too many connections from 10.0.0.1":                  0,
		"service temporarily unavailable":                     0,
		"connection limit (0) reached":                        0,
		"you have exceeded the maximum number of connections": 0,
	} {
		if got := parseConnLimit(msg); got != want {
			t.Errorf("parseConnLimit(%q) = %d, want %d", msg, got, want)
		}
	}
}

func TestLimitCeilingHeadroom(t *testing.T) {
	for stated, want := range map[int]int{1: 1, 2: 1, 8: 7, 10: 9, 20: 19, 50: 49, 100: 99} {
		if got := limitCeiling(stated); got != want {
			t.Errorf("limitCeiling(%d) = %d, want %d", stated, got, want)
		}
	}
}

func refusal(text string) error {
	return &ProtocolError{Cmd: "greeting", Code: 502, Msg: text}
}

// refuseAt supplies the peak from a dial wave without opening sockets.
func refuseAt(p *pool, err error, peak int) bool {
	p.mu.Lock()
	p.limit.dialPeak = peak
	ticket := dialTicket{widenGeneration: p.limit.widenGeneration, refusalRound: p.limit.refusalRound}
	p.mu.Unlock()
	return p.refused(err, ticket) != refusalFailed
}

// A stated limit caps the pool at N minus headroom; later, lower statements
// lower it further, higher ones never raise it.
func TestStatedLimitCapsAndRatchetsDown(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{MaxConns: 5, RefuseText: "connection limit (5) reached"})
	addSeg(t, s, "a@x", []byte("x"))
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 8)}, Options{
		KeepAlive: -1,
		limits:    limitTiming{widen: time.Hour},
	})
	p := poolFor(t, f, "p")
	ctx := t.Context()
	var held []*Conn
	for range 5 {
		c, err := p.get(ctx, core.PriorityLive)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, c)
	}
	err := tryPoolDial(ctx, p)
	for _, c := range held {
		p.put(c, core.PriorityLive)
	}
	if !errors.Is(err, errAtLimit) {
		t.Fatalf("sixth dial = %v, want a capacity refusal", err)
	}
	if got, err := f.Body(ctx, "a@x", nil, core.PriorityLive); err != nil || string(got) != "x" {
		t.Fatalf("BODY = %q, %v", got, err)
	}
	st := p.stats()
	if st.ServerLimit != 5 || st.MaxConnections != 4 || !st.LimitLearned || st.State != StateOK {
		t.Fatalf("stated limit not learned as 5-1: %+v", st)
	}
	if s.Stats().MaxActive != 5 {
		t.Fatal("expected five concurrent connections on the server")
	}

	refuseAt(p, refusal("connection limit (3) reached"), 2)
	if st := statsFor(f, "p"); st.ServerLimit != 3 || st.MaxConnections != 2 {
		t.Fatalf("lower stated limit not applied: %+v", st)
	}
	refuseAt(p, refusal("connection limit (10) reached"), 2)
	if st := statsFor(f, "p"); st.ServerLimit != 3 || st.MaxConnections != 2 {
		t.Fatalf("ceiling rose: %+v", st)
	}
	// Widening an unknown-limit cap never passes the stated ceiling.
	p.mu.Lock()
	p.limit.cap = 1
	p.limit.widenAt = time.Time{}
	widened := p.widenLocked(time.Now())
	capAfter, eff := p.limit.cap, p.effectiveLocked()
	p.mu.Unlock()
	if !widened || capAfter != 0 || eff != 2 {
		t.Fatalf("widen: widened=%v cap=%d effective=%d", widened, capAfter, eff)
	}
}

// Without a stated limit the pool caps at what the server carried and
// widens one connection per interval, only on success.
func TestUnknownLimitWidensOnePerInterval(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 6)}, Options{limits: limitTiming{widen: time.Hour}})
	p := poolFor(t, f, "p")
	if !refuseAt(p, refusal("too many connections"), 2) {
		t.Fatal("refusal with live connections must be retried, not failed")
	}
	if st := statsFor(f, "p"); st.MaxConnections != 2 || !st.LimitLearned || st.ServerLimit != 0 {
		t.Fatalf("not capped at live: %+v", st)
	}
	now := time.Now()
	p.mu.Lock()
	early := p.widenLocked(now)
	p.mu.Unlock()
	if early {
		t.Fatal("widened before the interval passed")
	}
	for want := 3; want <= 6; want++ {
		now = now.Add(2 * time.Hour)
		p.mu.Lock()
		p.widenLocked(now)
		p.mu.Unlock()
		p.applySize()
		if got := statsFor(f, "p").MaxConnections; got != want {
			t.Fatalf("after step: %d connections, want %d", got, want)
		}
	}
	if st := statsFor(f, "p"); st.LimitLearned {
		t.Fatalf("still limited at the configured size: %+v", st)
	}
}

func TestDelayedLimitRefusalUsesWavePeak(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 4)}, Options{limits: limitTiming{widen: time.Hour}})
	p := poolFor(t, f, "p")

	// Two sockets held concurrently, then one left the established count
	// while a refusal was already on the wire. The wave still proved two.
	p.mu.Lock()
	p.limit.dialPeak = 2
	ticket := dialTicket{widenGeneration: p.limit.widenGeneration}
	p.mu.Unlock()
	tooMany := refusal("too many connections")
	if p.refused(tooMany, ticket) == refusalFailed {
		t.Fatal("capacity refusal was not handled")
	}
	if got := p.stats().MaxConnections; got != 2 {
		t.Fatalf("cap = %d, want the wave peak of 2", got)
	}
	widenTo(t, p)
	if p.refused(tooMany, ticket) == refusalFailed {
		t.Fatal("delayed capacity refusal was not handled")
	}
	if got := p.stats().MaxConnections; got != 3 {
		t.Fatalf("old refusal lowered a widened cap to %d, want 3", got)
	}
}

// A cancelled fetch closes its socket; a server still counting that socket
// refuses the immediate redial. When that socket accounts for the refusal
// (the pool runs at the server's limit), it is retried after a short pause
// rather than learned as a limit or counted against the breaker, however
// long the server takes. When it cannot (the pool is configured above what
// the server allows), the refusal is a limit, however recent the close.
func TestTeardownRefusalRetried(t *testing.T) {
	run := func(t *testing.T, conns int) (ProviderStats, error) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		bodyCtx, cancelBody := context.WithCancel(ctx)
		defer cancelBody()
		teardown := make(chan func())
		finishCommand := make(chan struct{})
		s := nntptest.Start(t, nntptest.Options{MaxConns: 1, TeardownGate: teardown})
		addSeg(t, s, "a@x", []byte("alpha"))
		s.SetFault(func(cmd, arg string) nntptest.Fault {
			if cmd == "BODY" && arg == "cancel@x" {
				// Keep the command pending as cancellation reaches the worker.
				// An earlier server EOF could start a stale-socket replay.
				cancelBody()
				select {
				case <-finishCommand:
				case <-ctx.Done():
				}
				return nntptest.Fault{Drop: true}
			}
			return nntptest.Fault{}
		})
		var releaseSlot func()
		f := newFetcher(t, []config.UsenetProvider{s.Provider("p", conns)}, Options{
			BackoffMin: time.Minute, BackoffMax: time.Minute,
			KeepAlive: -1,
			limits:    limitTiming{refusalPause: time.Nanosecond},
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				// Keep the old slot held until the server actually refuses a dial.
				if releaseSlot != nil && s.Stats().Rejected == 1 {
					releaseSlot()
					releaseSlot = nil
				}
				var d net.Dialer
				return d.DialContext(ctx, network, addr)
			},
		})
		f.live.policy.off = true
		if _, err := f.Body(ctx, "a@x", nil, core.PriorityLive); err != nil {
			t.Fatal(err)
		}
		if _, err := f.Body(bodyCtx, "cancel@x", nil, core.PriorityLive); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled fetch: %v", err)
		}
		// The waiter can return before the BODY worker discards its socket.
		poolFor(t, f, "p").bodyWG.Wait()
		close(finishCommand)
		select {
		case releaseSlot = <-teardown:
		case <-ctx.Done():
			t.Fatalf("waiting for server to hold the closed slot: %v", ctx.Err())
		}
		_, err := f.Body(ctx, "a@x", nil, core.PriorityLive)
		if got := s.Stats().Rejected; got != 1 {
			t.Fatalf("server refused %d dials, want 1 (redial error: %v)", got, err)
		}
		return statsFor(f, "p"), err
	}
	t.Run("teardown", func(t *testing.T) {
		st, err := run(t, 1)
		if err != nil {
			t.Fatalf("redial after cancel failed: %v", err)
		}
		if st.TeardownRefusals != 1 || st.LimitRefusals != 0 || st.LimitLearned || st.MaxConnections != 1 || st.State != StateOK || st.Errors != 0 {
			t.Fatalf("teardown refusal treated as a limit: %+v", st)
		}
	})
	t.Run("not ours", func(t *testing.T) {
		st, err := run(t, 2)
		if err != nil {
			t.Fatalf("capacity retry below the configured size failed: %v", err)
		}
		if st.TeardownRefusals != 0 || st.LimitRefusals != 1 || st.Errors != 0 || st.State != StateOK {
			t.Fatalf("expected capacity accounting without provider failure: %+v", st)
		}
	})
}

// Failed handshakes back off exponentially; a successful one resets it.
func TestHandshakeBackoff(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	addSeg(t, s, "a@x", []byte("a"))
	var mu sync.Mutex
	var dials int
	failures := 3
	dialer := func(ctx context.Context, network, addr string) (net.Conn, error) {
		mu.Lock()
		dials++
		fail := dials <= failures
		mu.Unlock()
		if fail {
			return nil, &net.OpError{Op: "dial", Net: network, Err: errors.New("connection reset")}
		}
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 2)}, Options{
		DialContext: dialer, FailThreshold: 100, Retries: 5,
		limits: limitTiming{backoffMin: 10 * time.Millisecond, backoffMax: 30 * time.Millisecond},
	})
	if _, err := f.Body(context.Background(), "a@x", nil, core.PriorityLive); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	got := dials
	mu.Unlock()
	if got != 4 {
		t.Fatalf("%d dials, want 4", got)
	}
	p := poolFor(t, f, "p")
	p.mu.Lock()
	fails, after := p.limit.dialFails, p.limit.dialAfter
	p.mu.Unlock()
	if fails != 0 || !after.IsZero() {
		t.Fatalf("success did not reset backoff: fails=%d after=%v", fails, after)
	}
}

// setDialsLocked puts est established sockets and inflight handshakes on p.
// p.mu must be held.
func setDialsLocked(p *pool, est, inflight int) {
	if p.limit.dialing == 0 {
		p.limit.dialPeak = est
	}
	p.live, p.limit.dialing = est+inflight, inflight
	p.limit.dialPeak = max(p.limit.dialPeak, est)
}

// refuseDial refuses one dial reserved with ticket while est sockets are
// established and others more handshakes are in flight, without opening
// sockets. Those others stay in flight until a later call leaves none. It
// reports whether the refusal was excused as teardown.
func refuseDial(p *pool, ticket dialTicket, est, others int) bool {
	p.mu.Lock()
	setDialsLocked(p, est, others+1)
	p.mu.Unlock()
	before := p.teardownRefusals.Load()
	p.refused(refusal("too many connections"), ticket)
	p.mu.Lock()
	p.live--
	p.limit.dialing--
	p.mu.Unlock()
	return p.teardownRefusals.Load() > before
}

// acceptDial completes one dial reserved now, leaving est sockets established
// and others handshakes still in flight.
func acceptDial(p *pool, est, others int) {
	acceptDialTicket(p, ticketNow(p), est, others)
}

// acceptDialTicket is acceptDial for a dial reserved with ticket.
func acceptDialTicket(p *pool, ticket dialTicket, est, others int) {
	p.mu.Lock()
	setDialsLocked(p, est-1, others+1)
	resized := p.dialSucceededLocked(ticket)
	if others == 0 {
		p.live = 0 // the test pool holds no real sockets
	}
	p.mu.Unlock()
	if resized {
		p.applySize()
	}
}

// ticketNow is the ticket a dial reserved now would carry.
func ticketNow(p *pool) dialTicket {
	p.mu.Lock()
	defer p.mu.Unlock()
	return dialTicket{widenGeneration: p.limit.widenGeneration, refusalRound: p.limit.refusalRound}
}

// teardownPause is how long the next dial of the read-ahead still waits.
func teardownPause(p *pool) (pause time.Duration, paused bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	pause = time.Until(p.limit.dialAfter)
	return pause, pause > 0
}

// inStreak reports whether refusals stand that nothing has explained yet.
func inStreak(p *pool) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.limit.excused) > 0
}

// Whether a refusal is the server still counting a socket Ether closed is
// decided from counts, never from how long ago the socket closed: our own
// sockets must reach the pool's size, a round of dials that raced the same
// teardown spends one excuse however many it refused, a pool excuses rounds in
// a row for at most teardownFor, only a dial accepted above a round's
// level (or a pool turned over without a refusal) ends that streak, and a
// dial the server
// accepts retires the closed sockets it could no longer be counting.
func TestTeardownRefusalNeedsOurSocketsAtTheLimit(t *testing.T) {
	newPool := func(t *testing.T) *pool {
		s := nntptest.Start(t, nntptest.Options{})
		f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 6)}, Options{limits: limitTiming{widen: time.Hour}})
		return poolFor(t, f, "p")
	}
	// In a synctest bubble, for what takes time.
	inBubble := func(t *testing.T, test func(*testing.T, *pool)) {
		synctest.Test(t, func(t *testing.T) {
			s := nntptest.Start(t, nntptest.Options{Pipe: true})
			f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 6)}, Options{DialContext: nntptest.Dialer(s), limits: limitTiming{widen: time.Hour}})
			test(t, poolFor(t, f, "p"))
		})
	}
	// Every pause is as short as the first.
	short := func(t *testing.T, p *pool, when string) time.Duration {
		t.Helper()
		got, paused := teardownPause(p)
		if longest := p.o.limits.refusalPause * 9 / 8; !paused || got > longest {
			t.Fatalf("%s: pause %v, want at most %v", when, got, longest)
		}
		return got
	}
	t.Run("below the pool's size is a limit", func(t *testing.T) {
		p := newPool(t)
		p.noteClose(1)
		// 3 established + 1 closed = 4 of 6: a server allowing 6 would
		// have accepted.
		if refuseDial(p, ticketNow(p), 3, 0) {
			t.Fatal("refusal our sockets cannot explain was excused")
		}
		// The limit is 3 or, if it still counted the closed one, 4.
		if st := p.stats(); st.LimitRefusals != 1 || st.MaxConnections != 4 {
			t.Fatalf("limit not learned: %+v", st)
		}
	})
	t.Run("no closed socket is a limit", func(t *testing.T) {
		p := newPool(t)
		if refuseDial(p, ticketNow(p), 5, 0) {
			t.Fatal("refusal with no closed socket was excused")
		}
	})
	t.Run("one round per dial wave", func(t *testing.T) {
		inBubble(t, func(t *testing.T, p *pool) {
			p.noteClose(1)
			// Three dials in flight together, all refused for the one socket
			// still counted: one round, however many dials it refused, and
			// the dials that raced it share its verdict even as they drop out.
			wave, began := ticketNow(p), time.Now()
			for i := range 3 {
				if !refuseDial(p, wave, 5, 2-i) {
					t.Fatalf("refusal %d of one wave not excused", i)
				}
			}
			rounds := 1
			for time.Sleep(short(t, p, "the wave")); time.Since(began) < teardownFor; rounds++ {
				if !refuseDial(p, ticketNow(p), 5, 0) {
					t.Fatalf("not excused after %v", time.Since(began))
				}
				time.Sleep(short(t, p, "a later round"))
			}
			// A server that keeps counting a closed socket holds the pool
			// below its size: a closed socket must not hide that forever.
			if refuseDial(p, ticketNow(p), 5, 0) {
				t.Fatalf("excused after %v", time.Since(began))
			}
			if st := p.stats(); st.TeardownRefusals != int64(rounds+2) || st.LimitRefusals != 1 || st.MaxConnections != 5 {
				t.Fatalf("%d rounds: %+v", rounds, st)
			}
		})
	})
	t.Run("a close every round does not hide a limit", func(t *testing.T) {
		// The server allows 5 of the pool's 6. Every round a socket
		// closes and its redial is accepted at 5, then the sixth dial is
		// refused: a fresh ghost each time, but the server never accepts
		// more than it refused at.
		inBubble(t, func(t *testing.T, p *pool) {
			began := time.Now()
			for {
				p.noteClose(1)
				acceptDial(p, 5, 1)
				if !refuseDial(p, ticketNow(p), 5, 0) {
					break
				}
				time.Sleep(defaultRefusalPause)
				if time.Since(began) > teardownFor+time.Second {
					t.Fatalf("not learned after %v", time.Since(began))
				}
			}
			if took := time.Since(began); took < teardownFor {
				t.Fatalf("learned after %v, want %v", took, teardownFor)
			}
			if st := p.stats(); st.LimitRefusals != 1 || st.MaxConnections != 5 {
				t.Fatalf("limit not learned: %+v", st)
			}
		})
	})
	t.Run("a refusal an hour later begins anew", func(t *testing.T) {
		inBubble(t, func(t *testing.T, p *pool) {
			for hour := range 6 {
				p.noteClose(1)
				if !refuseDial(p, ticketNow(p), 5, 0) {
					t.Fatalf("the refusal in hour %d was taken for a limit", hour)
				}
				short(t, p, "a refusal each hour")
				time.Sleep(time.Hour)
			}
		})
	})
	t.Run("a dial that raced the refusal does not end the streak", func(t *testing.T) {
		// Two dials in flight; one is refused at 4 established, the
		// other is accepted afterwards. The server admitted it at the
		// refusal: 5 is the level the server refused at, not above it.
		p := newPool(t)
		p.noteClose(2)
		wave := ticketNow(p)
		if !refuseDial(p, wave, 4, 1) {
			t.Fatal("teardown refusal learned")
		}
		acceptDialTicket(p, wave, 5, 0)
		if paused := inStreak(p); !paused {
			t.Fatal("a dial that raced the refusal ended the streak")
		}
		acceptDial(p, 6, 0)
		if paused := inStreak(p); paused {
			t.Fatal("streak kept after the server accepted more than it refused at")
		}
	})
	t.Run("a dial above the refused level ends the streak", func(t *testing.T) {
		p := newPool(t)
		p.noteClose(1)
		for range 2 {
			if !refuseDial(p, ticketNow(p), 5, 0) {
				t.Fatal("teardown refusal learned")
			}
		}
		// The server accepts a sixth socket: it allows more than the 5
		// it refused at, so those refusals were teardown.
		acceptDial(p, 6, 0)
		if paused := inStreak(p); paused {
			t.Fatal("streak kept after the server accepted more than it refused at")
		}
		p.noteClose(1)
		if !refuseDial(p, ticketNow(p), 5, 0) {
			t.Fatal("a fresh teardown refusal was learned")
		}
		short(t, p, "a fresh streak")
	})
	t.Run("a pool turned over without a refusal ends the streak", func(t *testing.T) {
		// Two rounds refused at 5, then demand falls: the pool runs at 4
		// and redials its whole size, one socket at a time, with no
		// refusal. A later refusal starts a new streak.
		p := newPool(t)
		p.noteClose(1)
		for range 2 {
			if !refuseDial(p, ticketNow(p), 5, 0) {
				t.Fatal("teardown refusal learned")
			}
		}
		for i := range 6 {
			if paused := inStreak(p); !paused {
				t.Fatalf("streak ended after %d dials accepted below the refused level", i)
			}
			acceptDial(p, 4, 0)
		}
		if paused := inStreak(p); paused {
			t.Fatal("streak kept after the pool turned over without a refusal")
		}
		p.noteClose(1)
		if !refuseDial(p, ticketNow(p), 5, 0) {
			t.Fatal("teardown refusal learned")
		}
		short(t, p, "after a settled streak")
	})
	t.Run("accepted dial retires ghosts", func(t *testing.T) {
		p := newPool(t)
		p.noteClose(1) // 5 established + 1 closed
		// The server accepts a sixth socket: it was not counting the
		// closed one, so a refusal at 5 established is a limit.
		acceptDial(p, 6, 0)
		if refuseDial(p, ticketNow(p), 5, 0) {
			t.Fatal("refusal excused by a socket the server had retired")
		}
	})
	t.Run("accepted dial keeps ghosts it cannot rule out", func(t *testing.T) {
		p := newPool(t)
		p.noteClose(1) // closed while the pool was not full
		// Two dials accepted at 4 and 5 established: room for the closed
		// socket both times, so it may still be counted.
		acceptDial(p, 4, 0)
		acceptDial(p, 5, 0)
		if !refuseDial(p, ticketNow(p), 5, 0) {
			t.Fatal("refusal explained by a closed socket was learned")
		}
	})
	t.Run("a replacement pool inherits ghosts", func(t *testing.T) {
		s := nntptest.Start(t, nntptest.Options{})
		cfg := s.Provider("p", 6)
		f := newFetcher(t, []config.UsenetProvider{cfg}, Options{limits: limitTiming{widen: time.Hour}})
		old := poolFor(t, f, "p")
		old.noteClose(1)
		cfg.Connections = 7
		f.Update([]config.UsenetProvider{cfg})
		p := poolFor(t, f, "p")
		if p == old {
			t.Fatal("pool not replaced")
		}
		// A socket of the old pool closes after the replacement exists.
		b := old.sockets
		b.mu.Lock()
		if b.open == nil {
			b.open = make(map[socketOwner]int)
		}
		b.open[old.socketOwner]++
		b.mu.Unlock()
		b.release(old.socketOwner, time.Second)
		// 5 established + 2 closed by the old pool reach 7.
		if !refuseDial(p, ticketNow(p), 5, 0) {
			t.Fatal("refusal explained by the old pool's closed sockets was learned")
		}
		p.mu.Lock()
		ghosts := p.limit.ghosts
		p.mu.Unlock()
		if ghosts != 2 {
			t.Fatalf("replacement holds %d ghosts, want 2", ghosts)
		}
	})
}

// widenTo steps p's cap once, as a success after the widen step would.
func widenTo(t *testing.T, p *pool) {
	t.Helper()
	p.mu.Lock()
	moved := p.widenLocked(p.limit.widenAt)
	p.mu.Unlock()
	if !moved {
		t.Fatal("cap did not widen")
	}
	p.applySize()
}

func widenStep(p *pool) time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.limit.widenStep
}

// A level the server keeps refusing is probed exponentially less often, up
// to the cap; refusals with no widen in between keep the step.
func TestRefusedWidenBacksOffExponentially(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 8)}, Options{limits: limitTiming{widen: 5 * time.Second, widenMax: 40 * time.Second}})
	p := poolFor(t, f, "p")
	tooMany := refusal("too many connections")
	refuseAt(p, tooMany, 4)
	refuseAt(p, tooMany, 4) // a second dial of the same burst
	if got := widenStep(p); got != 5*time.Second {
		t.Fatalf("first refusals: step %v", got)
	}
	for _, want := range []time.Duration{10, 20, 40, 40} {
		widenTo(t, p)
		if got := statsFor(f, "p").MaxConnections; got != 5 {
			t.Fatalf("widened to %d, want 5", got)
		}
		refuseAt(p, tooMany, 4)
		if got := widenStep(p); got != want*time.Second {
			t.Fatalf("after a refused widen: step %v, want %v", got, want*time.Second)
		}
	}
}

// The backoff resets once a level holds: more established connections than
// the refused level complete a command, or the server refuses only at a
// higher level. A widened level nothing exercised does not reset it.
func TestHeldLevelResetsWidenBackoff(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 8)}, Options{limits: limitTiming{widen: 5 * time.Second, widenMax: time.Minute}})
	p := poolFor(t, f, "p")
	tooMany := refusal("too many connections")
	backedOff := func() {
		t.Helper()
		p.mu.Lock()
		p.limit = connLimit{}
		p.mu.Unlock()
		refuseAt(p, tooMany, 4)
		widenTo(t, p)
		refuseAt(p, tooMany, 4)
		widenTo(t, p)
		refuseAt(p, tooMany, 4)
		widenTo(t, p)
		refuseAt(p, tooMany, 4)
		if got := widenStep(p); got != 40*time.Second {
			t.Fatalf("setup: step %v", got)
		}
	}

	backedOff()
	widenTo(t, p) // cap 5
	p.mu.Lock()
	live := p.live
	p.live = 5 // five established connections, beyond the refused 4
	p.heldLocked()
	p.live = live
	p.mu.Unlock()
	if got := widenStep(p); got != 5*time.Second {
		t.Fatalf("a connection beyond the refused level held: step %v", got)
	}

	backedOff()
	widenTo(t, p) // cap 5
	widenTo(t, p) // a whole step at 5 that no dial exercised
	if got := widenStep(p); got != 40*time.Second {
		t.Fatalf("an unexercised level reset the backoff: step %v", got)
	}

	backedOff()
	widenTo(t, p)
	refuseAt(p, tooMany, 5)
	if got := widenStep(p); got != 5*time.Second {
		t.Fatalf("refused only at a higher level: step %v", got)
	}

	// While dials are in flight, live overstates what is established.
	backedOff()
	widenTo(t, p)
	p.mu.Lock()
	live, dialing := p.live, p.limit.dialing
	p.live, p.limit.dialing = 5, 1
	p.heldLocked()
	p.live, p.limit.dialing = live, dialing
	p.mu.Unlock()
	if got := widenStep(p); got != 40*time.Second {
		t.Fatalf("an in-flight dial counted as held: step %v", got)
	}
}

// A server counts a closed connection for five seconds. A viewer who stopped a film and
// starts another gets it as soon as the server has a place again: the pause between two
// logins doesn't grow while it refuses. However many reads wait, one login asks in each
// pause, a viewer's beside one of the read-ahead's, also when whoever asked has left.
func TestASlowServersFreePlaceIsTakenAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const size, teardown, latency = 10, 5 * time.Second, 50 * time.Millisecond
		s := nntptest.Start(t, nntptest.Options{Pipe: true, MaxConns: size, TeardownDelay: teardown, Latency: latency})
		f := newFetcher(t, []config.UsenetProvider{s.Provider("p", size)}, Options{DialContext: nntptest.Dialer(s), limits: limitTiming{widen: time.Hour}})
		for i := range 2 * size {
			addSeg(t, s, fmt.Sprintf("a%d@x", i), []byte("next film"))
		}
		p := poolFor(t, f, "p")
		var film []*Conn
		for range size {
			c, err := p.dialNew(t.Context(), 0)
			if err != nil {
				t.Fatal(err)
			}
			film = append(film, c)
		}
		for _, c := range film {
			p.discard(c)
		}
		pressed := time.Now()
		var wg sync.WaitGroup
		read := func(ctx context.Context, i int, prio core.Priority) {
			wg.Go(func() {
				if _, err := f.Body(ctx, fmt.Sprintf("a%d@x", i), nil, prio); err != nil && ctx.Err() == nil {
					t.Error(err)
				}
			})
		}
		gone, leave := context.WithTimeout(t.Context(), latency)
		defer leave()
		read(gone, 0, core.PriorityLive) // the first to ask, and it leaves
		time.Sleep(latency / 2)
		for i := range size - 1 {
			read(t.Context(), size+i, core.PriorityReadahead)
		}
		if _, err := f.Body(t.Context(), "a1@x", nil, core.PriorityLive); err != nil {
			t.Fatal(err)
		}
		// Its login was at most a pause late. Then come the greeting and the article.
		if took := time.Since(pressed); took > teardown+defaultRefusalPause*9/8+4*latency {
			t.Errorf("the film came after %v, the server had a place after %v", took, teardown)
		}
		wg.Wait()
		// The first ones went together, before the server had refused any.
		if refused, most := s.Stats().Rejected, size+2*int(teardown/defaultRefusalPause+1); refused > most {
			t.Errorf("%d logins refused in %v, want at most %d", refused, teardown, most)
		}
		if st := p.stats(); st.LimitRefusals != 0 || st.MaxConnections != size {
			t.Errorf("a slow server's refusals were taken for a limit: %+v", st)
		}
	})
}

// Two films run when a provider cuts their connections. For three seconds it answers that
// it is out of service, so the breaker opens, and then only "too many connections". However
// many reads wait, the recovery try rests between two refusals like any other, and the films
// go on once the provider has a place.
func TestARefusedRecoveryTryRests(t *testing.T) {
	for _, full := range []time.Duration{3 * time.Second, time.Minute} {
		t.Run(full.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const size, viewers, reads, latency, down = 10, 2, 9, time.Millisecond, 3 * time.Second
				s := nntptest.Start(t, nntptest.Options{Pipe: true, Latency: latency})
				dial := nntptest.Dialer(s)
				var cut time.Time
				var mu sync.Mutex
				var asked []time.Duration // while it is full, since then
				f := newFetcher(t, []config.UsenetProvider{s.Provider("p", size)}, Options{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
					since := time.Since(cut) - down
					if cut.IsZero() || since >= full {
						return dial(ctx, network, addr)
					}
					answer := "400 service temporarily unavailable"
					if since >= 0 {
						answer = "502 too many connections"
						mu.Lock()
						asked = append(asked, since)
						mu.Unlock()
					}
					time.Sleep(latency)
					ours, theirs := net.Pipe()
					go func() {
						fmt.Fprint(theirs, answer+"\r\n")
						theirs.Close()
					}()
					return ours, nil
				}})
				p := poolFor(t, f, "p")
				var films []*Conn
				for range size {
					c, err := p.dialNew(t.Context(), 0)
					if err != nil {
						t.Fatal(err)
					}
					films = append(films, c)
				}
				for _, c := range films {
					p.discard(c)
				}
				cut = time.Now()
				var wg sync.WaitGroup
				for i := range viewers * reads {
					id := fmt.Sprintf("a%d@x", i)
					addSeg(t, s, id, []byte("film"))
					wg.Go(func() {
						for {
							_, err := f.Body(t.Context(), id, nil, core.PriorityLive)
							if err == nil {
								return
							}
							if ok, _ := f.WaitProviderBackoff(t.Context(), id, err); !ok {
								time.Sleep(100 * time.Millisecond) // the player asks again
							}
						}
					})
				}
				wg.Wait()
				late := time.Since(cut) - down - full
				first := 0
				for i, at := range asked {
					if at < 10*time.Second {
						first++
					}
					if i >= 3 && at-asked[i-3] < time.Second {
						if !t.Failed() {
							t.Errorf("a full provider was asked four times within a second: %v", asked[i-3:i+1])
						}
					}
				}
				t.Logf("asked %d times in %v, %d of them in the first 10 s; both films went on %v after it had a place", len(asked), full, first, late)
				if late > 20*time.Second {
					t.Errorf("the films went on only %v after the provider had a place", late)
				}
			})
		})
	}
}

// A login refused to the read-ahead holds the next ones of the read-ahead, not that of a
// viewer's own read. One refused to a viewer holds both.
func TestAViewersLoginDoesNotWaitForTheReadAheads(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	for _, viewer := range []bool{false, true} {
		f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 6)}, Options{limits: limitTiming{widen: time.Hour}})
		p := poolFor(t, f, "p")
		p.noteClose(1)
		ticket := ticketNow(p)
		ticket.viewer = viewer
		if !refuseDial(p, ticket, 5, 0) {
			t.Fatal("a refusal while the server lets a connection go was taken for a limit")
		}
		p.mu.Lock()
		now := time.Now()
		live, ahead := now.Before(p.limit.pausedUntil(core.PriorityLive)), now.Before(p.limit.pausedUntil(core.PriorityReadahead))
		p.mu.Unlock()
		if live != viewer || !ahead {
			t.Errorf("refused to a viewer %v: a viewer's login waits %v, the read-ahead's %v", viewer, live, ahead)
		}
		if n := p.spare(core.PriorityLive, time.Time{}); (n > 0) == viewer {
			t.Errorf("refused to a viewer %v: %d places for a viewer", viewer, n)
		}
	}
}

// What one film met says nothing about the next: an hour after a refusal, for a closed
// connection or for the account's limit, all logins start together again.
func TestAnHourAfterARefusalAllLoginsStartTogether(t *testing.T) {
	for _, excused := range []bool{true, false} {
		for _, prio := range []core.Priority{core.PriorityLive, core.PriorityReadahead} {
			t.Run(fmt.Sprintf("excused=%v/%v", excused, prio), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					const size = 10
					s := nntptest.Start(t, nntptest.Options{Pipe: true})
					f := newFetcher(t, []config.UsenetProvider{s.Provider("p", size)}, Options{DialContext: nntptest.Dialer(s), limits: limitTiming{widen: time.Hour}})
					p := poolFor(t, f, "p")
					if excused {
						p.noteClose(1)
					}
					if refuseDial(p, ticketNow(p), size-1, 0) != excused {
						t.Fatal("the refusal was judged otherwise")
					}
					p.mu.Lock()
					p.live = 0 // those connections close
					p.mu.Unlock()
					time.Sleep(time.Hour)
					pressed := time.Now()
					together := min(maxPoolHandshakes, p.stats().MaxConnections)
					for i := range together {
						if _, err := p.reserveDial(t.Context(), 0, prio, false, false); err != nil {
							t.Fatal(err)
						}
						if waited := time.Since(pressed); waited > 0 {
							t.Fatalf("login %d of %d began %v after the press", i+1, together, waited)
						}
					}
					for range together {
						p.releaseFailedDial(false)
					}
				})
			})
		}
	}
}

// Two entries for one account that allows 8: beside six connections of the one, open or
// just closed, the other learns that it can have two, not eight.
func TestALearnedLimitIsForThisEntryAlone(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{MaxConns: 8})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("a", 10), s.Provider("b", 10)}, Options{limits: limitTiming{widen: time.Hour}})
	open := func(id string, n int) (conns []*Conn) {
		t.Helper()
		for range n {
			c, err := poolFor(t, f, id).dialNew(t.Context(), 0)
			if err != nil {
				t.Fatal(err)
			}
			conns = append(conns, c)
		}
		t.Cleanup(func() { runtime.KeepAlive(conns) }) // open until the end
		return conns
	}
	a, b := poolFor(t, f, "a"), poolFor(t, f, "b")
	conns := open("a", 7)
	a.discard(conns[0])
	open("b", 2)
	if _, err := b.dialNew(t.Context(), 0); err == nil {
		t.Fatal("a ninth connection was accepted")
	}
	if st := b.stats(); st.LimitRefusals != 1 || st.MaxConnections != 2 {
		t.Errorf("the account has two places left: %+v", st)
	}
}
