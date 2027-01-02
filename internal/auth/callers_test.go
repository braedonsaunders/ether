package auth

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/clientnet"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/store"
)

func from(addr string) context.Context {
	return clientnet.WithCaller(context.Background(), netip.MustParseAddr(addr))
}

type heldValidator struct {
	calls   atomic.Int32
	release chan struct{}
}

func (v *heldValidator) Account(context.Context, string) (*plextv.Account, error) {
	v.calls.Add(1)
	<-v.release
	return nil, core.ErrUnauthorized
}
func (*heldValidator) HasServer(context.Context, string, int64, int64) (bool, error) {
	return false, nil
}

// until waits for what other goroutines are about to do. The limit is only
// against hanging.
func until(t *testing.T, done func() bool) {
	t.Helper()
	for stop := time.Now().Add(time.Minute); !done(); time.Sleep(time.Millisecond) {
		if time.Now().After(stop) {
			t.Fatal("did not happen")
		}
	}
}

func TestOneAddressCannotHoldEveryTokenCheck(t *testing.T) {
	s, _, _ := setup(t)
	v := &heldValidator{release: make(chan struct{})}
	s.o.Validator = v
	const many = 30
	results := make(chan error, many+1)
	check := func(ctx context.Context, token string) {
		go func() { _, err := s.Authenticate(ctx, token); results <- err }()
	}
	for i := range many {
		check(from("203.0.113.7"), fmt.Sprint("made-up-", i))
	}
	until(t, func() bool {
		s.callers.mu.Lock()
		defer s.callers.mu.Unlock()
		a := s.callers.byAddr["203.0.113.7"]
		return a != nil && a.checks == many && v.calls.Load() >= callerChecks
	})
	if n := v.calls.Load(); n != callerChecks {
		t.Fatalf("one address has %d checks running, want %d", n, callerChecks)
	}
	check(from("198.51.100.4"), "somebody-else")
	until(t, func() bool { return v.calls.Load() == callerChecks+1 })
	close(v.release)
	// Every one of them is checked in the end: waiting is not being turned away.
	for range many + 1 {
		if err := <-results; !errors.Is(err, core.ErrUnauthorized) {
			t.Fatal(err)
		}
	}
	if n := v.calls.Load(); n != many+1 {
		t.Fatalf("%d of %d checked", n, many+1)
	}
}

func TestAcceptedTokensAreNotHeldBack(t *testing.T) {
	s, v, c := setup(t)
	const address = "203.0.113.7"
	// Refused once, let in afterwards: it is remembered like any other.
	if _, err := s.Authenticate(from(address), "late"); !errors.Is(err, core.ErrUnauthorized) {
		t.Fatal(err)
	}
	v.mu.Lock()
	v.accounts["late"] = v.accounts["owner-device"]
	v.mu.Unlock()
	c.add(11 * time.Minute)
	for _, token := range []string{"late", "owner-device"} {
		if u, err := s.Authenticate(from(address), token); err != nil || !u.IsOwner {
			t.Fatal(token, u, err)
		}
	}
	if idle := store.BookkeepingIdle(s.db); idle != nil {
		<-idle
	}
	// With the address's share full and after a restart, they still get in.
	full := &caller{turns: make(chan struct{}, callerChecks), checks: callerChecks + callerWaiting}
	s.callers.byAddr = map[string]*caller{address: full}
	s.mu.Lock()
	clear(s.pos)
	s.mu.Unlock()
	for _, token := range []string{"late", "owner-device"} {
		if u, err := s.Authenticate(from(address), token); err != nil || !u.IsOwner {
			t.Fatal(token, u, err)
		}
	}
	// An unknown one is turned away there, and nowhere else.
	if _, err := s.Authenticate(from(address), "unknown"); errors.Is(err, core.ErrUnauthorized) || err == nil {
		t.Fatal(err)
	}
	for _, ctx := range []context.Context{from("198.51.100.4"), from("192.168.1.20"), context.Background()} {
		if _, err := s.Authenticate(ctx, "unknown"); !errors.Is(err, core.ErrUnauthorized) {
			t.Fatal(err)
		}
	}
}
