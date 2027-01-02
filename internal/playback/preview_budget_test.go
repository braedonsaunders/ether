package playback

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestPreviewAllowance(t *testing.T) {
	for _, tc := range []struct {
		name    string
		watched time.Duration
		mark    time.Duration
		mib     int64
	}{
		{"not yet", 2*time.Minute - 1, 70, 0},
		{"first round", 2 * time.Minute, 70, 32},
		{"five minute mark", 5*time.Minute - 1, 65, 0},
		{"second round", 5 * time.Minute, 65, 32},
		{"last round", 6*time.Minute - 1, 61, 32},
		{"another minute", 6 * time.Minute, 61, 44},
		{"two further minutes", 7 * time.Minute, 61, 56},
		{"held only", time.Hour, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, s, _ := previewTestPlay(time.Unix(10000, 0))
			s.viewing.watched = tc.watched
			mark := tc.mark * time.Minute
			if tc.name == "held only" {
				mark = 10 * time.Second
			}
			ctx, err := m.PreviewBudget(t.Context(), previewTestInput, mark)
			if tc.mib == 0 {
				if !errors.Is(err, core.ErrBudgetExhausted) {
					t.Fatalf("should wait, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			spend := func(n int64, want error) {
				t.Helper()
				if err := core.SpendBackground(ctx, "bytes", "one", n); !errors.Is(err, want) {
					t.Fatalf("charge %d: %v, want %v", n, err, want)
				}
			}
			spend((tc.mib<<20)+1, core.ErrBudgetExhausted)
			spend(tc.mib<<20, nil)
			spend(1, core.ErrBudgetExhausted)
		})
	}
}

func TestPreviewAllowanceFollowsPlay(t *testing.T) {
	now := time.Unix(10000, 0)
	m, s, _ := previewTestPlay(now)
	s.viewing.watched = 2 * time.Minute
	grant := func(input string) context.Context {
		ctx, err := m.PreviewBudget(t.Context(), input, 70*time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		return ctx
	}
	spend := func(ctx context.Context, n int64, want error) {
		t.Helper()
		if err := core.SpendBackground(ctx, "bytes", "one", n); !errors.Is(err, want) {
			t.Fatalf("charge %d: %v, want %v", n, err, want)
		}
	}
	ctx := grant(previewTestInput)
	spend(ctx, 31<<20, nil)
	s.viewerState = "paused"
	spend(ctx, 1, core.ErrNotAvailable)
	s.viewerState = "playing"
	s.cur = &generation{sess: s, info: s.cur.info, src: s.cur.src}
	m.tokens["play/two"] = s.cur
	spend(ctx, 1, core.ErrNotAvailable)
	next := grant("/src/play/two")
	spend(next, 2<<20, core.ErrBudgetExhausted)
	spend(next, 1<<20, nil)
	spend(next, 1, core.ErrBudgetExhausted)
}
