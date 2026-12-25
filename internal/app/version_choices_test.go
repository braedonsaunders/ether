package app

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/selfservice"
)

func TestViewerListsAndClearsVersionChoices(t *testing.T) {
	ctx := context.Background()
	a := setupTestAppOwner(t)
	local, err := identity.NewLocal(a.db)
	if err != nil {
		t.Fatal(err)
	}
	viewer, err := local.CreateViewer(ctx, "alice", "password-1234")
	if err != nil {
		t.Fatal(err)
	}
	other, err := local.CreateViewer(ctx, "bob", "password-1234")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	pick := func(user int64, title *core.Title, name string) {
		t.Helper()
		if err := a.resolver.RecordViewerChoice(ctx, user, title, "", core.Release{ID: name, Name: name}, nil); err != nil {
			t.Fatal(err)
		}
	}
	movie := &core.Title{Key: core.MovieKey(11), Type: core.TypeMovie, Title: "Dune"}
	episode := &core.Title{Key: core.EpisodeKey(22, 1, 2), Type: core.TypeEpisode, ShowKey: core.ShowKey(22)}
	next := &core.Title{Key: core.EpisodeKey(22, 1, 3), Type: core.TypeEpisode, ShowKey: core.ShowKey(22)}
	pick(viewer, movie, "Dune.2021.2160p.WEB-DL.H265-X")
	pick(viewer, episode, "Show.S01E02.1080p.WEB-DL.H264-X")
	pick(viewer, next, "Show.S01E03.1080p.WEB-DL.H264-X")
	pick(other, movie, "Dune.2021.1080p.WEB-DL.H264-X")

	portal := selfServicePortal{a}
	read := func(v any, err error) []versionChoice {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		list, ok := v.(map[string]any)["versionChoices"].([]versionChoice)
		if !ok {
			t.Fatalf("no version choices in %v", v)
		}
		return list
	}
	ids := map[string]string{}
	for _, entry := range read(portal.Settings(ctx, viewer)) {
		ids[entry.Kind] = entry.ID
		if entry.Label == "" {
			t.Fatalf("no label: %+v", entry)
		}
	}
	if len(ids) != 2 || ids["movie"] == "" || ids["show"] == "" {
		t.Fatalf("want one movie and one show, got %v", ids)
	}
	automatic := func(id string) map[string]json.RawMessage {
		raw, _ := json.Marshal([]string{id})
		return map[string]json.RawMessage{"useAutomatic": raw}
	}
	// The show's entry clears its episodes too.
	left := read(portal.SaveSettings(ctx, viewer, automatic(ids["show"])))
	if len(left) != 1 || left[0].Kind != "movie" {
		t.Fatalf("after clearing the show: %+v", left)
	}
	if left := a.resolver.ViewerChoices(viewer); len(left) != 1 {
		t.Fatalf("episode picks stayed: %+v", left)
	}
	if left := read(portal.SaveSettings(ctx, viewer, automatic(ids["movie"]))); len(left) != 0 {
		t.Fatalf("after clearing the movie: %+v", left)
	}
	if len(a.resolver.ViewerChoices(other)) != 1 {
		t.Fatal("another viewer's choice was cleared")
	}

	// The owner's lock covers it.
	lock := map[string]json.RawMessage{"locks": json.RawMessage(`{"` + selfservice.KeyQuality + `":true}`)}
	if _, err := portal.SaveOwnerSettings(ctx, other, lock); err != nil {
		t.Fatal(err)
	}
	if _, err := portal.SaveSettings(ctx, other, automatic(ids["movie"])); err == nil {
		t.Fatal("a locked viewer cleared a choice")
	}
	if len(a.resolver.ViewerChoices(other)) != 1 {
		t.Fatal("a refused change cleared a choice")
	}

	// The owner still chooses the quality of a locked viewer.
	owned, err := portal.SaveOwnerSettings(ctx, other, map[string]json.RawMessage{"preferredQuality": json.RawMessage(`"720p"`)})
	if err != nil {
		t.Fatal(err)
	}
	ownSettings := func(v any) map[string]any {
		return v.(map[string]any)["own"].(map[string]any)["settings"].(map[string]any)
	}
	if ownSettings(owned)["preferredQuality"] != "720p" {
		t.Fatalf("owner quality = %v", owned)
	}
	if rules, err := a.trackprefs.GetRules(ctx, other); err != nil || rules.PreferredSourceHeight() != 720 {
		t.Fatalf("stored rules = %+v, %v", rules, err)
	}
	if _, err := portal.SaveSettings(ctx, other, map[string]json.RawMessage{"preferredQuality": json.RawMessage(`"2160p"`)}); err == nil {
		t.Fatal("a locked viewer changed the owner's quality")
	}
	if _, err := portal.SaveOwnerSettings(ctx, other, map[string]json.RawMessage{"preferredQuality": json.RawMessage(`"9000p"`)}); err == nil {
		t.Fatal("an unknown quality was saved")
	}
	// So does the rest of what the viewer chose for themselves.
	lockAll := map[string]json.RawMessage{"locks": json.RawMessage(`{"home":true,"catalogue":true}`)}
	if _, err := portal.SaveOwnerSettings(ctx, other, lockAll); err != nil {
		t.Fatal(err)
	}
	owned, err = portal.SaveOwnerSettings(ctx, other, map[string]json.RawMessage{
		"hiddenRows":     json.RawMessage(`["trending"]`),
		"catalogueHides": json.RawMessage(`[{"mediaType":"mixed","match":"all","rules":[{"field":"genre","op":"in","value":["Horror"]}]}]`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if rows, _ := ownSettings(owned)["hiddenRows"].([]string); len(rows) != 1 || rows[0] != "trending" {
		t.Fatalf("hidden rows = %v", ownSettings(owned)["hiddenRows"])
	}
	if hides, _ := ownSettings(owned)["catalogueHides"].([]core.LibraryExclusion); len(hides) != 1 || hides[0].Action != "hide" {
		t.Fatalf("hide rules = %v", ownSettings(owned)["catalogueHides"])
	}
	if locks := owned.(map[string]any)["locks"].(map[string]bool); !locks["home"] || !locks["catalogue"] || !locks["quality"] {
		t.Fatalf("the owner's change dropped a lock: %v", locks)
	}
	// Settings with their own console controls are not taken here.
	if _, err := portal.SaveOwnerSettings(ctx, other, map[string]json.RawMessage{"maxContentRating": json.RawMessage(`"PG"`)}); err == nil {
		t.Fatal("the owner route took a viewer-only field")
	}
}
