package livetv

import (
	"fmt"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestTidyTuneNumberOrder(t *testing.T) {
	ctx := core.WithLiveApp(t.Context(), "plex")
	s := testService(t, Options{})
	for _, source := range []string{"a", "z"} {
		if _, err := s.ImportSource(ctx, Source{ID: source, Name: source, Playlist: m3uFixture("k=UK| Green HD")}); err != nil {
			t.Fatal(err)
		}
		id := "first"
		if source == "a" {
			id = "last"
		}
		if _, err := s.SaveChannel(ctx, Channel{ID: id, SourceID: source, Name: id, Number: "975", Kind: "iptv", Enabled: true, StreamURL: "https://example.invalid/" + id}); err != nil {
			t.Fatal(err)
		}
	}
	for _, on := range []bool{false, true} {
		if on {
			applyGroupRule(t, s, tidyRequest{Action: "clean", All: true})
		}
		detail, err := s.AllowedChannel(ctx, ownerUser(), "975")
		if err != nil || detail.ID != "last" {
			t.Fatal(detail.ID, err)
		}
		tuned, err := s.lookupAllowedChannel(ctx, ownerUser(), "975", true)
		if err != nil || tuned.ID != detail.ID {
			t.Fatalf("on=%v metadata=%s tune=%s err=%v", on, detail.ID, tuned.ID, err)
		}
	}
}

func TestTidyCollisionReview(t *testing.T) {
	ctx := t.Context()
	s := testService(t, Options{})
	if _, err := s.ImportSource(ctx, Source{ID: "bay", Name: "Bay", Playlist: m3uFixture("a=UK| Willow HD", "b=US| Willow HD")}); err != nil {
		t.Fatal(err)
	}
	rows, err := s.Channels(ctx)
	if err != nil || len(rows) != 2 {
		t.Fatal(err)
	}
	if err := s.SaveOwnerGroups(ctx, []OwnerGroup{{ID: "north", Name: "North", Channels: []string{rows[0].ID}}, {ID: "south", Name: "South", Channels: []string{rows[1].ID}}}); err != nil {
		t.Fatal(err)
	}
	north := tidyRequest{Action: "clean", Groups: []tidyGroup{{OwnerGroupID: "north"}}}
	applyGroupRule(t, s, north)
	south := tidyRequest{Action: "clean", Groups: []tidyGroup{{OwnerGroupID: "south"}}}
	p := tidyCall(t, s, "preview", south, 200)
	if p.Total != 1 || p.Changed != 1 || len(p.Rows) != 1 || p.Rows[0].NextName != rows[0].Name {
		t.Errorf("missing side effect: %+v", p)
	}
	if got := applyGroupRule(t, s, south); got.Changed != 1 {
		t.Errorf("wrong count: %d", got.Changed)
	}
	south.Restore = true
	if p := tidyCall(t, s, "preview", south, 200); p.Total != 1 || p.Changed != 1 {
		t.Errorf("restore: %+v", p)
	}
}

func TestTidyExclusionLifetime(t *testing.T) {
	ctx := t.Context()
	s := testService(t, Options{})
	if _, err := s.ImportSource(ctx, Source{ID: "bay", Name: "Bay", Playlist: m3uFixture("a=UK| Willow HD", "b=US| Oak HD")}); err != nil {
		t.Fatal(err)
	}
	rows, err := s.Channels(ctx)
	if err != nil || len(rows) != 2 {
		t.Fatal(err)
	}
	a := rows[0]
	if err := s.SaveOwnerGroups(ctx, []OwnerGroup{{ID: "north", Name: "North", Channels: []string{a.ID}}}); err != nil {
		t.Fatal(err)
	}
	north := tidyRequest{Action: "clean", Groups: []tidyGroup{{OwnerGroupID: "north"}}}
	applyGroupRule(t, s, north)
	applyGroupRule(t, s, tidyRequest{Action: "clean", All: true, Exclude: []string{a.ID}})
	if c, err := s.DisplayChannel(ctx, a.ID); err != nil || !tidyFlags(c).KeepOriginal {
		t.Fatal("lost previous rule", err)
	}
	north.Restore = true
	applyGroupRule(t, s, north)
	if c, err := s.DisplayChannel(ctx, a.ID); err != nil || c.Name != a.Name {
		t.Errorf("unchecked row enrolled: %q %v", c.Name, err)
	}
}

func TestTidyReleaseOwnerName(t *testing.T) {
	ctx := t.Context()
	s := testService(t, Options{})
	load := func(name string) {
		if _, err := s.ImportSource(ctx, Source{ID: "bay", Name: "Bay", Playlist: m3uFixture("a=" + name)}); err != nil {
			t.Fatal(err)
		}
	}
	load("Willow")
	rows, err := s.Channels(ctx)
	if err != nil || len(rows) != 1 {
		t.Fatal(err)
	}
	for _, name := range []string{"My station", "Willow"} {
		var saved Channel
		if code := ownerJSON(t, s, "PATCH", "/channels/"+rows[0].ID, fmt.Sprintf(`{"name":%q}`, name), &saved); code != 200 {
			t.Fatal(code)
		}
	}
	load("Aspen")
	if c, err := s.Channel(ctx, rows[0].ID); err != nil || c.Name != "Aspen" {
		t.Fatal(c.Name, err)
	}
}
