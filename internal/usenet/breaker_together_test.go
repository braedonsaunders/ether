package usenet

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// Connections and commands that were under way when an outage began fail
// together, or one after another. They say once that the provider is away.
func TestFailuresUnderWayCountOnce(t *testing.T) {
	const threshold = DefaultFailThreshold
	start := time.Unix(1_800_000_000, 0)
	for _, tc := range []struct {
		name string
		fail func(b *breaker)
		in   []time.Duration // when each failure arrives
		want time.Duration   // until when new dials wait, from the start
	}{
		{"dials that fail at once", dialFailed, make([]time.Duration, 12), time.Second},
		{"dials that fail inside the backoff", dialFailed, []time.Duration{0, 0, 300 * time.Millisecond, 900 * time.Millisecond}, time.Second},
		{"dials that fail after the backoff", dialFailed, []time.Duration{0, 0, 2 * time.Second, 14 * time.Second}, time.Second},
		{"refused logins", func(b *breaker) { b.connFailureProbe(0, errors.New("481 max number of simultaneous IP addresses")) }, make([]time.Duration, 12), time.Second},
		{"refused for the connection limit", func(b *breaker) { b.connLimitFailure(0, ErrConnectionLimit) }, make([]time.Duration, 12), time.Second},
		{"commands that fail at once", func(b *breaker) { b.commandSocketFailure(io.ErrUnexpectedEOF, 50) }, make([]time.Duration, 50), time.Second},
		{"commands answered with 502", func(b *breaker) { b.commandFailure(ErrServiceUnavailable) }, make([]time.Duration, 50), time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := start
			b := newBreaker(DefaultBackoffMin, DefaultBackoffMax, threshold, func() time.Time { return now })
			for _, at := range tc.in {
				now = start.Add(at)
				tc.fail(b)
			}
			b.mu.Lock()
			got := b.blockedUntil().Sub(start)
			b.mu.Unlock()
			if got != tc.want {
				t.Fatalf("dials wait until %v after the outage began, want %v", got, tc.want)
			}
		})
	}
}

// connFailure is the failure of a dial that admit let through: since the trip
// that is the recovery dial.
func (b *breaker) connFailure(err error) time.Duration {
	b.mu.Lock()
	var id uint64
	if b.connectFailures >= b.failThreshold {
		b.probeSeq++
		id = b.probeSeq
		b.networkProbe = id
	}
	b.mu.Unlock()
	return b.connFailureProbe(id, err)
}

func dialFailed(b *breaker) { b.connFailureProbe(0, io.ErrUnexpectedEOF) }

// A provider that stays away is still asked less and less often: only the one
// dial that tests it extends the backoff, however many older ones fail beside it.
func TestOnlyTheRecoveryDialExtendsTheBackoff(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	b := newBreaker(DefaultBackoffMin, DefaultBackoffMax, DefaultFailThreshold, func() time.Time { return now })
	dialFailed(b)
	dialFailed(b)
	for _, want := range []time.Duration{2, 4, 8, 16, 32, 64, 120, 120} {
		b.mu.Lock()
		now = b.connectUntil
		b.mu.Unlock()
		id, err := b.admit()
		if id == 0 || err != nil {
			t.Fatalf("no recovery dial after the backoff: %v %v", id, err)
		}
		dialFailed(b)
		if d := b.connFailureProbe(id, io.ErrUnexpectedEOF); d != want*time.Second {
			t.Fatalf("backoff = %v, want %v", d, want*time.Second)
		}
		dialFailed(b)
	}
}

// The same for commands and refusals for the connection limit: a new one
// after the backoff doubles it.
func TestFailingAgainExtendsTheBackoff(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fail  func(b *breaker)
		until func(b *breaker) *time.Time
	}{
		{"commands", func(b *breaker) { b.commandFailure(ErrServiceUnavailable) }, func(b *breaker) *time.Time { return &b.commandUntil }},
		{"connection limit", func(b *breaker) { b.connLimitFailure(0, ErrConnectionLimit) }, func(b *breaker) *time.Time { return &b.connectUntil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(1_800_000_000, 0)
			b := newBreaker(DefaultBackoffMin, DefaultBackoffMax, 1, func() time.Time { return now })
			for _, want := range []time.Duration{1, 2, 4, 8, 16, 32, 64, 120, 120} {
				for range 10 {
					tc.fail(b)
				}
				if got := tc.until(b).Sub(now); got != want*time.Second {
					t.Fatalf("backoff = %v, want %v", got, want*time.Second)
				}
				now = *tc.until(b)
			}
		})
	}
}

// The same through the pool: eight requests, as many as may connect at once,
// whose connections all fail.
func TestProviderIsAskedSoonAfterParallelDialsFail(t *testing.T) {
	f := newFetcher(t, []config.UsenetProvider{{ID: "p", Name: "p", Enabled: true, Host: "127.0.0.1", Port: 119, Connections: maxPoolHandshakes}},
		Options{BackoffMin: DefaultBackoffMin, BackoffMax: DefaultBackoffMax, FailThreshold: DefaultFailThreshold, Retries: -1})
	p := f.pools[0]
	now := time.Unix(1_800_000_000, 0)
	p.brk.now = func() time.Time { return now }
	var dials atomic.Int32
	all := make(chan struct{})
	p.addrs.dial = func(ctx context.Context, _, _ string) (net.Conn, error) {
		if dials.Add(1) == maxPoolHandshakes {
			close(all)
		}
		select {
		case <-all:
			return nil, io.ErrUnexpectedEOF
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	var wg sync.WaitGroup
	for range maxPoolHandshakes {
		wg.Go(func() { _, _, _ = p.checkout(t.Context(), core.PriorityLive, false) })
	}
	wg.Wait()
	if n, failed := dials.Load(), p.errs.Load(); n != maxPoolHandshakes || failed != maxPoolHandshakes {
		t.Fatalf("%d connections, %d failed, want %d of each", n, failed, maxPoolHandshakes)
	}
	now = now.Add(DefaultBackoffMin - time.Millisecond)
	if id, err := p.brk.admit(); !errors.Is(err, ErrProviderBackoff) {
		t.Fatalf("asked again inside the backoff: %v %v", id, err)
	}
	now = now.Add(time.Millisecond)
	if id, err := p.brk.admit(); id == 0 || err != nil {
		t.Fatalf("not asked again after %v: %v %v", DefaultBackoffMin, id, err)
	}
}

// While a viewer waits, a provider that can't be reached is asked every five seconds at
// most. One that was reached and refuses rests as long as without a viewer.
func TestAViewerShortensOnlyTheRestOfAProviderThatIsAway(t *testing.T) {
	seconds := func(n ...time.Duration) (rests []time.Duration) {
		for _, s := range n {
			rests = append(rests, s*time.Second)
		}
		return rests
	}
	refused := fmt.Errorf("nntp: dial news:563: %w", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED})
	doubling := seconds(1, 2, 4, 8, 16, 32)
	for _, tc := range []struct {
		name string
		err  error
		none bool // nobody waits
		want []time.Duration
	}{
		{"refused", refused, false, seconds(1, 2, 4, 5, 5, 5)},
		{"no answer", fmt.Errorf("nntp: dial news:563: %w", context.DeadlineExceeded), false, seconds(1, 2, 4, 5, 5, 5)},
		{"refused, and nobody waits", refused, true, doubling},
		{"too many connections", fmt.Errorf("%w: 502 too many connections", ErrConnectionLimit), false, doubling},
		{"too many addresses", errors.New("481 max number of simultaneous IP addresses"), false, doubling},
		{"cut off at the greeting", io.ErrUnexpectedEOF, false, doubling},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(1_800_000_000, 0)
			b := newBreaker(DefaultBackoffMin, DefaultBackoffMax, 1, func() time.Time { return now })
			fail := func(waited bool) time.Duration {
				b.connFailure(tc.err)
				for range 2 { // two reads wait
					if waited {
						b.awaited()
					}
				}
				rest := b.blockedUntil().Sub(now)
				now = now.Add(rest)
				return rest
			}
			var got []time.Duration
			for range tc.want {
				got = append(got, fail(!tc.none))
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("rests of %v, want %v", got, tc.want)
			}
			// The short rests have not made the later ones longer.
			if rest := fail(false); tc.want[5] == 5*time.Second && rest != 8*time.Second {
				t.Errorf("when the viewer has left it rests %v", rest)
			}
		})
	}
}

// One connection can fail before the other reads have reached the
// provider. When its dial pause ends, the remaining reads wake together.
// The first failure still belongs to this wave until a login succeeds.
func TestFirstFailedDialCountsTowardTheWave(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var dials atomic.Int32
		release := make(chan struct{})
		f := newFetcher(t, []config.UsenetProvider{{ID: "p", Enabled: true, Host: "127.0.0.1", Port: 119, Connections: 10}}, Options{KeepAlive: -1, DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if dials.Add(1) > 1 {
				select {
				case <-release:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			return nil, &net.OpError{Op: "dial", Net: network, Err: syscall.ECONNREFUSED}
		}})
		defer f.Close()
		p := poolFor(t, f, "p")
		ask := func() {
			if _, err := p.get(t.Context(), core.PriorityLive); err == nil {
				t.Error("connected to a provider that refused every dial")
			}
		}
		ask()
		var reads sync.WaitGroup
		for range 9 {
			reads.Go(ask)
		}
		time.Sleep(2 * defaultDialBackoff)
		synctest.Wait()
		close(release)
		reads.Wait()
		if got := dials.Load(); got != maxPoolHandshakes {
			t.Fatalf("tried %d connections before recovery, want %d", got, maxPoolHandshakes)
		}
	})
}
