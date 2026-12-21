package collections_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/core"
)

var homeQualityIDs = []string{
	"home-trending-films", "home-trending-series",
	"home-popular-films", "home-popular-series",
	"home-new-films", "home-new-series",
	"home-best-films-12m", "home-best-series-12m",
	"home-acclaimed-films", "home-acclaimed-series",
	"home-netflix-films", "home-netflix-series",
	"home-hbo-max-films", "home-hbo-max-series",
	"home-most-popular-films",
	"home-trakt-trending-films", "home-trakt-trending-series",
}

func homeTemplate(t *testing.T, id string) core.CollectionTemplate {
	t.Helper()
	for _, tpl := range collections.Templates() {
		if tpl.ID == id {
			return tpl
		}
	}
	t.Fatalf("no template %q", id)
	return core.CollectionTemplate{}
}

func ruleFloor(sp core.CollectionSpec, field string) float64 {
	for _, r := range sp.Rules {
		if r.Field != field || r.Op != "gte" {
			continue
		}
		var n float64
		if json.Unmarshal(r.Value, &n) == nil {
			return n
		}
	}
	return 0
}

func TestHomeQualityBundleListsItsTemplates(t *testing.T) {
	b, ok := collections.LookupTemplateBundle("home-quality")
	if !ok {
		t.Fatal("no home-quality bundle")
	}
	if b.Name != "Home: quality lists" || b.Description == "" || b.Category == "" {
		t.Fatalf("bundle metadata: %+v", b)
	}
	if !slices.Equal(b.TemplateIDs, homeQualityIDs) {
		t.Fatalf("bundle templates:\n got %v\nwant %v", b.TemplateIDs, homeQualityIDs)
	}
}

func TestHomeQualityTemplatesAreSingleKindFlooredAndDeep(t *testing.T) {
	for _, id := range homeQualityIDs {
		tpl := homeTemplate(t, id)
		sp := tpl.Spec
		if err := collections.Validate(&sp); err != nil {
			t.Errorf("%s: invalid: %v", id, err)
		}
		if sp.MediaType != collections.MediaMovie && sp.MediaType != collections.MediaShow {
			t.Errorf("%s: media %q is not single-kind", id, sp.MediaType)
		}
		for _, src := range sp.Sources {
			if src.MediaType != "" && src.MediaType != sp.MediaType {
				t.Errorf("%s: source %s typed %q in a %q list", id, src.Kind, src.MediaType, sp.MediaType)
			}
		}
		if sp.Match != collections.MatchAll {
			t.Errorf("%s: match %q, floors need all", id, sp.Match)
		}
		if ruleFloor(sp, "rating") <= 0 || ruleFloor(sp, "votes") <= 0 {
			t.Errorf("%s: missing rating or votes floor: %+v", id, sp.Rules)
		}
		if sp.Limit < 60 {
			t.Errorf("%s: pool %d is shallower than 60", id, sp.Limit)
		}
		if sp.Rotate != nil {
			t.Errorf("%s: rotation hides part of the pool from a hide-watched row", id)
		}
		if sp.MediaType == collections.MediaShow {
			var excludes []string
			for _, r := range sp.Exclude {
				var gs []string
				if r.Field == "genre" && json.Unmarshal(r.Value, &gs) == nil {
					excludes = append(excludes, gs...)
				}
			}
			for _, g := range []string{"Talk", "News", "Reality", "Soap"} {
				if !slices.Contains(excludes, g) {
					t.Errorf("%s: series list does not exclude %s", id, g)
				}
			}
		}
	}
	// The floors and pools the constants set.
	for id, want := range map[string][2]float64{
		"home-popular-films": {6.5, 500}, "home-popular-series": {6.5, 300},
		"home-new-films": {6.3, 150}, "home-new-series": {6.8, 80},
		"home-best-films-12m": {7.2, 400}, "home-best-series-12m": {7.6, 200},
		"home-acclaimed-films": {7.8, 3000}, "home-acclaimed-series": {7.8, 1000},
		"home-netflix-films": {6.5, 300}, "home-netflix-series": {6.5, 300},
		"home-hbo-max-films": {6.5, 300}, "home-hbo-max-series": {6.5, 300},
		"home-most-popular-films": {6.5, 1000},
	} {
		sp := homeTemplate(t, id).Spec
		if got := [2]float64{ruleFloor(sp, "rating"), ruleFloor(sp, "votes")}; got != want {
			t.Errorf("%s: floor %v, want %v", id, got, want)
		}
	}
	for id, want := range map[string]int{
		"home-popular-films": 200, "home-popular-series": 200, "home-best-films-12m": 100, "home-best-series-12m": 100,
		"home-acclaimed-films": 300, "home-acclaimed-series": 300, "home-netflix-films": 200, "home-netflix-series": 200,
		"home-hbo-max-films": 200, "home-hbo-max-series": 200, "home-most-popular-films": 300, "home-trending-films": 60,
		"home-trending-series": 60,
	} {
		if got := homeTemplate(t, id).Spec.Limit; got != want {
			t.Errorf("%s: pool %d, want %d", id, got, want)
		}
	}
}

// Bundles skip a template whose name matches an existing collection, so a
// Home list named like a stock template would be skipped on a server that
// already applied Core Defaults.
func TestHomeQualityBundleCreatesEveryListAfterCoreDefaults(t *testing.T) {
	templates := collections.Templates()
	defaults, ok := collections.LookupTemplateBundle("core-defaults")
	if !ok {
		t.Fatal("no core-defaults bundle")
	}
	var existing []core.CollectionSpec
	for _, tpl := range templates {
		if slices.Contains(defaults.TemplateIDs, tpl.ID) {
			sp := tpl.Spec
			sp.ID = "c-" + tpl.ID
			existing = append(existing, sp)
		}
	}
	preview, err := collections.PreviewTemplateBundle(templates, existing, "home-quality")
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range preview.Items {
		if it.Action != "create" {
			t.Errorf("%s (%q) skipped as existing %q", it.TemplateID, it.Name, it.ExistingName)
		}
	}
}

func TestHomeQualityNamesAreUnique(t *testing.T) {
	seen := map[string]string{}
	for _, tpl := range collections.Templates() {
		if !slices.Contains(homeQualityIDs, tpl.ID) {
			for _, n := range []string{tpl.Name, tpl.Spec.Name} {
				seen[strings.ToLower(n)] = tpl.ID
			}
		}
	}
	for _, id := range homeQualityIDs {
		tpl := homeTemplate(t, id)
		if other, ok := seen[strings.ToLower(tpl.Name)]; ok {
			t.Errorf("%s: name %q is also template %s", id, tpl.Name, other)
		}
	}
}

func previewHome(t *testing.T, e *env, id string) []core.Title {
	t.Helper()
	sp := homeTemplate(t, id).Spec
	p, err := e.svc.Preview(e.ctx, sp, 100)
	if err != nil {
		t.Fatalf("%s: preview: %v", id, err)
	}
	for _, it := range p.Items {
		want := core.TypeMovie
		if sp.MediaType == collections.MediaShow {
			want = core.TypeShow
		}
		if it.Type != want {
			t.Errorf("%s: %q is a %s in a %s list", id, it.Title, it.Type, want)
		}
	}
	return p.Items
}

func names(items []core.Title) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, it.Title)
	}
	return out
}

// The fixture holds obscure titles (few votes), talk shows, old titles and
// both kinds; each Home list keeps only what its floor and window allow.
func TestHomeQualityTemplatesFilterObscureAndMixedCandidates(t *testing.T) {
	e := newEnv(t)
	cases := []struct {
		id        string
		want, not []string
	}{
		{"home-trending-films", []string{"Brand New Film", "Dream Heist"}, []string{"Tiny Premiere", "Chemistry Teacher"}},
		{"home-trending-series", []string{"Chemistry Teacher", "Breakout Drama"}, []string{"Fresh Series", "Late Night Talk", "Dream Heist"}},
		{"home-popular-films", []string{"Dream Heist", "Prestige Premiere"}, []string{"Tiny Premiere", "Brand New Film", "Chemistry Teacher"}},
		{"home-popular-series", []string{"Chemistry Teacher", "Breakout Drama"}, []string{"Fresh Series", "Late Night Talk"}},
		{"home-new-films", []string{"Brand New Film", "Prestige Premiere"}, []string{"Tiny Premiere", "Dream Heist", "Future Blockbuster"}},
		{"home-new-series", []string{"Breakout Drama"}, []string{"Fresh Series", "Chemistry Teacher"}},
		{"home-best-films-12m", []string{"Prestige Premiere"}, []string{"Brand New Film", "Tiny Premiere", "Dream Heist"}},
		{"home-best-series-12m", []string{"Breakout Drama"}, []string{"Fresh Series", "Chemistry Teacher"}},
		{"home-acclaimed-films", []string{"Dream Heist", "Prison Hope"}, []string{"Prestige Premiere", "Laugh Riot"}},
		{"home-acclaimed-series", []string{"Chemistry Teacher", "Meltdown"}, []string{"Breakout Drama", "Seoul Romance"}},
		{"home-netflix-films", []string{"Joined From TMDB"}, []string{"Chemistry Teacher", "Indie Darling"}},
		{"home-netflix-series", []string{"Chemistry Teacher"}, []string{"Late Night Talk", "Joined From TMDB"}},
		{"home-hbo-max-films", []string{"Prestige Premiere"}, []string{"Office Life", "Joined From TMDB"}},
		{"home-hbo-max-series", []string{"Office Life", "Space Show"}, []string{"Chemistry Teacher", "Prestige Premiere"}},
		{"home-most-popular-films", []string{"Dream Heist", "Prison Hope"}, []string{"Prestige Premiere", "Tiny Premiere", "Brand New Film"}},
		{"home-trakt-trending-films", []string{"Space Saga"}, []string{"Chemistry Teacher"}},
		{"home-trakt-trending-series", []string{"Chemistry Teacher"}, []string{"Space Saga"}},
	}
	for _, c := range cases {
		got := names(previewHome(t, e, c.id))
		for _, w := range c.want {
			if !slices.Contains(got, w) {
				t.Errorf("%s: missing %q in %v", c.id, w, got)
			}
		}
		for _, n := range c.not {
			if slices.Contains(got, n) {
				t.Errorf("%s: %q should be filtered out: %v", c.id, n, got)
			}
		}
	}
}

func TestHomeQualityRankedListsKeepTheirOrder(t *testing.T) {
	e := newEnv(t)
	best := previewHome(t, e, "home-acclaimed-films")
	for i := 1; i < len(best); i++ {
		if best[i].Popularity > best[i-1].Popularity {
			t.Fatalf("acclaimed films should be most popular first: %v", names(best))
		}
	}
	top := previewHome(t, e, "home-best-films-12m")
	for i := 1; i < len(top); i++ {
		if top[i].Rating > top[i-1].Rating {
			t.Fatalf("best films of the year should be best rated first: %v", names(top))
		}
	}
}
