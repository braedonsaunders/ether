package usenet

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

func TestSimultaneousIPLimitImmediateBackoffAndWait(t *testing.T) {
	srv := nntptest.Start(t, nntptest.Options{Username: "u", Password: "p"})
	want := []byte("simultaneous-ip-backoff-payload")
	addSeg(t, srv, "iplock@test", want)

	var ipLocked atomic.Bool
	ipLocked.Store(true)
	srv.SetFault(func(cmd, _ string) nntptest.Fault {
		if cmd == "AUTHINFO" && ipLocked.Load() {
			return nntptest.Fault{Code: 481, Text: "max number of simultaneous IP addresses reached"}
		}
		return nntptest.Fault{}
	})

	f := newFetcher(t, []config.UsenetProvider{srv.Provider("primary", 4)}, Options{
		BackoffMin:    25 * time.Millisecond,
		BackoffMax:    100 * time.Millisecond,
		FailThreshold: DefaultFailThreshold,
		Retries:       0,
	})

	_, err := f.Body(context.Background(), "iplock@test", nil, core.PriorityLive)
	if !errors.Is(err, ErrProviderBackoff) {
		t.Fatalf("Body during 481 IP lock = %v, want ErrProviderBackoff", err)
	}
	if f.HasServingProvider() {
		t.Fatal("HasServingProvider = true while provider is in simultaneous-IP backoff")
	}
	if st := statsFor(f, "primary"); st.State != StateBackoff {
		t.Fatalf("provider state = %q, want %q", st.State, StateBackoff)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	ipLocked.Store(false)
	ok, werr := f.WaitProviderBackoff(ctx, "iplock@test", err)
	if werr != nil || !ok {
		t.Fatalf("WaitProviderBackoff = (%v, %v), want (true, nil)", ok, werr)
	}

	got, err := f.Body(ctx, "iplock@test", nil, core.PriorityLive)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("Body after backoff cleared = (%q, %v), want payload", got, err)
	}
	if !f.HasServingProvider() {
		t.Fatal("HasServingProvider = false after provider recovered")
	}
}

// waitStartedContext signals when WaitProviderBackoff reaches its blocking select.
type waitStartedContext struct {
	context.Context
	started chan struct{}
	once    sync.Once
}

func (c *waitStartedContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.started) })
	return c.Context.Done()
}

// bodyReadConn tells when the client starts to read the answer to its first BODY.
type bodyReadConn struct {
	net.Conn
	asked   atomic.Bool
	once    sync.Once
	reading chan struct{}
}

func (c *bodyReadConn) Write(b []byte) (int, error) {
	if bytes.Contains(b, []byte("BODY ")) {
		c.asked.Store(true)
	}
	return c.Conn.Write(b)
}

func (c *bodyReadConn) Read(b []byte) (int, error) {
	if c.asked.Load() {
		c.once.Do(func() { close(c.reading) })
	}
	return c.Conn.Read(b)
}

func TestWaitProviderBackoffWakesWhenIdleSocketReturns(t *testing.T) {
	srv := nntptest.Start(t, nntptest.Options{Username: "u", Password: "p"})
	wantA := []byte("first-article")
	wantB := []byte("second-article")
	addSeg(t, srv, "hold@test", wantA)
	addSeg(t, srv, "wait@test", wantB)

	var ipLocked atomic.Bool
	reading := make(chan struct{})
	releaseBody := make(chan struct{})
	var first atomic.Bool
	defer func() {
		select {
		case <-releaseBody:
		default:
			close(releaseBody)
		}
	}()

	srv.SetFault(func(cmd, arg string) nntptest.Fault {
		if cmd == "AUTHINFO" && ipLocked.Load() {
			return nntptest.Fault{Code: 481, Text: "max number of simultaneous IP addresses reached"}
		}
		if cmd == "BODY" && arg == "hold@test" {
			<-releaseBody
		}
		return nntptest.Fault{}
	})

	f := newFetcher(t, []config.UsenetProvider{srv.Provider("primary", 2)}, Options{
		BodyPipelineDepth: 1,
		BackoffMin:        30 * time.Second,
		BackoffMax:        time.Minute,
		Retries:           0,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
			if err != nil || !first.CompareAndSwap(false, true) {
				return c, err
			}
			return &bodyReadConn{Conn: c, reading: reading}, nil
		},
	})

	// Exercise the idle handoff with one BODY worker and no speculative readers.
	f.live.policy.off = true
	p := poolFor(t, f, "primary")
	p.brk.mu.Lock()
	now := time.Now()
	p.brk.now = func() time.Time { return now }
	p.brk.mu.Unlock()

	firstDone := make(chan error, 1)
	go func() {
		_, err := f.Body(context.Background(), "hold@test", nil, core.PriorityLive)
		firstDone <- err
	}()
	// Not when the server has the BODY: the worker still needs latMu before it reads.
	<-reading

	// Lock out any new dial while the first connection is still active.
	ipLocked.Store(true)
	_, err := f.Stat(context.Background(), "wait@test")
	if !errors.Is(err, ErrProviderBackoff) {
		t.Fatalf("STAT while new dials are IP-locked = %v, want ErrProviderBackoff", err)
	}
	if !f.HasServingProvider() {
		t.Fatal("HasServingProvider = false while pool still has an established socket")
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	waitCtx := &waitStartedContext{Context: ctx, started: make(chan struct{})}
	waitRes := make(chan error, 1)
	go func() {
		ok, err := f.WaitProviderBackoff(waitCtx, "wait@test", err)
		if err == nil && !ok {
			err = errors.New("WaitProviderBackoff returned ok=false")
		}
		waitRes <- err
	}()
	select {
	case <-waitCtx.started:
	case err := <-waitRes:
		t.Fatalf("WaitProviderBackoff returned with the socket busy: %v", err)
	}

	// Stop the BODY worker after it records success but before it returns
	// the socket. The same ordering can occur when a waiter runs on another
	// core between those operations.
	p.latMu.Lock()
	p.brk.mu.Lock()
	bodyRecorded := p.brk.changed
	p.brk.mu.Unlock()
	close(releaseBody)
	<-bodyRecorded
	ready, _, _, _, _, _ := p.backoffWait()
	p.latMu.Unlock()
	if ready {
		t.Fatal("provider reported ready after BODY success while the socket was still busy")
	}

	// The idle notification must wake the waiter with the breaker clock
	// still frozen inside connect backoff.
	if err := <-firstDone; err != nil {
		t.Fatalf("first Body: %v", err)
	}
	if err := <-waitRes; err != nil {
		t.Fatalf("WaitProviderBackoff: %v", err)
	}

	got, err := f.Body(context.Background(), "wait@test", nil, core.PriorityLive)
	if err != nil || !bytes.Equal(got, wantB) {
		t.Fatalf("Body on returned idle socket = (%q, %v)", got, err)
	}
	if err := p.brk.allow(); !errors.Is(err, ErrProviderBackoff) {
		t.Fatalf("new dials after reusing the idle socket = %v, want ErrProviderBackoff", err)
	}
}

// A read that found the signed-in connection busy, with new logins refused, is
// served by it as soon as it is free, not when the rest ends.
func TestBodyRecoveryTakesAReturnedConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := nntptest.Start(t, nntptest.Options{Pipe: true, Username: "u", Password: "p"})
		addSeg(t, srv, "busy@test", []byte("film"))
		var refuse atomic.Bool
		srv.SetFault(func(cmd, _ string) nntptest.Fault {
			if cmd == "AUTHINFO" && refuse.Load() {
				return nntptest.Fault{Code: 481, Text: "Authentication failed"}
			}
			return nntptest.Fault{}
		})
		f := newFetcher(t, []config.UsenetProvider{srv.Provider("p", 2)}, Options{KeepAlive: -1, DialContext: srv.Dial})
		p := poolFor(t, f, "p")
		still := time.Now()
		p.brk.now = func() time.Time { return still }
		busy, err := p.get(t.Context(), core.PriorityLive)
		if err != nil {
			t.Fatal(err)
		}
		refuse.Store(true)
		start := time.Now()
		var data []byte
		done := make(chan error, 1)
		go func() {
			var err error
			data, err = f.Body(t.Context(), "busy@test", nil, core.PriorityLive)
			done <- err
		}()
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("the read ended with the connection busy: %v", err)
		default:
		}
		p.put(busy, core.PriorityLive)
		if err := <-done; err != nil || string(data) != "film" || time.Since(start) != 0 {
			t.Fatalf("BODY after %v: %q, %v", time.Since(start), data, err)
		}
	})
}

// Many reads wait while one signed-in connection serves them in turn and new logins
// are refused for a second. Losing the race for it costs none of them their read.
func TestBodyRecoveryServesEveryWaitingRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const reads = 20
		srv := nntptest.Start(t, nntptest.Options{Pipe: true, Username: "u", Password: "p"})
		for i := range reads {
			addSeg(t, srv, fmt.Sprintf("%d@many", i), []byte("film"))
		}
		var refuse atomic.Bool
		srv.SetFault(func(cmd, _ string) nntptest.Fault {
			if cmd == "AUTHINFO" && refuse.Load() {
				return nntptest.Fault{Code: 481, Text: "Authentication failed"}
			}
			if cmd == "BODY" {
				return nntptest.Fault{Delay: 50 * time.Millisecond}
			}
			return nntptest.Fault{}
		})
		f := newFetcher(t, []config.UsenetProvider{srv.Provider("p", reads+4)}, Options{KeepAlive: -1, DialContext: srv.Dial})
		p := poolFor(t, f, "p")
		p.brk.authMin = time.Second // no login rest is longer
		c, err := p.get(t.Context(), core.PriorityLive)
		if err != nil {
			t.Fatal(err)
		}
		p.put(c, core.PriorityLive)
		refuse.Store(true)
		time.AfterFunc(900*time.Millisecond, func() { refuse.Store(false) })
		start := time.Now()
		var wg sync.WaitGroup
		for i := range reads {
			wg.Go(func() {
				if _, err := f.Body(t.Context(), fmt.Sprintf("%d@many", i), nil, core.PriorityLive); err != nil {
					t.Errorf("read %d after %v: %v", i, time.Since(start), err)
				}
			})
		}
		wg.Wait()
		t.Logf("all reads ended after %v", time.Since(start))
	})
}

// A free connection that this read may not use must not be tried again and again
// while the rest it could have waited out goes on.
func TestBodyRecoveryWaitsBesideAConnectionItMayNotUse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		paused := nntptest.Start(t, nntptest.Options{Pipe: true})
		other := nntptest.Start(t, nntptest.Options{Pipe: true})
		addSeg(t, other, "other@test", []byte("film"))
		dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr == paused.Addr() {
				return paused.Dial(ctx, network, addr)
			}
			return other.Dial(ctx, network, addr)
		}
		f := newFetcher(t, []config.UsenetProvider{paused.Provider("a", 2), other.Provider("b", 2)}, Options{KeepAlive: -1, DialContext: dial})
		a, b := poolFor(t, f, "a"), poolFor(t, f, "b")
		c, err := a.get(t.Context(), core.PriorityLive)
		if err != nil {
			t.Fatal(err)
		}
		a.put(c, core.PriorityLive)
		// a holds a free connection but takes no speculative read; both rest.
		a.speculativeBodyUntil.Store(time.Now().Add(time.Hour).UnixNano())
		for _, p := range []*pool{a, b} {
			p.brk.authMin = time.Second
			p.brk.loginAccepted()
			p.brk.loginRefused(0, ErrAuthFailed)
		}
		start := time.Now()
		data, err := f.Body(t.Context(), "other@test", nil, core.PriorityPrefetch)
		if err != nil || string(data) != "film" {
			t.Fatalf("BODY after %v: %q, %v", time.Since(start), data, err)
		}
	})
}

// Two providers hold a free connection this read may not use. It must not pass
// from one to the other and back while the third one's rest goes on.
func TestBodyRecoveryDoesNotAlternateBetweenUnusableConnections(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		servers := map[string]*nntptest.Server{}
		var providers []config.UsenetProvider
		for _, id := range []string{"a", "b", "c"} {
			s := nntptest.Start(t, nntptest.Options{Pipe: true})
			servers[s.Addr()] = s
			if id == "c" {
				addSeg(t, s, "third@test", []byte("film"))
			}
			cfg := s.Provider(id, 2)
			if id == "c" {
				cfg.Priority = 1 // asked last: its refusal is what the read reports
			}
			providers = append(providers, cfg)
		}
		f := newFetcher(t, providers, Options{KeepAlive: -1, DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return servers[addr].Dial(ctx, network, addr)
		}})
		for _, id := range []string{"a", "b", "c"} {
			p := poolFor(t, f, id)
			if id != "c" {
				c, err := p.get(t.Context(), core.PriorityLive)
				if err != nil {
					t.Fatal(err)
				}
				p.put(c, core.PriorityLive)
				p.speculativeBodyUntil.Store(time.Now().Add(time.Hour).UnixNano())
			}
			p.brk.authMin = time.Second
			p.brk.loginAccepted()
			p.brk.loginRefused(0, ErrAuthFailed)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		waits := 0
		ctx = core.WithUsenetPlaybackDemand(ctx, core.UsenetPlaybackDemand{Recovery: func(err error) {
			if err != nil {
				if waits++; waits > 20 {
					cancel() // a spin never lets the clock move
				}
			}
		}})
		start := time.Now()
		data, err := f.Body(ctx, "third@test", nil, core.PriorityPrefetch)
		if err != nil || string(data) != "film" || waits > 3 {
			t.Fatalf("BODY after %v and %d waits: %q, %v", time.Since(start), waits, data, err)
		}
	})
}

// Saving the provider settings while a read waits out a rest closes its pool. The
// read goes on to the new providers.
func TestBodyRecoveryFollowsNewSettings(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		old := nntptest.Start(t, nntptest.Options{Pipe: true})
		next := nntptest.Start(t, nntptest.Options{Pipe: true})
		addSeg(t, next, "moved@test", []byte("film"))
		f := newFetcher(t, []config.UsenetProvider{old.Provider("old", 2)}, Options{KeepAlive: -1, DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr == next.Addr() {
				return next.Dial(ctx, network, addr)
			}
			return old.Dial(ctx, network, addr)
		}})
		p := poolFor(t, f, "old")
		p.brk.authMin = time.Second
		p.brk.loginAccepted()
		p.brk.loginRefused(0, ErrAuthFailed)
		start := time.Now()
		var data []byte
		done := make(chan error, 1)
		go func() {
			var err error
			data, err = f.Body(t.Context(), "moved@test", nil, core.PriorityLive)
			done <- err
		}()
		synctest.Wait()
		f.Update([]config.UsenetProvider{next.Provider("new", 2)})
		if err := <-done; err != nil || string(data) != "film" {
			t.Fatalf("BODY after %v: %q, %v", time.Since(start), data, err)
		}
	})
}

// WaitRest ends when the first account is ready again. It does not wait when none rests
// or when the rest would last beyond the time there is.
func TestWaitRestWaitsForTheFirstAccount(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pools := []*pool{{brk: newBreaker(20*time.Second, time.Minute, 1, time.Now)}, {brk: newBreaker(5*time.Second, time.Minute, 1, time.Now)}}
		f := &Fetcher{pools: pools}
		if f.WaitRest(t.Context()) {
			t.Fatal("waited although no account rests")
		}
		for _, p := range pools {
			p.brk.connFailureProbe(0, errors.New("refused"))
		}
		began := time.Now()
		soon, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if f.WaitRest(soon) || time.Since(began) != 0 {
			t.Fatalf("waited %s for a rest that outlasts the time there is", time.Since(began))
		}
		if !f.WaitRest(t.Context()) || time.Since(began) != 5*time.Second {
			t.Fatalf("the first account's rest took %s", time.Since(began))
		}
	})
}

func TestBodyRecoveryWithAnotherCopy(t *testing.T) {
	for _, other := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			srv := nntptest.Start(t, nntptest.Options{Pipe: true})
			addSeg(t, srv, "rest@test", []byte("film"))
			var dials atomic.Int64
			start := time.Now()
			f := newFetcher(t, []config.UsenetProvider{srv.Provider("primary", 1)}, Options{
				MinIdle: -1, KeepAlive: -1,
				DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
					dials.Add(1)
					if time.Since(start) < time.Second {
						return nil, &net.OpError{Op: "dial", Net: network, Err: syscall.ECONNREFUSED}
					}
					return srv.Dial(ctx, network, addr)
				}})
			ctx := core.WithUsenetPlaybackDemand(t.Context(), core.UsenetPlaybackDemand{Elsewhere: func() bool { return other }})
			got, err := f.Body(ctx, "rest@test", nil, core.PriorityLive)
			took := time.Since(start)
			t.Logf("other=%t after %v (%d attempts): %v", other, took, dials.Load(), err)
			if other {
				if !errors.Is(err, ErrProviderBackoff) || took >= time.Second {
					t.Error("waited for provider with another copy available")
				}
			} else if err != nil || string(got) != "film" || took < time.Second {
				t.Error("lost normal recovery")
			}
		})
	}
}
