package adapters

import (
	"encoding/json"
	"errors"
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
			r := plugins.Record{ID: "plugin"}
			if err := json.Unmarshal([]byte(`{"ether":{"contributes":{"source":{"limits":{"`+name+`":1}}}}}`), &r.Manifest); err != nil {
				t.Fatal(err)
			}
			if parseLimits(r.Manifest) == (sourceLimits{}) {
				t.Fatal("bad limits fixture")
			}
			ctx := core.WithKeptBackground(core.WithIndexerPurpose(t.Context(), core.IndexerPurposeKeep))
			if err := s.spendSearch(ctx, r); err != nil {
				t.Fatal(err)
			}
			if err := s.spendSearch(ctx, r); !errors.Is(err, core.ErrBudgetExhausted) {
				t.Fatal("Keep limit", err)
			}
			play := core.WithExplicitPlay(t.Context())
			if err := s.spendSearch(play, r); err != nil {
				t.Fatal("Keep consumed Play allowance", err)
			}
			if err := s.spendSearch(play, r); !errors.Is(err, core.ErrBudgetExhausted) {
				t.Fatal("Play limit", err)
			}
		})
	}
}
