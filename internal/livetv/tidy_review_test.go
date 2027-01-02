package livetv

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestTidyReviewedOverlap(t *testing.T) {
	ctx := t.Context()
	s := testService(t, Options{})
	if _, err := s.ImportSource(ctx, Source{ID: "bay", Name: "Bay", Playlist: m3uFixture("a=UK| Willow HD", "b=US| Coast HD")}); err != nil {
		t.Fatal(err)
	}
	rows, err := s.Channels(ctx)
	if err != nil || len(rows) != 2 {
		t.Fatal(err)
	}
	a := rows[0]
	g := OwnerGroup{ID: "shore", Name: "Shore", Channels: []string{a.ID}}
	if err := s.SaveOwnerGroups(ctx, []OwnerGroup{g}); err != nil {
		t.Fatal(err)
	}
	applyGroupRule(t, s, tidyRequest{Action: "clean", Groups: []tidyGroup{{OwnerGroupID: g.ID}}})
	applyGroupRule(t, s, tidyRequest{Action: "clean", Groups: []tidyGroup{{SourceID: a.SourceID, Group: a.Group}}, Exclude: []string{a.ID}})
	if c, err := s.DisplayChannel(ctx, a.ID); err != nil || !tidyFlags(c).KeepOriginal {
		t.Error(c.Name, err)
	}
	var saved Channel
	if code := ownerJSON(t, s, "PATCH", "/channels/"+a.ID, fmt.Sprintf(`{"name":%q,"logo":""}`, a.Name), &saved); code != 200 || saved.Name != a.Name || !saved.CustomLogo {
		t.Error(code, saved.Name, saved.CustomLogo)
	}
	var before Channel
	path := "/channels/" + a.ID
	if code := ownerJSON(t, s, "GET", path, "", &before); code != 200 {
		t.Fatal(code)
	}
	before.Favorite = true
	stale, _ := json.Marshal(before)
	if code := ownerJSON(t, s, "PATCH", path, `{"logo":"https://example.invalid/own.png"}`, &saved); code != 200 {
		t.Fatal(code)
	}
	code := ownerJSON(t, s, "PUT", path, string(stale), &saved)
	if code != 409 && (code != 200 || saved.Logo != "https://example.invalid/own.png") {
		t.Error("stale PUT", code, saved.Logo)
	}
}
func TestTidyHeadingQueryBudget(t *testing.T) {
	ctx := core.WithLiveApp(t.Context(), "plex")
	s := testService(t, Options{})
	names := []string{"a=UK| Willow HD"}
	for i := range 16 {
		names = append(names, fmt.Sprintf("h%d=--- Harbor %d ---", i, i))
	}
	if _, err := s.ImportSource(ctx, Source{ID: "bay", Name: "Bay", Playlist: m3uFixture(names...)}); err != nil {
		t.Fatal(err)
	}
	rows, err := s.Channels(ctx)
	if err != nil || len(rows) != 17 {
		t.Fatal(err, len(rows))
	}
	g := OwnerGroup{ID: "shore", Name: "Shore"}
	for _, r := range rows {
		if r.GuideID == "a" {
			g.Channels = []string{r.ID}
		}
	}
	if err := s.SaveOwnerGroups(ctx, []OwnerGroup{g}); err != nil {
		t.Fatal(err)
	}
	applyGroupRule(t, s, tidyRequest{Action: "clean", Groups: []tidyGroup{{OwnerGroupID: g.ID}}})
	if _, err := s.AllowedChannels(ctx, ownerUser()); err != nil {
		t.Fatal(err)
	}
	q, stats := store.WithQueryStats(ctx)
	if rows, err := s.AllowedChannels(q, ownerUser()); err != nil || len(rows) != 17 || stats.Queries() > 6 {
		t.Error(len(rows), err, stats.Queries())
	}
	s.lineupMu.Lock()
	s.lineupRev = -1
	s.tidyIndex.Store(nil)
	s.lineupMu.Unlock()
	host := liveTVHost{s: s}
	if _, err := host.AllowedChannel(frontend.WithLiveTuneLookup(ctx), ownerUser(), g.Channels[0]); err != nil || s.tidyIndex.Load() != nil {
		t.Error("tune built the label snapshot", err)
	}

}
func TestTidyManualSibling(t *testing.T) {
	ctx := t.Context()
	s := testService(t, Options{})
	if _, err := s.ImportSource(ctx, Source{ID: "bay", Name: "Bay", Playlist: m3uFixture("a=UK| Willow HD", "b=US| Coast HD")}); err != nil {
		t.Fatal(err)
	}
	applyGroupRule(t, s, tidyRequest{Action: "clean", All: true})
	rows, err := s.Channels(ctx)
	if err != nil || len(rows) != 2 {
		t.Fatal(err)
	}
	a, b := rows[0], rows[1]
	if a.GuideID != "a" {
		a, b = b, a
	}
	if a.Name != "Willow" {
		t.Fatal(a.Name)
	}
	// Keep the previous group evidence to exercise a read before refresh.
	prior := s.tidyIndex.Load()
	var own Channel
	if code := ownerJSON(t, s, "PATCH", "/channels/"+b.ID, `{"name":"Willow"}`, &own); code != 200 || own.Name != "Willow" {
		t.Fatal(code, own.Name)
	}
	s.lineupMu.Lock()
	defer s.lineupMu.Unlock()
	latest := s.tidyIndex.Swap(prior)
	defer s.tidyIndex.Store(latest)
	if c, err := s.DisplayChannel(ctx, a.ID); err != nil || c.Name != "Willow" {
		t.Fatal(c.Name, err)
	}
}
