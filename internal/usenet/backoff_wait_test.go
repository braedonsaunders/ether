package usenet

import (
	"bytes"
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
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
