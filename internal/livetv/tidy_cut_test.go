package livetv

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestTidyOldTabAfterRestoreAll(t *testing.T) {
	s := testService(t, Options{})
	if _, err := s.ImportSource(t.Context(), Source{ID: "local", Name: "Local", Playlist: m3uFixture("a=--- Harbor ---", "b=UK| Willow HD")}); err != nil {
		t.Fatal(err)
	}
	req := tidyRequest{All: true}
	stale := draftFor(t, s, req)
	body, _ := json.Marshal(stale)
	var result tidyResult
	if code := ownerJSON(t, s, "POST", "/tidy/preview", string(body), &result); code != 200 || result.Changed != 2 {
		t.Fatal(code, result)
	}
	applyGroupRule(t, s, req)
	applyGroupRule(t, s, tidyRequest{All: true, Restore: true})
	if code := ownerJSON(t, s, "POST", "/tidy/apply", string(body), &result); code != 409 {
		t.Fatal("replayed obsolete draft", code)
	}
	if s.tidyActive.Load() {
		t.Fatal("cleanup left active")
	}
	if rows, err := s.AllowedChannels(t.Context(), ownerUser()); err != nil || len(rows) != 2 {
		t.Fatal(len(rows), err)
	}
}

func TestTidyProviderSearch(t *testing.T) {
	s, a, _ := tidyPair(t, Options{})
	tidyHome(t, s, a)
	ctx := core.WithLiveApp(t.Context(), "plex")
	h := liveTVHost{s: s}
	for end := time.Now().Add(10 * time.Second); ; {
		hits, err := h.SearchLiveTV(ctx, ownerUser(), a.Name, 10)
		if err != nil {
			t.Fatal(err)
		}
		if !hits.Partial {
			break
		}
		if time.Now().After(end) {
			t.Fatal("search index not ready")
		}
		time.Sleep(time.Millisecond * 10)
	}
	for _, stage := range []string{"before", "on", "restored"} {
		if stage != "before" {
			applyGroupRule(t, s, tidyRequest{All: true, Restore: stage == "restored"})
		}
		for _, q := range []string{a.Name, "Willow"} {
			hits, err := h.SearchLiveTV(ctx, ownerUser(), q, 10)
			if err != nil || len(hits.Channels) != 1 || hits.Channels[0].ID != a.ID {
				t.Errorf("%s query %q rows %v err %v", stage, q, hits.Channels, err)
			}
		}
	}
}

func TestTidyUnicodeCollision(t *testing.T) {
	s := testService(t, Options{})
	if _, err := s.ImportSource(t.Context(), Source{ID: "local", Name: "Local", Playlist: m3uFixture("a=CA| Café HD", "b=US| Cafe\u0301 UHD")}); err != nil {
		t.Fatal(err)
	}
	req := tidyRequest{All: true}
	if got := applyGroupRule(t, s, req); got.Changed != 0 {
		t.Error("renamed equivalent labels", got.Changed)
	}
	rows, err := s.Channels(t.Context())
	if err != nil || len(rows) != 2 {
		t.Fatal(err)
	}
	for _, c := range rows {
		if automaticName(c.Tidy) {
			t.Error(c.Name)
		}
	}
}

func TestTidyColdNumber(t *testing.T) {
	s, a, _ := tidyPair(t, Options{})
	applyGroupRule(t, s, tidyRequest{All: true})
	s.chanSnap.mu.Lock()
	s.chanSnap.list = nil
	s.chanSnap.generation = -1
	s.chanSnap.mu.Unlock()
	c, err := s.lookupAllowedChannel(core.WithLiveApp(t.Context(), "plex"), ownerUser(), a.Number, true)
	if err != nil || c.ID != a.ID {
		t.Fatal(a.Number, c.ID, err)
	}
	s.chanSnap.mu.Lock()
	defer s.chanSnap.mu.Unlock()
	if len(s.chanSnap.list) > 0 {
		t.Fatal("number tune loaded the full channel snapshot")
	}
}

func TestTidyRadioAndContinuous(t *testing.T) {
	s := testService(t, Options{})
	if _, err := s.ImportSource(t.Context(), Source{ID: "local", Name: "Local", Playlist: m3uFixture("h=--- 24/7 ---", "a=24/7 | Pebble Theatre UHD", "b=ES| Radio Monte Claro 103.5 FM HD")}); err != nil {
		t.Fatal(err)
	}
	page := tidyCall(t, s, "preview", tidyRequest{All: true}, 200)
	if page.Total != 1 || len(page.Rows) != 1 || !page.Rows[0].Hidden || page.Rows[0].Name != "--- 24/7 ---" {
		t.Fatal(page)
	}
}

func assertTidyRestored(t *testing.T, s *Service) {
	t.Helper()
	p, err := readTidyPolicy(t.Context(), s.o.DB)
	if err != nil || p.Revision == "" || len(p.Groups)+len(p.Keep) != 0 || s.tidyActive.Load() {
		t.Fatal(p, err)
	}
}

func TestTidyExactNumber(t *testing.T) {
	ctx := core.WithLiveApp(t.Context(), "plex")
	s, a, _ := tidyPair(t, Options{})
	numbers := []string{"7É", "7E", "١٢٣", "975.1"}
	for i, number := range numbers {
		c := Channel{ID: "station-" + number, SourceID: a.SourceID, Name: "Station " + number, Number: number, Enabled: true, Kind: "iptv", StreamURL: "https://example.invalid/" + string(rune('a'+i))}
		if _, err := s.SaveChannel(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	applyGroupRule(t, s, tidyRequest{All: true})
	// Isolate the tune from independent background lineup readers.
	cold, err := New(Options{DB: s.o.DB, WorkAllowed: func() bool { return false }})
	if err != nil {
		t.Fatal(err)
	}
	defer cold.Close()
	for _, number := range numbers {
		c, err := cold.lookupAllowedChannel(ctx, ownerUser(), number, true)
		if err != nil || c.ID != "station-"+number {
			t.Errorf("number %q got %q: %v", number, c.ID, err)
		}
	}
	if cold.tidyIndex.Load() != nil {
		t.Fatal("tuning built display names")
	}
	cold.summaryMu.Lock()
	raw := cold.summaryList
	cold.summaryMu.Unlock()
	list, err := cold.channelSummaries(ctx)
	if err != nil || len(raw) == 0 || len(list) != len(raw) || &list[0] != &raw[0] {
		t.Fatal("display did not reuse tune summaries", err)
	}
	for _, number := range numbers {
		c, err := cold.lookupAllowedChannel(ctx, ownerUser(), number, true)
		if err != nil || c.ID != "station-"+number {
			t.Errorf("warm number %q got %q: %v", number, c.ID, err)
		}
	}
}

// The drawer sends channel changes first and uses the returned ID to save viewers.
func TestTidyViewerOnlySave(t *testing.T) {
	s, a, b := tidyPair(t, Options{})
	applyGroupRule(t, s, tidyRequest{All: true})
	ctx := t.Context()
	if err := s.SavePolicy(ctx, Policy{UserID: 13, Restricted: true, Channels: []string{b.ID}}); err != nil {
		t.Fatal(err)
	}
	viewer := &core.User{ID: 13}
	if ok, err := s.ChannelPermitted(ctx, viewer, a.ID); err != nil || ok {
		t.Fatal(ok, err)
	}
	var saved Channel
	if code := ownerJSON(t, s, "PATCH", "/channels/"+a.ID, "{}", &saved); code != 200 || saved.ID != a.ID || saved.Name != "Willow" {
		t.Fatal(code, saved.ID, saved.Name)
	}
	if code := ownerJSON(t, s, "PUT", "/channels/"+saved.ID+"/viewers", `{"allow":[13],"deny":[]}`, nil); code != 200 {
		t.Fatal(code)
	}
	if ok, err := s.ChannelPermitted(ctx, viewer, a.ID); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if raw, err := s.Channel(ctx, a.ID); err != nil || raw.Name != a.Name || raw.ProviderName != "" {
		t.Fatal(raw.Name, raw.ProviderName, err)
	}
}
