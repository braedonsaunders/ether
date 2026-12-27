package adapters

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins"
)

func TestKeepLeavesHintReservationForPlay(t *testing.T) {
	c := &searchCaller{}
	h := newSearchHints(c, &fakeClock{t: time.Unix(1_800_000_000, 0)}, "plugin")
	ctx := core.WithKeptBackground(core.WithIndexerPurpose(t.Context(), core.IndexerPurposeKeep))
	h.SearchCacheHints(ctx, "movie:1", searchCands, func(map[string][]string) {})
	if !h.SearchReady("movie:1") || len(c.calls()) != 0 {
		t.Fatal("Keep reserved playback hint")
	}
	h.askSearch(t, "movie:1")
	if len(c.calls()) != 1 {
		t.Fatal("playback hint suppressed")
	}
}
func TestKeepSearchAllowance(t *testing.T) {
	for _, name := range []string{"searchPerHour", "dailySearches", "searches"} {
		t.Run(name, func(t *testing.T) {
			s := NewStreamSources(nil)
			reserve := func(context.Context, string) error { return nil }
			clock := &fakeClock{t: time.Unix(1_800_000_000, 0)}
			s.now = clock.now
			r := plugins.Record{ID: "plugin"}
			if err := json.Unmarshal([]byte(`{"ether":{"contributes":{"source":{"limits":{"`+name+`":3}}}}}`), &r.Manifest); err != nil {
				t.Fatal(err)
			}
			keep := core.WithKeptBackground(core.WithIndexerPurpose(t.Context(), core.IndexerPurposeKeep))
			play := core.WithExplicitPlay(t.Context())
			for _, tc := range []struct {
				ctx     context.Context
				allowed bool
			}{{keep, true}, {keep, false}, {play, true}, {play, true}, {play, false}} {
				err := s.spendSearch(tc.ctx, r, reserve)
				if tc.allowed && err != nil || !tc.allowed && !errors.Is(err, core.ErrBudgetExhausted) {
					t.Fatalf("keep=%t allowed=%t err=%v", core.KeepWork(tc.ctx), tc.allowed, err)
				}
				clock.add(time.Minute)
			}
			clock.add(24 * time.Hour)
			for range 3 {
				if err := s.spendSearch(play, r, reserve); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.spendSearch(keep, r, reserve); !errors.Is(err, core.ErrBudgetExhausted) {
				t.Fatal("combined limit", err)
			}
		})
	}
}

// A list of titles leaves a fifth of what Keep may use of a plugin's day. Where that is
// nothing, it never asks.
func TestKeepListSearchesShare(t *testing.T) {
	for _, tc := range []struct{ daily, slow, list, keep int }{{20, 5, 8, 10}, {3, 0, 1, 1}, {1, 0, 0, 0}} {
		s := NewStreamSources(nil)
		clock := &fakeClock{t: time.Unix(1_800_000_000, 0)}
		s.now = clock.now
		r := plugins.Record{ID: "plugin"}
		if err := json.Unmarshal(fmt.Appendf(nil, `{"ether":{"contributes":{"source":{"limits":{"dailySearches":%d}}}}}`, tc.daily), &r.Manifest); err != nil {
			t.Fatal(err)
		}
		keep := core.WithKeptBackground(core.WithIndexerPurpose(t.Context(), core.IndexerPurposeKeep))
		n := 0
		for _, turn := range []struct {
			ctx  context.Context
			want int
		}{{core.WithSlowList(keep), tc.slow}, {core.WithListSearch(keep), tc.list}, {keep, tc.keep}} {
			var err error
			for ; n <= tc.daily; n++ {
				if err = s.spendSearch(turn.ctx, r, func(context.Context, string) error { return nil }); err != nil {
					break
				}
				clock.add(time.Minute)
			}
			var share *core.KeepShareError
			var never *core.KeepPolicyError
			if core.ListSearch(turn.ctx) && turn.want == 0 {
				if n != 0 || !errors.As(err, &never) || never.Kind != core.KeepCoverageSourceLimit {
					t.Errorf("%d a day: %d searches, %v", tc.daily, n, err)
				}
				continue
			}
			if n != turn.want || !errors.As(err, &share) {
				t.Errorf("%d a day: refused after %d, want %d: %v", tc.daily, n, turn.want, err)
			}
		}
	}
}

// When a plugin's hour or day is used up, whoever did it, a list of titles hears when there is
// room again, as if it was Keep's share. The rest of Keep hears what it did before.
func TestKeepListWaitsForRoom(t *testing.T) {
	for limits, wait := range map[string]time.Duration{`"dailySearches":3`: 24 * time.Hour, `"searchPerHour":3`: time.Hour} {
		s := NewStreamSources(nil)
		clock := &fakeClock{t: time.Unix(1_800_000_000, 0)}
		s.now = clock.now
		r := plugins.Record{ID: "plugin"}
		if err := json.Unmarshal(fmt.Appendf(nil, `{"ether":{"contributes":{"source":{"limits":{%s}}}}}`, limits), &r.Manifest); err != nil {
			t.Fatal(err)
		}
		sent := func(context.Context, string) error { return nil }
		for range 3 {
			if err := s.spendSearch(t.Context(), r, sent); err != nil {
				t.Fatal(err)
			}
		}
		keep := core.WithKeptBackground(core.WithIndexerPurpose(t.Context(), core.IndexerPurposeKeep))
		var share *core.KeepShareError
		if err := s.spendSearch(keep, r, sent); !errors.Is(err, core.ErrBudgetExhausted) || errors.As(err, &share) {
			t.Errorf("%s: Keep hears %v", limits, err)
		}
		if err := s.spendSearch(core.WithListSearch(keep), r, sent); !errors.As(err, &share) || !share.Until.Equal(clock.now().Add(wait+time.Second)) {
			t.Errorf("%s: a list hears %v, %+v", limits, err, share)
		}
	}
}

// A search with few requests has a quarter of a plugin's day, as far as the rest
// of Keep has not used it, and is told when there is room again. Where a quarter
// is nothing, it never asks.
func TestKeepFewSearchesShare(t *testing.T) {
	for _, tc := range []struct{ daily, few, keep int }{{12, 3, 3}, {3, 0, 1}} {
		s := NewStreamSources(nil)
		clock := &fakeClock{t: time.Unix(1_800_000_000, 0)}
		s.now = clock.now
		r := plugins.Record{ID: "plugin"}
		if err := json.Unmarshal(fmt.Appendf(nil, `{"ether":{"contributes":{"source":{"limits":{"dailySearches":%d}}}}}`, tc.daily), &r.Manifest); err != nil {
			t.Fatal(err)
		}
		keep := core.WithKeptBackground(core.WithIndexerPurpose(t.Context(), core.IndexerPurposeKeep))
		first := clock.now()
		for _, turn := range []struct {
			ctx  context.Context
			want int
		}{{core.WithFewRequests(keep), tc.few}, {keep, tc.keep}} {
			n := 0
			var err error
			for ; n <= tc.daily; n++ {
				if err = s.spendSearch(turn.ctx, r, func(context.Context, string) error { return nil }); err != nil {
					break
				}
				clock.add(time.Minute)
			}
			var share *core.KeepShareError
			var never *core.KeepPolicyError
			if turn.want == 0 {
				if n != 0 || !errors.As(err, &never) || never.Kind != core.KeepCoverageSourceLimit {
					t.Errorf("%d a day: %d searches, %v", tc.daily, n, err)
				}
				continue
			}
			if n != turn.want || !errors.As(err, &share) || !share.Until.Equal(first.Add(24*time.Hour+time.Second)) {
				t.Errorf("%d a day: %d searches, want %d: %v", tc.daily, n, turn.want, err)
			}
		}
	}
}
