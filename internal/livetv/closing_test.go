package livetv

import (
	"bytes"
	"context"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// Count only the cleanup stacks, independently of other package activity.
func closingStacks() int {
	for size := 64 << 10; ; size *= 2 {
		buf := make([]byte, size)
		n := runtime.Stack(buf, true)
		if n == len(buf) {
			continue
		}
		count := 0
		for stack := range bytes.SplitSeq(buf[:n], []byte("\n\n")) {
			for _, name := range []string{"livetv.closes.func", ".preemptIdleProvider.func", ".yieldIdleForCapacity.func", ".endLocked.func", "livetv.awaitClosing.func"} {
				if bytes.Contains(stack, []byte(name)) {
					count++
					break
				}
			}
		}
		return count
	}
}

func TestClosingPlace(t *testing.T) {
	for _, resource := range []string{"converter", "line"} {
		for _, mode := range []string{"hang", "slow", "both"} {
			t.Run(resource+"/"+mode, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					s := new(Service)
					add := func(id string) func() {
						done := hangs(s, id)
						if resource == "line" {
							release, err := s.trackBroadcastProvider("account", id, id)
							if err != nil {
								t.Fatal(err)
							}
							return func() { release(); done() }
						}
						return done
					}
					if mode != "slow" {
						defer add("hung")()
					}
					if mode != "hang" {
						time.AfterFunc(2*time.Second, add("slow"))
					}
					press := func() bool {
						ctx := context.WithValue(t.Context(), deviceSwitchKey{}, &deviceSwitch{})
						if resource == "line" {
							return s.preemptIdleProvider(ctx, "account", "new")
						}
						return s.broadcasts.yieldIdleForCapacity(ctx, nil)
					}
					start := time.Now()
					retry := press()
					synctest.Wait()
					if mode != "hang" {
						if !retry || time.Since(start) != 2*time.Second {
							t.Fatalf("retry %v after %v", retry, time.Since(start))
						}
						return
					}
					if elapsed := time.Since(start); elapsed != placeComes {
						t.Errorf("first wait %v", elapsed)
					}
					before := closingStacks()
					for i := 2; i <= 10; i++ {
						start = time.Now()
						if press() || time.Since(start) != 0 {
							t.Errorf("press %d still waited %v or counted the hung place", i, time.Since(start))
						}
					}
					synctest.Wait()
					if after := closingStacks(); after != before {
						t.Errorf("cleanup goroutines grew from %d to %d", before, after)
					}
					if len(s.broadcasts.retiring) != 1 {
						t.Error("the hung output must still be closing")
					}
					if resource == "line" && len(s.broadcastProviders["account"]) != 1 {
						t.Error("line released before close")
					}
				})
			})
		}
	}
}

func TestIndependentEncoderEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := new(broadcast)
		held := make(chan struct{})
		defer close(held)
		b.mu.Lock()
		b.endLocked(func() { <-held })
		b.mu.Unlock()
		synctest.Wait()
		before := closingStacks()
		for range 10 {
			b.mu.Lock()
			b.endLocked(func() {})
			b.mu.Unlock()
			synctest.Wait()
		}
		if after := closingStacks(); after != before {
			t.Errorf("one blocked encoder left %d extra cleanup goroutines", after-before)
		}
	})
}

// Idle encoders on one watched output also release their places independently.
func TestIdleEncoderEndsIndependently(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stuck, slow := make(chan struct{}), make(chan struct{})
		defer close(stuck)
		b := &broadcast{viewers: 1, renditions: map[string]*broadcastRendition{
			"stuck": {cancel: func() {}, encoder: hangingEncoder{exits: stuck}},
			"slow":  {cancel: func() {}, encoder: hangingEncoder{exits: slow}},
		}}
		r := broadcastRegistry{outputs: map[broadcastKey]*broadcast{{channelID: "live"}: b}}
		time.AfterFunc(2*time.Second, func() { close(slow) })
		start := time.Now()
		if !r.yieldIdleForCapacity(t.Context(), nil) || time.Since(start) != 2*time.Second {
			t.Fatalf("first release after %v", time.Since(start))
		}
		if r.yieldIdleForCapacity(t.Context(), nil) || time.Since(start) != placeComes {
			t.Fatalf("remaining wait ended at %v", time.Since(start))
		}
	})
}

// The last viewer leaves after the new one starts attaching. The old
// rendition's writer is still in Close when the new start is refused.
func TestClosingWriterDuringJoin(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		release, cancel, wait time.Duration
		want                  error
	}{
		{"available", 2 * time.Second, 0, 2 * time.Second, nil},
		{"late", 5500 * time.Millisecond, 0, placeComes, transcode.ErrTooManyTranscodes},
		{"stuck", time.Minute, 0, placeComes, transcode.ErrTooManyTranscodes},
		{"cancel", time.Minute, time.Second, time.Second, context.Canceled},
		{"library", time.Minute, time.Second, time.Second, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var occupied atomic.Bool
				exits := make(chan struct{})
				runner := &slotAwareFakeRunner{startEnc: func(req transcode.EncoderRequest) (transcode.ContinuousEncoder, error) {
					if !occupied.CompareAndSwap(false, true) {
						return nil, transcode.ErrTooManyTranscodes
					}
					return &closableEncoder{tracked: hangingEncoder{}, onClose: func() {
						if req.Decision.MaxHeight == 1080 {
							<-exits
						}
						occupied.Store(false)
					}}, nil
				}}
				b, err := newBroadcast(t.Context(), runner, broadcastFakePlanner{}, smallBroadcastFormat())
				if err != nil {
					t.Fatal(err)
				}
				b.providerBacked = tc.name != "library"
				key := broadcastKey{channelID: "live"}
				registry := broadcastRegistry{outputs: map[broadcastKey]*broadcast{key: b}}
				defer registry.close()
				old, err := registry.acquireOutput(t.Context(), key, "old", core.Decision{MaxHeight: 1080}, nil)
				if err != nil {
					t.Fatal(err)
				}
				registry.onAcquire = old.close
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.cancel != 0 {
					time.AfterFunc(tc.cancel, cancel)
				}
				timer := time.AfterFunc(tc.release, func() { close(exits) })
				defer func() {
					if timer.Stop() {
						close(exits)
					}
				}()
				start := time.Now()
				next, err := registry.acquireOutput(ctx, key, "new", core.Decision{MaxHeight: 720}, nil)
				elapsed := time.Since(start)
				if next != nil {
					defer next.close()
				}
				if elapsed != tc.wait || !errors.Is(err, tc.want) {
					t.Errorf("joined after %v with %v, want %v with %v", elapsed, err, tc.wait, tc.want)
				}
				if tc.want != nil {
					// A later press has at most the balance of the same five seconds.
					registry.yieldIdleForCapacity(t.Context(), nil)
					if time.Since(start) != placeComes {
						t.Errorf("second press waited until %v", time.Since(start))
					}
				}
				if tc.want != nil && !occupied.Load() {
					t.Error("old reservation released before the writer closed")
				}
			})
		})
	}
}

func TestClosingTwoSlots(t *testing.T) {
	t.Run("join", func(t *testing.T) { closingTwoSlots(t, "join", 2) })
	t.Run("both attached", func(t *testing.T) { closingTwoSlots(t, "both", 2) })
	t.Run("free third slot", func(t *testing.T) { closingTwoSlots(t, "leave", 3) })
	t.Run("full", func(t *testing.T) { closingTwoSlots(t, "leave", 2) })
	t.Run("idle third slot", func(t *testing.T) { closingTwoSlots(t, "idle", 3) })
	t.Run("leave during start", func(t *testing.T) { closingTwoSlots(t, "during", 2) })
	t.Run("deadline", func(t *testing.T) { closingTwoSlots(t, "deadline", 2) })
}

func closingTwoSlots(t *testing.T, order string, capacity int32) {
	synctest.Test(t, func(t *testing.T) {
		var slots atomic.Int32
		var onRefusal func()
		held := make(chan struct{})
		runner := &slotAwareFakeRunner{startEnc: func(req transcode.EncoderRequest) (transcode.ContinuousEncoder, error) {
			if slots.Add(1) > capacity {
				slots.Add(-1)
				if onRefusal != nil {
					onRefusal()
					onRefusal = nil
				}
				return nil, transcode.ErrTooManyTranscodes
			}
			var released atomic.Bool
			return &closableEncoder{tracked: hangingEncoder{}, onClose: func() {
				switch req.Decision.MaxHeight {
				case 1080:
					<-held
				case 720:
					time.Sleep(2 * time.Second)
				}
				if released.CompareAndSwap(false, true) {
					slots.Add(-1)
				}
			}}, nil
		}}
		output := func() *broadcast {
			b, err := newBroadcast(t.Context(), runner, broadcastFakePlanner{}, smallBroadcastFormat())
			if err != nil {
				t.Fatal(err)
			}
			b.providerBacked = true
			return b
		}
		first, other := broadcastKey{channelID: "first"}, broadcastKey{channelID: "other"}
		reg := broadcastRegistry{outputs: map[broadcastKey]*broadcast{first: output(), other: output()}}
		defer reg.close()
		defer reg.outputs[first].close()
		release := sync.OnceFunc(func() { close(held) })
		defer release()
		watch := func(k broadcastKey, id string, height int) *broadcastLease {
			l, err := reg.acquireOutput(t.Context(), k, id, core.Decision{MaxHeight: height}, nil)
			if err != nil {
				t.Fatal(err)
			}
			return l
		}
		if order == "leave" || order == "idle" || order == "during" || order == "deadline" {
			a := watch(first, "a", 1080)
			b := watch(first, "b", 720)
			defer b.close()
			if order == "idle" {
				reg.outputs[other].providerBacked = false
				watch(other, "library", 360).close()
			}
			start := time.Now()
			if order == "during" {
				onRefusal = a.close
			} else {
				a.close()
			}

			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			want := time.Duration(0)
			var wantErr error
			if order == "deadline" {
				want, wantErr = 4*time.Second, context.DeadlineExceeded
				time.AfterFunc(6*time.Second, release)
			} else if capacity == 2 {
				want = 2 * time.Second
				time.AfterFunc(want, release)
			} else {
				time.AfterFunc(6*time.Second, release)
			}
			c, err := reg.acquireOutput(ctx, first, "c", core.Decision{MaxHeight: 480}, nil)
			if c != nil {
				defer c.close()
			}
			if !errors.Is(err, wantErr) || time.Since(start) != want {
				t.Fatalf("third join after %v: %v, want %v with %v", time.Since(start), err, want, wantErr)
			}
			return
		}
		if order == "both" {
			last := broadcastKey{channelID: "last"}
			reg.outputs[last] = output()
			a := watch(first, "a", 720)
			b := watch(first, "b", 480)
			start := time.Now()
			a.close()
			b.close()
			c := watch(other, "c", 360)
			defer c.close()
			if time.Since(start) != 0 {
				t.Error("fast slot waited for the slow writer")
			}
			d := watch(last, "d", 240)
			defer d.close()
			if time.Since(start) != 2*time.Second || slots.Load() != 2 {
				t.Fatalf("waited %v with %d occupied", time.Since(start), slots.Load())
			}
			return
		}
		a := watch(first, "a", 1080)
		reg.onAcquire = a.close
		b := watch(first, "b", 720)
		reg.onAcquire = nil
		go b.close()
		synctest.Wait()
		start := time.Now()
		c := watch(other, "c", 480)
		defer c.close()
		if time.Since(start) != 2*time.Second || slots.Load() != 2 {
			t.Fatalf("waited %v with %d occupied", time.Since(start), slots.Load())
		}
	})
}

func TestClosingCancelledStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		exits := make(chan struct{})
		runner := &slotAwareFakeRunner{startEnc: func(req transcode.EncoderRequest) (transcode.ContinuousEncoder, error) {
			if req.Decision.MaxHeight == 1080 {
				cancel()
				return hangingEncoder{exits: exits}, nil
			}
			return &closableEncoder{tracked: hangingEncoder{}, onClose: func() {}}, nil
		}}
		b, err := newBroadcast(t.Context(), runner, broadcastFakePlanner{}, smallBroadcastFormat())
		if err != nil {
			t.Fatal(err)
		}
		defer b.close()
		timer := time.AfterFunc(time.Minute, func() { close(exits) })
		defer func() {
			if timer.Stop() {
				close(exits)
			}
		}()
		start := time.Now()
		_, _, err = b.attachRendition(ctx, "first", core.Decision{MaxHeight: 1080})
		if !errors.Is(err, context.Canceled) || time.Since(start) != 0 {
			t.Errorf("cancel returned %v after %v", err, time.Since(start))
		}
		_, _, err = b.attachRendition(t.Context(), "next", core.Decision{MaxHeight: 720})
		if err != nil || time.Since(start) > placeComes {
			t.Errorf("second join %v at %v", err, time.Since(start))
		}
	})
}
