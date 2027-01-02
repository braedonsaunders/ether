package debrid

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// All requests of a kind together stay inside what its provider allows.
func TestCallsPerMinute(t *testing.T) {
	for kind, want := range map[string]int{
		config.DebridRealDebrid: 250 - 12 - 24 - 24,
		config.DebridAllDebrid:  600 - 12,
		config.DebridDebridLink: 60 - 12,
		config.DebridEasyDebrid: 60,
	} {
		now := time.Unix(1_800_000_000, 0)
		p := &accountPacer{kind: kind}
		for i := range want {
			if next := p.windowAt(now, false, false, nil); !next.IsZero() {
				t.Fatalf("%s: request %d of %d refused", kind, i+1, want)
			}
		}
		if next := p.windowAt(now, false, false, nil); !next.Equal(now.Add(time.Minute)) {
			t.Errorf("%s: request past the limit may leave at %v", kind, next)
		}
	}
}

// Every request counts against one budget, adds too. Other work leaves a third
// of it to Play, which waits for a place instead of failing.
func TestSharedCallsPerMinute(t *testing.T) {
	for kind, limit := range map[string]int{config.DebridPremiumize: 300, config.DebridOffcloud: 150} {
		start := time.Unix(1_800_000_000, 0)
		now := start
		p := &accountPacer{kind: kind, now: func() time.Time { return now }}
		p.wait = func(_ context.Context, d time.Duration) error { now = now.Add(d); return nil }
		background, _ := core.WithSpeculative(t.Context())
		for i := range limit {
			ctx := background
			if i >= limit*2/3 {
				ctx = t.Context()
			}
			if err := p.reserveShared(ctx, true); err != nil {
				t.Fatalf("%s: request %d of %d: %v", kind, i+1, limit, err)
			}
		}
		if err := p.reserveShared(background, false); !errors.Is(err, core.ErrBudgetExhausted) {
			t.Fatalf("%s: background request past the limit: %v", kind, err)
		}
		now = start.Add(50 * time.Second)
		if err := p.reserveShared(t.Context(), false); err != nil || !now.Equal(start.Add(time.Minute)) {
			t.Fatalf("%s: Play got %v at %v", kind, err, now)
		}
	}
	if err := (&accountPacer{kind: config.DebridRealDebrid}).reserveShared(t.Context(), true); err != nil {
		t.Fatal(err)
	}
}

func TestTorBoxBudgets(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	start := now
	waits := 0
	p := &accountPacer{kind: config.DebridTorBox, now: func() time.Time { return now }}
	p.wait = func(_ context.Context, d time.Duration) error { now = now.Add(d); waits++; return nil }
	play := t.Context()
	background, _ := core.WithSpeculative(t.Context())
	take := func(ctx context.Context, link bool, n int) {
		t.Helper()
		for i := range n {
			if err := p.reserveShared(ctx, link); err != nil {
				t.Fatalf("request %d of %d: %v", i+1, n, err)
			}
		}
	}

	// Background work leaves the last third of the links to Play.
	take(background, true, torBoxLinksPerWindow*2/3)
	if err := p.reserveShared(background, true); !errors.Is(err, core.ErrBudgetExhausted) {
		t.Fatalf("background link past its share: %v", err)
	}
	take(play, true, torBoxLinksPerWindow/3)
	// No Play waits minutes for a link; it can use another source.
	if err := p.reserveShared(play, true); !errors.Is(err, core.ErrDebridThrottled) || waits != 0 {
		t.Fatalf("link past the budget: %v after %d waits", err, waits)
	}
	// Other requests go on up to their own limit.
	take(play, false, torBoxCallsPerMinute-torBoxLinksPerWindow)
	if err := p.reserveShared(background, false); !errors.Is(err, core.ErrBudgetExhausted) {
		t.Fatalf("background request past the limit: %v", err)
	}
	// A short wait is worth it.
	now = start.Add(time.Minute - time.Second)
	take(play, false, 1)
	if waits != 1 || !now.Equal(start.Add(time.Minute)) {
		t.Fatalf("waited %d times until %v", waits, now)
	}
	now = start.Add(torBoxLinkWindow)
	take(play, true, 1)

	p.applyPause(now.Add(time.Minute))
	if err := p.reserveShared(play, false); !errors.Is(err, core.ErrDebridThrottled) {
		t.Fatalf("request during a pause: %v", err)
	}
}

// Keep adds nothing without a link for it, and comes back once for its whole
// share.
func TestKeepLinkWait(t *testing.T) {
	start := time.Unix(1_800_000_000, 0)
	now := start
	p := &accountPacer{kind: config.DebridTorBox, now: func() time.Time { return now }}
	keep := core.WithKeepAdd(t.Context())
	const share = torBoxLinksPerWindow * 2 / 3
	for range share {
		if at := p.keepLinkWait(); !at.IsZero() {
			t.Fatalf("waits until %v with links left", at)
		}
		now = now.Add(time.Second)
		if err := p.reserveShared(keep, true); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.reserveShared(keep, true); !errors.Is(err, core.ErrWaitingForSlot) {
		t.Fatalf("link past Keep's share: %v", err)
	}
	until := start.Add(share*time.Second + torBoxLinkWindow)
	if at := p.keepLinkWait(); !at.Equal(until) {
		t.Fatalf("Keep comes back at %v, want %v", at, until)
	}
	now = until
	if at := p.keepLinkWait(); !at.IsZero() {
		t.Fatalf("still waits until %v", at)
	}
	p.kind = config.DebridRealDebrid
	if at := p.keepLinkWait(); !at.IsZero() {
		t.Fatalf("Real-Debrid waits until %v", at)
	}
}

func TestDebridLinkFloodPausesForAnHour(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	for name, tc := range map[string]struct {
		status      int
		code, after string
		want        time.Duration
	}{
		"flood":             {http.StatusBadRequest, "floodDetected", "", time.Hour},
		"flood as 429":      {http.StatusTooManyRequests, "floodDetected", "", time.Hour},
		"flood with a time": {http.StatusTooManyRequests, "floodDetected", "60", time.Minute},
		"another limit":     {http.StatusBadRequest, "maxLink", "", 8 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.after != "" {
					w.Header().Set("Retry-After", tc.after)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{"success":false,"error":"` + tc.code + `"}`))
			}))
			defer srv.Close()
			opts := fastOpts(srv.URL)
			opts.Now = func() time.Time { return now }
			p := newDebridLink(testKey, opts)
			if _, err := p.Account(t.Context()); !errors.Is(err, ErrRateLimited) {
				t.Fatal(err)
			}
			if got := p.pace.retryAt().Sub(now); got != tc.want {
				t.Errorf("paused for %v, want %v", got, tc.want)
			}
		})
	}
}
