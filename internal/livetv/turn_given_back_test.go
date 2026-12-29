package livetv

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

// A start whose caller left before its time came makes nobody wait who comes
// later, and never brings two starts closer than the gap.
func TestATurnNobodyWaitsForIsGivenBack(t *testing.T) {
	const gap = 2 * time.Second
	now := time.Unix(1_000_000, 0)
	at := func(d time.Duration) time.Time { return now.Add(d) }
	for _, tc := range []struct {
		name  string
		books int             // starts booked at zero, 2 s apart
		leave []int           // those that leave, in this order
		when  time.Duration   // when they leave
		want  []time.Duration // the starts booked right after that
	}{
		{"nobody leaves", 3, nil, 0, []time.Duration{6 * time.Second}},
		{"the last two leave", 3, []int{1, 2}, 0, []time.Duration{2 * time.Second, 4 * time.Second}},
		{"the last two leave, the last one first", 3, []int{2, 1}, 0, []time.Duration{2 * time.Second, 4 * time.Second}},
		{"the last three of six leave", 6, []int{3, 4, 5}, time.Second, []time.Duration{6 * time.Second, 8 * time.Second}},
		{"one in the middle leaves", 3, []int{1}, 0, []time.Duration{6 * time.Second, 8 * time.Second}},
		{"all leave half a second after an opening", 3, []int{1, 2}, 500 * time.Millisecond, []time.Duration{2 * time.Second}},
		{"all leave long after the last opening", 3, []int{2}, 3900 * time.Millisecond, []time.Duration{4 * time.Second}},
		{"left as the turn came", 2, []int{1}, 2 * time.Second, []time.Duration{4 * time.Second}},
		{"left after the turn came", 2, []int{0, 1}, 3 * time.Second, []time.Duration{4 * time.Second}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var r tapRegistry
			var booked []time.Time
			for range tc.books {
				_, start, err := r.reserveOpen("p", gap, 0, now)
				if err != nil {
					t.Fatal(err)
				}
				booked = append(booked, start)
			}
			for _, i := range tc.leave {
				r.giveBack("p", gap, booked[i], at(tc.when))
			}
			for _, want := range tc.want {
				wait, start, err := r.reserveOpen("p", gap, 0, at(tc.when))
				if err != nil || !start.Equal(at(want)) || wait != want-tc.when {
					t.Fatalf("booked %s after zero (wait %s, %v), want %s", start.Sub(now), wait, err, want)
				}
			}
		})
	}

	t.Run("the hourly allowance has its place again", func(t *testing.T) {
		var r tapRegistry
		var last time.Time
		for range 3 {
			_, last, _ = r.reserveOpen("p", gap, 3, now)
		}
		if _, _, err := r.reserveOpen("p", gap, 3, now); !errors.Is(err, ErrProviderPaced) {
			t.Fatalf("a fourth start: %v", err)
		}
		r.giveBack("p", gap, last, now)
		r.giveBack("p", gap, last, now) // once only
		if _, start, err := r.reserveOpen("p", gap, 3, now); err != nil || !start.Equal(last) {
			t.Fatalf("the place given back: %s %v", start.Sub(now), err)
		}
		if _, _, err := r.reserveOpen("p", gap, 3, now); !errors.Is(err, ErrProviderPaced) {
			t.Fatalf("one place given back let two in: %v", err)
		}
	})

	t.Run("two hundred come and go", func(t *testing.T) {
		for seed := range uint64(50) {
			rnd := rand.New(rand.NewPCG(seed, 1))
			var r tapRegistry
			var waiting, opened []time.Time
			clock := now
			for range 200 {
				clock = clock.Add(time.Duration(rnd.IntN(2500)) * time.Millisecond)
				waiting = slices.DeleteFunc(waiting, func(start time.Time) bool {
					if start.After(clock) {
						return false
					}
					opened = append(opened, start)
					return true
				})
				_, start, err := r.reserveOpen("p", gap, 0, clock)
				if err != nil {
					t.Fatal(err)
				}
				waiting = append(waiting, start)
				for len(waiting) > 0 && rnd.IntN(2) == 0 {
					i := rnd.IntN(len(waiting))
					r.giveBack("p", gap, waiting[i], clock)
					if waiting[i].After(clock) {
						waiting = slices.Delete(waiting, i, i+1)
					}
				}
			}
			opened = append(opened, waiting...)
			slices.SortFunc(opened, time.Time.Compare)
			for i := 1; i < len(opened); i++ {
				if d := opened[i].Sub(opened[i-1]); d < gap {
					t.Fatalf("seed %d: two starts %s apart", seed, d)
				}
			}
		}
	})
}

// Every wait for a login's turn gives it back when it is broken off.
func TestEveryBrokenOffWaitGivesItsTurnBack(t *testing.T) {
	waits := map[string]func(s *Service, ctx context.Context, g *inputGrant){
		"viewer left": func(s *Service, ctx context.Context, g *inputGrant) {
			if _, err := s.paceGrant(ctx, g); !errors.Is(err, context.Canceled) {
				t.Errorf("a wait that was broken off: %v", err)
			}
		},
		"start ended": func(s *Service, ctx context.Context, g *inputGrant) {
			g.ctx = ctx
			if _, err := s.paceGrant(context.WithoutCancel(ctx), g); !errors.Is(err, context.Canceled) {
				t.Errorf("a wait that was broken off: %v", err)
			}
		},
		"reconnect": func(s *Service, ctx context.Context, g *inputGrant) {
			tap := &upstreamTap{reg: &s.inputRelay.taps, source: "login"}
			if _, err := s.reopenTap(ctx, tap, g, "http://provider.test/a"); !errors.Is(err, context.Canceled) {
				t.Errorf("a wait that was broken off: %v", err)
			}
		},
		"second connection": func(s *Service, ctx context.Context, g *inputGrant) {
			ctx, cancel := context.WithCancel(ctx)
			tap := &upstreamTap{reg: &s.inputRelay.taps, source: "login", ctx: ctx}
			s.runTapRace(ctx, cancel, make(chan struct{}), tap, g, "http://provider.test/a", func() {}, tapStallDecision{})
		},
	}
	for name, wait := range waits {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := &Service{ctx: t.Context(), o: Options{Now: time.Now, Logger: slog.New(slog.DiscardHandler)}}
				s.authCache.m = map[string]authEntry{"login": {gap: 2 * time.Second, perHour: 50}}
				grant := func() *inputGrant {
					return &inputGrant{ctx: t.Context(), source: "login", histChannel: "a", histSrc: StreamSource{ID: "one"},
						resources: map[string]*relayResource{"0": {url: "http://provider.test/a"}}}
				}
				if waited, err := s.paceGrant(t.Context(), grant()); err != nil || waited != 0 {
					t.Fatalf("the first start: %s %v", waited, err)
				}
				ctx, cancel := context.WithCancel(t.Context())
				left := grant()
				for i := range 3 {
					g := left
					if i > 0 {
						g = grant()
					}
					go wait(s, ctx, g)
					synctest.Wait()
				}
				if n := len(s.inputRelay.taps.pace["login"].opens); n != 4 {
					t.Fatalf("%d starts booked, want 4", n)
				}
				time.Sleep(500 * time.Millisecond)
				cancel()
				synctest.Wait()
				if n := len(s.inputRelay.taps.pace["login"].opens); n != 1 {
					t.Fatalf("%d starts booked after three left, want 1", n)
				}
				// The same input books anew instead of opening unbooked.
				for i, want := range []time.Duration{1500 * time.Millisecond, 2 * time.Second} {
					g := left
					if i > 0 {
						g = grant()
					}
					left.ctx = t.Context()
					if waited, err := s.paceGrant(t.Context(), g); err != nil || waited != want {
						t.Fatalf("start %d after three left waited %s (%v), want %s", i, waited, err, want)
					}
				}
			})
		})
	}
}
