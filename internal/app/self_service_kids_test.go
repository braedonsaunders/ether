package app

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/safety"
)

// A Kids account may hide more titles and libraries for itself, but never
// undoes what the owner or a parent blocked.
func TestKidHidesMoreButNeverUndoesABlock(t *testing.T) {
	ctx := context.Background()
	a := setupTestAppOwner(t)
	local, err := identity.NewLocal(a.db)
	if err != nil {
		t.Fatal(err)
	}
	kid, err := local.CreateViewer(ctx, "kid", "password-1234")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.safety.Put(ctx, kid, safety.Policy{KidProfile: true}); err != nil {
		t.Fatal(err)
	}
	movie := func(id int64, name string) *core.Title {
		title := core.Title{Key: core.MovieKey(id), Type: core.TypeMovie, Title: name, Year: 2001, Released: time.Unix(1, 0), Genres: []string{"Family"}, ContentRating: "G"}
		if err := a.catalog.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
		return &title
	}
	blocked, disliked, liked := movie(501, "Zebra Blocked"), movie(502, "Zebra Disliked"), movie(503, "Zebra Liked")
	rule := func(title *core.Title) core.LibraryExclusion {
		value, _ := json.Marshal([]string{title.Key.String()})
		return core.LibraryExclusion{Action: "hide", MediaType: "mixed", Match: "all", Rules: []core.CollectionRule{{Field: "title", Op: "in", Value: value, Labels: []string{title.Title}}}}
	}
	if err := a.catalog.PutViewerRules(ctx, kid, catalog.ViewerRules{Mode: "custom", Exclusions: []core.LibraryExclusion{rule(blocked)}}); err != nil {
		t.Fatal(err)
	}
	portal := selfServicePortal{a}
	sees := func(title *core.Title) bool {
		t.Helper()
		u, err := a.users.ActiveUser(ctx, kid)
		if err != nil || u == nil {
			t.Fatalf("kid: %v %v", u, err)
		}
		return a.safety.Allowed(u, title)
	}
	save := func(rules ...core.LibraryExclusion) {
		t.Helper()
		if rules == nil {
			rules = []core.LibraryExclusion{}
		}
		raw, _ := json.Marshal(rules)
		if _, err := portal.SaveSettings(ctx, kid, map[string]json.RawMessage{"catalogueHides": raw}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(when string, wantDisliked bool) {
		t.Helper()
		if sees(blocked) || !sees(liked) || sees(disliked) != wantDisliked {
			t.Fatalf("%s: blocked=%v disliked=%v liked=%v", when, sees(blocked), sees(disliked), sees(liked))
		}
	}
	check("before", true)
	save(rule(disliked))
	check("after hiding one", false)
	save()
	check("after clearing their own rules", true)
	show := rule(blocked)
	show.Action = "show"
	raw, _ := json.Marshal([]core.LibraryExclusion{show})
	if _, err := portal.SaveSettings(ctx, kid, map[string]json.RawMessage{"catalogueHides": raw}); err != nil {
		t.Fatal(err)
	}
	// Whatever action is sent, a viewer's own rule is stored as a hide.
	check("after trying to show it", true)
	save()

	// The title search is the kid's own: it does not name the blocked movie.
	found, err := portal.SearchTitles(ctx, kid, "Zebra")
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, title := range found.(map[string]any)["titles"].([]selfServiceTitle) {
		names[title.Title] = true
	}
	if names["Zebra Blocked"] || !names["Zebra Liked"] || !names["Zebra Disliked"] {
		t.Fatalf("title search = %v", names)
	}

	// Hiding and ordering libraries is theirs; limits are not.
	if _, err := portal.SaveSettings(ctx, kid, map[string]json.RawMessage{"hiddenLibraries": json.RawMessage(`[]`), "libraryOrder": json.RawMessage(`[]`)}); err != nil {
		t.Fatal(err)
	}
	var locked admin.SelfServiceLocked
	for _, field := range []string{"maxContentRating", "bedtime", "blockedGenres", "liveTV"} {
		if _, err := portal.SaveSettings(ctx, kid, map[string]json.RawMessage{field: json.RawMessage(`null`)}); !errors.As(err, &locked) {
			t.Fatalf("a kid changed %s: %v", field, err)
		}
	}
	// The owner's lock still applies to what a kid may change.
	if _, err := portal.SaveOwnerSettings(ctx, kid, map[string]json.RawMessage{"locks": json.RawMessage(`{"catalogue":true}`)}); err != nil {
		t.Fatal(err)
	}
	if _, err := portal.SaveSettings(ctx, kid, map[string]json.RawMessage{"catalogueHides": json.RawMessage(`[]`)}); !errors.As(err, &locked) {
		t.Fatalf("a locked setting changed: %v", err)
	}
}
