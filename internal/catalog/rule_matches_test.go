package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

// Reading a rule condition for many titles at once gives each title the answer
// it gets by itself, and a catalogue write is seen by the next check.
func TestRuleConditionsAnswerTheSameForManyTitlesAsForOne(t *testing.T) {
	rule := func(action, field, op, value string) core.LibraryExclusion {
		return core.LibraryExclusion{Name: field, Action: action, MediaType: "mixed", Match: "all",
			Rules: []core.CollectionRule{{Field: field, Op: op, Value: json.RawMessage(value)}}}
	}
	for name, p := range map[string]struct {
		fallback string
		rules    []core.LibraryExclusion
	}{
		"hide tagged":         {"show", []core.LibraryExclusion{rule("hide", core.RuleFieldTag, "is", `"secret"`)}},
		"hide untagged":       {"show", []core.LibraryExclusion{rule("hide", core.RuleFieldTag, "isNot", `"secret"`)}},
		"hide by rating":      {"show", []core.LibraryExclusion{rule("hide", "browse:minRating", "is", `8`)}},
		"show only the rated": {"hide", []core.LibraryExclusion{rule("show", "browse:minRating", "is", `8`)}},
		"show but the rated":  {"hide", []core.LibraryExclusion{rule("show", "browse:minRating", "isNot", `8`)}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			c, err := New(store.OpenTest(t), nil, config.Catalog{TMDBDisabled: true}, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(c.Close)
			released := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
			var titles []core.Title
			var tagged []core.RatingKey
			for id := int64(1); id <= 40; id++ {
				title := core.Title{Key: core.MovieKey(id), Type: core.TypeMovie, IDs: core.IDs{TMDB: id},
					Title: fmt.Sprintf("Film %d", id), Rating: float64(id % 10), Released: released, Year: 2000, PosterPath: "/poster.jpg"}
				if id%2 == 0 {
					title.Key, title.Type = core.ShowKey(id), core.TypeShow
				}
				titles = append(titles, title)
				if id%3 == 0 {
					tagged = append(tagged, title.Key)
				}
			}
			if err := c.UpsertDetailedTitles(ctx, titles); err != nil {
				t.Fatal(err)
			}
			if _, err := c.BulkTags(ctx, tagged, []string{"secret"}, nil); err != nil {
				t.Fatal(err)
			}
			filter, err := c.compileLibraryRules(ctx, p.rules, p.fallback)
			if err != nil {
				t.Fatal(err)
			}
			// One title the catalogue does not hold.
			titles = append(titles, core.Title{Key: core.MovieKey(999), Type: core.TypeMovie})
			alone := make([]bool, len(titles))
			for i := range titles {
				alone[i] = filter.Hidden(ctx, &titles[i])
			}
			for _, request := range []struct {
				name string
				ctx  context.Context
			}{{"a request", reqmemo.With(ctx)}, {"work without one", ctx}} {
				qctx, stats := store.WithQueryStats(request.ctx)
				many := c.judgeTogether(qctx, titles)
				hidden := 0
				for i := range titles {
					got := filter.Hidden(many, &titles[i])
					if got != alone[i] {
						t.Errorf("%s: %v hidden %t, by itself %t", request.name, titles[i].Key, got, alone[i])
					}
					if got {
						hidden++
					}
				}
				if hidden == 0 || hidden == len(titles) {
					t.Fatalf("%s: the rule hides %d of %d", request.name, hidden, len(titles))
				}
				if n := stats.Queries(); n > 2 {
					t.Errorf("%s: %d reads for %d titles", request.name, n, len(titles))
				}
			}
		})
	}

	t.Run("a write during the request", func(t *testing.T) {
		ctx := t.Context()
		c, err := New(store.OpenTest(t), nil, config.Catalog{TMDBDisabled: true}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(c.Close)
		title := core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, IDs: core.IDs{TMDB: 1}, Title: "Film"}
		if err := c.UpsertDetailedTitles(ctx, []core.Title{title}); err != nil {
			t.Fatal(err)
		}
		filter, err := c.compileLibraryRules(ctx, []core.LibraryExclusion{rule("hide", core.RuleFieldTag, "is", `"secret"`)}, "show")
		if err != nil {
			t.Fatal(err)
		}
		request := c.judgeTogether(reqmemo.With(ctx), []core.Title{title})
		if filter.Hidden(request, &title) {
			t.Fatal("hidden before it was tagged")
		}
		if _, err := c.BulkTags(ctx, []core.RatingKey{title.Key}, []string{"secret"}, nil); err != nil {
			t.Fatal(err)
		}
		if !filter.Hidden(request, &title) {
			t.Fatal("the tag was not seen")
		}
	})
}
