package livetv

import (
	"encoding/json"
	"testing"
)

func TestTidyRepeatedSelection(t *testing.T) {
	s, a, _ := tidyPair(t, Options{})
	req := tidyRequest{Action: "clean", All: true, Exclude: []string{a.ID}}
	var initial string
	for i := 0; i < 6; i++ {
		applyGroupRule(t, s, req)
		var data string
		if err := s.o.DB.QueryRowContext(t.Context(), "SELECT data FROM livetv_cleanup_rules WHERE id=1").Scan(&data); err != nil {
			t.Fatal(err)
		}
		var policy tidyPolicy
		if err := json.Unmarshal([]byte(data), &policy); err != nil {
			t.Fatal(err)
		}
		policy.Revision = ""
		data = ChannelRevision(policy)
		if i == 0 {
			initial = data
		} else if initial != data {
			t.Fatalf("rule grew %d -> %d", len(initial), len(data))
		}
	}
}

// A preview is a draft, not a reservation of the lineup. Apply must count
// rows again, without enrolling groups created after All was expanded.
func TestTidyDraftAcrossImports(t *testing.T) {
	s, a, _ := tidyPair(t, Options{})
	ctx := t.Context()
	var d tidyDraft
	if code := ownerJSON(t, s, "GET", "/tidy?all=1", "", &d); code != 200 || len(d.Groups) != 1 {
		t.Fatal(code, d)
	}
	d.Limit = 1
	page, err := s.tidyChannels(ctx, d, false)
	if err != nil || len(page.Rows) != 1 || page.Changed != 2 || page.Total != 2 {
		t.Fatal(page, err)
	}
	d.Offset = 1
	last, err := s.tidyChannels(ctx, d, false)
	if err != nil || len(last.Rows) != 1 || last.Rows[0].ID == page.Rows[0].ID {
		t.Fatal(last, err)
	}
	d.Offset = 0
	d.Keep = map[string]bool{a.ID: true}
	page, err = s.tidyChannels(ctx, d, false)
	if err != nil || page.Total != 1 || page.Rows[0].ID == a.ID {
		t.Fatal(page, err)
	}
	d.Originals = true
	page, err = s.tidyChannels(ctx, d, false)
	if err != nil || page.Total != 1 || page.Rows[0].ID != a.ID {
		t.Fatal(page, err)
	}
	d.Originals = false
	if _, err := s.ImportSource(ctx, Source{ID: "later", Name: "Later", Playlist: m3uFixture("d=US| Coast HD")}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ImportSource(ctx, Source{ID: "local", Name: "Local", Playlist: m3uFixture("a=UK| Willow HD", "b=US| Bay HD", "c=US| Delta HD")}); err != nil {
		t.Fatal(err)
	}
	tidyHome(t, s, a)
	result, err := s.tidyChannels(ctx, d, true)
	if err != nil || result.Changed != 2 {
		t.Fatal(result, err)
	}
	if _, err := s.tidyChannels(ctx, d, true); err != ErrChannelChanged {
		t.Fatal(err)
	}
	rows, err := s.Channels(ctx)
	if err != nil || len(rows) != 4 {
		t.Fatal(err)
	}
	for _, c := range rows {
		if c.SourceID == "later" && c.Name != "US| Coast HD" {
			t.Fatal(c.Name)
		}
	}
	p, err := readTidyPolicy(ctx, s.o.DB)
	if err != nil || len(p.Groups) != 1 || !p.Keep[a.ID] {
		t.Fatal(p, err)
	}
}

// A group Restore never clears a station choice, including when the last
// group is removed. Individual Clean up and Restore all explicitly can.
func TestTidyGlobalKeep(t *testing.T) {
	s, a, _ := tidyPair(t, Options{})
	home := tidyHome(t, s, a)
	applyGroupRule(t, s, home)
	applyGroupRule(t, s, tidyRequest{ChannelIDs: []string{a.ID}, Restore: true})
	home.Restore = true
	applyGroupRule(t, s, home)
	home.Restore = false
	applyGroupRule(t, s, home)
	if c, err := s.DisplayChannel(t.Context(), a.ID); err != nil || c.Name != a.Name || !tidyFlags(c).KeepOriginal {
		t.Fatal(c.Name, err)
	}
	applyGroupRule(t, s, tidyRequest{ChannelIDs: []string{a.ID}})
	if c, err := s.DisplayChannel(t.Context(), a.ID); err != nil || c.Name != "Willow" {
		t.Fatal(c.Name, err)
	}
	applyGroupRule(t, s, tidyRequest{ChannelIDs: []string{a.ID}, Restore: true})
	applyGroupRule(t, s, tidyRequest{All: true, Restore: true})
	assertTidyRestored(t, s)
}
