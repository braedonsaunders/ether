package debrid

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

type huntWaitContext struct {
	context.Context
	resume chan struct{}
}

func (c huntWaitContext) Value(key any) any {
	if _, ok := key.(capWaitKey); ok {
		<-c.resume
	}
	return c.Context.Value(key)
}

func TestHuntCancelledDialCannotAbsorbNextGrant(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newConnCap(1)
		const addr = "home.invalid:443"
		if err := c.acquire(t.Context(), addr); err != nil {
			t.Fatal(err)
		}
		// Pause at the wait-accounting lookup after cancellation is observed.
		resume := make(chan struct{})
		ctx, cancel := context.WithCancel(t.Context())
		first := huntWaitContext{ctx, resume}
		gone := make(chan error, 1)
		go func() { gone <- c.acquire(first, addr) }()
		synctest.Wait()
		cancel()
		synctest.Wait()
		c.release(addr)
		second, stop := context.WithCancel(t.Context())
		defer stop()
		next := make(chan error, 1)
		go func() { next <- c.acquire(second, addr) }()
		synctest.Wait()
		close(resume)
		if err := <-gone; err != context.Canceled {
			t.Fatalf("first dial: %v", err)
		}
		synctest.Wait()
		select {
		case err := <-next:
			if err != nil {
				t.Fatal(err)
			}
			c.release(addr)
		default:
			stop()
			<-next
			t.Fatalf("next dial stranded with no sockets open, cap counts %d", c.open[addr])
		}
	})
}

// Hold the first waiter outside the lock, just before it can see a wakeup.
type sleepingDial struct {
	context.Context
	wake chan struct{}
}

func (s sleepingDial) Done() <-chan struct{} {
	<-s.wake
	return s.Context.Done()
}

func TestConnCapGrantsBothFreePlaces(t *testing.T) {
	for _, gap := range []time.Duration{0, 250 * time.Millisecond} {
		t.Run(gap.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const addr = "media.invalid:443"
				c := newConnCap(2)
				c.dialGap = gap
				ctx, cancel := context.WithCancel(context.WithValue(t.Context(), fetchModeKey{}, fetchUrgent))
				defer cancel()
				for range 2 {
					if err := c.acquire(ctx, addr); err != nil {
						t.Fatal(err)
					}
				}
				wake := make(chan struct{})
				first, second := make(chan error, 1), make(chan error, 1)
				go func() { first <- c.acquire(sleepingDial{ctx, wake}, addr) }()
				synctest.Wait()
				go func() { second <- c.acquire(ctx, addr) }()
				synctest.Wait()
				// Only the second waiter can run. Give it both slots at once.
				c.mu.Lock()
				delete(c.open, addr)
				c.signalLocked()
				c.mu.Unlock()
				synctest.Wait()
				close(wake)
				synctest.Wait()
				for _, result := range []chan error{first, second} {
					select {
					case err := <-result:
						if err != nil {
							t.Fatal(err)
						}
					default:
						cancel()
						t.Fatal("urgent dial still waiting with a place free")
					}
				}
				c.release(addr)
				c.release(addr)
			})
		})
	}
}
