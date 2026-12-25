package catalog

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func viewerGenreRule(action, mediaType, genre string) core.LibraryExclusion {
	return core.LibraryExclusion{
		Action: action, MediaType: mediaType, Match: "all",
		Rules: []core.CollectionRule{{Field: "genre", Op: "in", Value: json.RawMessage(`["` + genre + `"]`)}},
	}
}

func TestViewerHidesOnlyHideMore(t *testing.T) {
	ctx := context.Background()
	// The owner shows dramas and hides every other movie.
	pol := LibraryPolicies{MovieRules: []core.LibraryExclusion{viewerGenreRule("show", "movie", "Drama")}, MovieDefault: "hide"}
	hides := []core.LibraryExclusion{viewerGenreRule("hide", "mixed", "Drama")}
	f, err := compileViewerRulesDocument(ViewerRules{Mode: "inherit"}, pol, hides...)
	if err != nil {
		t.Fatal(err)
	}
	drama := &core.Title{Type: core.TypeMovie, Genres: []string{"Drama"}}
	comedy := &core.Title{Type: core.TypeMovie, Genres: []string{"Comedy"}}
	if !f.Hidden(ctx, drama) {
		t.Fatal("a viewer's own hide rule must hide a title the owner shows")
	}
	if !f.Hidden(ctx, comedy) {
		t.Fatal("a viewer's own rules must never show a title the owner hides")
	}
	// The same holds for an owner's custom set.
	custom := ViewerRules{Mode: "custom", Exclusions: []core.LibraryExclusion{viewerGenreRule("show", "movie", "Drama")}, VisibilityDefault: "hide"}
	if f, err = compileViewerRulesDocument(custom, LibraryPolicies{}, hides...); err != nil {
		t.Fatal(err)
	}
	if !f.Hidden(ctx, drama) || !f.Hidden(ctx, comedy) {
		t.Fatal("custom rules: viewer hides must apply on top")
	}
}

func TestViewerHidesNeverCrowdOutOwnerRules(t *testing.T) {
	owner := make([]core.LibraryExclusion, maxPolicyRules-1)
	for i := range owner {
		owner[i] = viewerGenreRule("hide", "movie", "Owner")
	}
	hides := []core.LibraryExclusion{viewerGenreRule("hide", "movie", "A"), viewerGenreRule("hide", "movie", "B")}
	if got := hidesFor(hides, "movie", len(owner)); len(got) != 1 {
		t.Fatalf("hides = %d, want only the room left", len(got))
	}
	if _, err := compileViewerRulesDocument(ViewerRules{Mode: "inherit"}, LibraryPolicies{MovieRules: owner}, hides...); err != nil {
		t.Fatalf("viewer hides broke the owner's rules: %v", err)
	}
}

func TestValidateViewerHides(t *testing.T) {
	if err := ValidateViewerHides([]core.LibraryExclusion{viewerGenreRule("show", "movie", "Drama")}); err == nil {
		t.Fatal("a viewer rule must not show titles")
	}
	scoped := viewerGenreRule("hide", "movie", "Drama")
	scoped.Scope = core.VisibilityLibrary
	if err := ValidateViewerHides([]core.LibraryExclusion{scoped}); err == nil {
		t.Fatal("a viewer rule must not be library-only")
	}
	many := make([]core.LibraryExclusion, 21)
	for i := range many {
		many[i] = viewerGenreRule("hide", "movie", "Drama")
	}
	if err := ValidateViewerHides(many); err == nil {
		t.Fatal("at most 20 viewer rules")
	}
	if err := ValidateViewerHides([]core.LibraryExclusion{viewerGenreRule("hide", "mixed", "Horror")}); err != nil {
		t.Fatal(err)
	}
}
