package libraries

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func specialsRule() core.LibraryExclusion {
	return core.LibraryExclusion{Name: "Hide specials", Action: "hide", MediaType: "season", Match: "any", Rules: []core.CollectionRule{
		{Field: core.RuleFieldSeasonNumber, Op: "is", Value: json.RawMessage(`0`)},
		{Field: core.RuleFieldSeasonTitle, Op: "is", Value: json.RawMessage(`"Specials"`)},
	}}
}

// The TV Shows library pins every title rule to "show", but a season rule
// keeps its own media type so it is saved and served as a season rule.
func TestSetRulesKeepsSeasonRules(t *testing.T) {
	s, _ := openService(t)
	ctx := context.Background()
	reality := core.LibraryExclusion{Name: "No Reality TV", MediaType: "mixed", Match: "all", Rules: []core.CollectionRule{{Field: "genre", Op: "is", Value: json.RawMessage(`"Reality"`)}}}
	if err := s.SetRules(ctx, core.LibraryShows, []core.LibraryExclusion{reality, specialsRule()}, "show"); err != nil {
		t.Fatal(err)
	}
	shows, err := s.Get(ctx, core.LibraryShows)
	if err != nil {
		t.Fatal(err)
	}
	if len(shows.Rules) != 2 || shows.Rules[0].MediaType != "show" || shows.Rules[1].MediaType != core.RuleMediaSeason {
		t.Fatalf("saved rules = %+v", shows.Rules)
	}
	if err := s.SetRules(ctx, core.LibraryMovies, []core.LibraryExclusion{specialsRule()}, "show"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("season rule on Movies: err=%v, want ErrInvalid", err)
	}
}
