package livetv

import "testing"

func TestTidyProviderEvidence(t *testing.T) {
	s := testService(t, Options{})
	ctx := t.Context()
	if _, err := s.ImportSource(ctx, Source{ID: "local", Name: "Local", Playlist: m3uFixture("a=HD Willow", "b=Family")}); err != nil {
		t.Fatal(err)
	}
	rows, err := s.Channels(ctx)
	if err != nil || len(rows) != 2 {
		t.Fatal(err)
	}
	a, b := rows[0], rows[1]
	if a.GuideID != "a" {
		a, b = b, a
	}
	applyGroupRule(t, s, tidyHome(t, s, a))
	if code := ownerJSON(t, s, "PATCH", "/channels/"+b.ID, `{"name":"HD Family"}`, &Channel{}); code != 200 {
		t.Fatal(code)
	}
	if _, err := s.Channels(ctx); err != nil {
		t.Fatal(err)
	}
	if c, err := s.DisplayChannel(ctx, a.ID); err != nil || c.Name != "HD Willow" {
		t.Fatal(c.Name, err)
	}
}

func TestTidyNewOverlap(t *testing.T) {
	s, a, _ := tidyPair(t, Options{})
	all := tidyRequest{Action: "clean", All: true, Exclude: []string{a.ID}}
	applyGroupRule(t, s, all)
	tidyHome(t, s, a)
	all.Exclude = nil
	if page := tidyCall(t, s, "preview", all, 200); page.Changed != 0 {
		t.Errorf("changed %d", page.Changed)
	}
	applyGroupRule(t, s, all)
	if c, err := s.DisplayChannel(t.Context(), a.ID); err != nil || c.Name != a.Name {
		t.Fatal(c.Name, err)
	}
	all = tidyRequest{ChannelIDs: []string{a.ID}}
	applyGroupRule(t, s, all)
	if c, err := s.DisplayChannel(t.Context(), a.ID); err != nil || c.Name != "Willow" {
		t.Fatal(c.Name, err)
	}
}
