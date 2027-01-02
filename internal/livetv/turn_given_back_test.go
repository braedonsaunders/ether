package livetv

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"
)

// A start whose caller left before its time came has its place in the hourly allowance
// back, once.
func TestAStartNobodyWaitsForIsGivenBack(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	later := now.Add(time.Second)
	var r tapRegistry
	for _, at := range []time.Time{now, now, later} {
		if err := r.reserveOpen("p", 3, at, at); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.reserveOpen("p", 3, now, now); !errors.Is(err, ErrProviderPaced) {
		t.Fatalf("a fourth start: %v", err)
	}
	r.giveBack("p", later, now)
	r.giveBack("p", later, now) // once only
	if err := r.reserveOpen("p", 3, later, later); err != nil {
		t.Fatalf("the place given back: %v", err)
	}
	if err := r.reserveOpen("p", 3, later, later); !errors.Is(err, ErrProviderPaced) {
		t.Fatalf("one place given back let two in: %v", err)
	}
}

// Every wait for a line gives its place in the hourly allowance back when it is broken off.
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
				s.inputRelay.taps.streamEndedLocked("login", time.Now())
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
				if n := len(s.inputRelay.taps.pace["login"].opens); n != 3 {
					t.Fatalf("%d starts booked, want 3", n)
				}
				time.Sleep(500 * time.Millisecond)
				cancel()
				synctest.Wait()
				if n := len(s.inputRelay.taps.pace["login"].opens); n != 0 {
					t.Fatalf("%d starts booked after all left, want 0", n)
				}
				// The same input books anew instead of opening unbooked.
				left.ctx = t.Context()
				if waited, err := s.paceGrant(t.Context(), left); err != nil || waited != 1500*time.Millisecond {
					t.Fatalf("the start after three left waited %s (%v)", waited, err)
				}
				if n := len(s.inputRelay.taps.pace["login"].opens); n != 1 {
					t.Fatalf("%d starts booked, want 1", n)
				}
			})
		})
	}
}
