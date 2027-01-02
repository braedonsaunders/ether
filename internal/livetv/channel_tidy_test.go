package livetv

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Mirror the console: send the complete wanted rule on each request.
type tidyRequest struct {
	Action, Revision    string
	Groups              []tidyGroup
	All, Restore        bool
	ChannelIDs, Exclude []string
	Limit               int
}
type previewReply struct {
	tidyResult
	Revision string
}

func draftFor(t *testing.T, s *Service, r tidyRequest) tidyDraft {
	t.Helper()
	p, err := readTidyPolicy(t.Context(), s.o.DB)
	if err != nil {
		t.Fatal(err)
	}
	if r.All {
		if r.Restore {
			p.Groups = nil
			p.Keep = nil
		} else {
			p.Groups, err = s.tidyGroups(t.Context())
			if err != nil {
				t.Fatal(err)
			}
		}
	} else {
		for _, g := range r.Groups {
			p.Groups = slices.DeleteFunc(p.Groups, func(x tidyGroup) bool { return x == g })
			if !r.Restore {
				p.Groups = append(p.Groups, g)
			}
		}
	}
	if p.Keep == nil {
		p.Keep = map[string]bool{}
	}
	for _, id := range r.ChannelIDs {
		if r.Restore {
			p.Keep[id] = true
		} else {
			delete(p.Keep, id)
		}
	}
	for _, id := range r.Exclude {
		p.Keep[id] = true
	}
	return tidyDraft{tidyPolicy: p, Limit: r.Limit}
}
func tidyCall(t *testing.T, s *Service, action string, req tidyRequest, status int) previewReply {
	t.Helper()
	draft := draftFor(t, s, req)
	if action == "apply" {
		draft.Revision = req.Revision
	}
	raw, err := json.Marshal(draft)
	if err != nil {
		t.Fatal(err)
	}
	var result tidyResult
	if code := ownerJSON(t, s, "POST", "/tidy/"+action, string(raw), &result); code != status {
		t.Fatalf("%s: got %d want %d", action, code, status)
	}
	return previewReply{result, draft.Revision}
}
func applyGroupRule(t *testing.T, s *Service, req tidyRequest) tidyResult {
	t.Helper()
	req.Revision = tidyCall(t, s, "preview", req, 200).Revision
	return tidyCall(t, s, "apply", req, 200).tidyResult
}

func TestTidyGroupRefreshAndRestore(t *testing.T) {
	var refreshed atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/logos" {
			fmt.Fprint(w, `[{"name":"Harbor Sports","url":"https://img.invalid/harbor.png"}]`)
			return
		}
		names := []string{"US| Harbor Sports FHD VIP", "US| Summit 2 FHD VIP"}
		if refreshed.Load() {
			names = []string{"US| Juniper Kids FHD VIP", "US| Delta Nine FHD VIP", "US| North County News FHD VIP"}
		}
		fmt.Fprintln(w, "#EXTM3U")
		for i, n := range names {
			fmt.Fprintf(w, "#EXTINF:-1 tvg-id=\"c%d\" group-title=\"East\",%s\nhttps://streams.invalid/%d.m3u8\n", i, n, i)
		}
	}))
	defer srv.Close()
	ctx := t.Context()
	s := testService(t, Options{DB: store.OpenTest(t), HTTPClient: srv.Client(), LogoHTTP: srv.Client(), LogoIndexURL: func() string { return srv.URL + "/logos" }})
	for _, id := range []string{"a", "b"} {
		if _, err := s.ImportSource(ctx, Source{ID: id, Name: id, PlaylistURL: srv.URL + "/" + id + ".m3u"}); err != nil {
			t.Fatal(err)
		}
	}
	get := func(source, id string) Channel {
		t.Helper()
		cs, err := s.Channels(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range cs {
			if c.SourceID == source && c.ProviderGuideID == id {
				return c
			}
		}
		t.Fatalf("missing %s/%s", source, id)
		return Channel{}
	}
	req := tidyRequest{Action: "clean", Groups: []tidyGroup{{SourceID: "a", Group: "East"}}, Limit: 1}
	preview := tidyCall(t, s, "preview", req, 200)
	if preview.Total != 2 || len(preview.Rows) != 1 || get("a", "c0").Tidy != nil {
		t.Fatal(preview)
	}
	req.Revision = preview.Revision
	if got := tidyCall(t, s, "apply", req, 200); got.Changed != 2 {
		t.Fatal(got)
	}
	tidyCall(t, s, "apply", req, 409)
	req.Revision = ""
	first := get("a", "c0")
	if first.Name != "Harbor Sports" || first.Logo != "" || !automaticName(first.Tidy) || first.ProviderName != get("b", "c0").Name {
		t.Fatalf("first %+v", first)
	}
	second := get("a", "c1")
	second.Name = "Family"
	if _, err := s.SaveChannel(ctx, second); err != nil {
		t.Fatal(err)
	}
	refreshed.Store(true)
	if _, err := s.RefreshSource(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if got := get("a", "c0"); got.Name != "Juniper Kids" || got.ID != first.ID || got.Logo != "" || got.Number != first.Number {
		t.Fatalf("rename %+v", got)
	}
	if got := get("a", "c1"); got.Name != "Family" || got.ProviderName != "US| Delta Nine FHD VIP" {
		t.Fatalf("manual %+v", got)
	}
	if got := get("a", "c2"); got.Name != "North County News" {
		t.Fatalf("new %+v", got)
	}
	applyGroupRule(t, s, tidyRequest{Action: "clean", Restore: true, ChannelIDs: []string{first.ID}})
	if _, err := s.RefreshSource(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if got := get("a", "c0"); got.Name != "US| Juniper Kids FHD VIP" || !tidyFlags(got).KeepOriginal {
		t.Fatalf("exception %+v", got)
	}
	req.Restore = true
	applyGroupRule(t, s, req)
	if get("a", "c1").Name != "Family" || get("a", "c2").Name != "US| North County News FHD VIP" {
		t.Fatal("restore failed")
	}
}

func TestTidyUndoReadsFreshValues(t *testing.T) {
	ctx := t.Context()
	s := testService(t, Options{})
	source := Source{ID: "local", Name: "Local", Playlist: m3uFixture("a=US| Hills HD")}
	if _, err := s.ImportSource(ctx, source); err != nil {
		t.Fatal(err)
	}
	applyGroupRule(t, s, tidyRequest{Action: "clean", All: true})
	req := tidyRequest{Action: "clean", All: true, Restore: true}
	page := tidyCall(t, s, "preview", req, 200)
	if len(page.Rows) != 1 || page.Rows[0].Name != "Hills" || page.Rows[0].NextName != "US| Hills HD" {
		t.Fatal("stale presentation", page)
	}
	source.Playlist = m3uFixture("a=US| Hills HD", "b=US| Valley HD")
	if _, err := s.ImportSource(ctx, source); err != nil {
		t.Fatal(err)
	}
	req.Revision = page.Revision
	if got := tidyCall(t, s, "apply", req, 200); got.Changed != 2 {
		t.Fatalf("old membership after import %+v", got)
	}
}

func TestTidyPagedGroupCollision(t *testing.T) {
	ctx := t.Context()
	s := testService(t, Options{})
	var playlist strings.Builder
	playlist.WriteString("#EXTM3U\n")
	for i := range 2052 {
		name := fmt.Sprintf("UK| Willow %d HD", i)
		if i == 0 {
			name = "UK| Valley UHD"
		}
		if i == 2050 || i == 2051 {
			name = "UK| Valley HD"
		}
		fmt.Fprintf(&playlist, "#EXTINF:-1 tvg-id=\"ch%d\" group-title=\"G%d\",%s\nhttps://owner.invalid/%d\n", i, i%2, name, i)
	}
	if _, err := s.ImportSource(ctx, Source{ID: "many", Name: "Many", Playlist: playlist.String()}); err != nil {
		t.Fatal(err)
	}
	applyGroupRule(t, s, tidyRequest{Action: "clean", All: true})
	cs, err := s.Channels(ctx)
	if err != nil || len(cs) != 2052 {
		t.Fatal(err, len(cs))
	}
	want := map[string]string{"ch0": "UK| Valley UHD", "ch2050": "UK| Valley HD", "ch2051": "Valley"}
	for _, c := range cs {
		if value, ok := want[c.GuideID]; ok {
			if c.Name != value {
				t.Fatalf("%s = %q, want %q", c.GuideID, c.Name, value)
			}
			delete(want, c.GuideID)
		}
	}
	if len(want) != 0 {
		t.Fatal(want)
	}
}

func TestTidyOffKeepsExistingQueries(t *testing.T) {
	ctx := t.Context()
	s := testService(t, Options{})
	if _, err := s.ImportSource(ctx, Source{ID: "coast", Name: "Coast", Playlist: m3uFixture("a=US| Hills HD")}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.channelSummaries(ctx); err != nil {
		t.Fatal(err)
	}
	q, stats := store.WithQueryStats(ctx)
	// Before cleanup: snapshot generation + channels, one schedule read,
	// one enabled check and one warm lineup generation check.
	_, err := readImportSnapshot(q, s.o.DB, "coast")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.loadScheduledSources(q); err != nil {
		t.Fatal(err)
	}
	if !s.enabled(q) {
		t.Fatal("missing channels")
	}
	rows, err := s.channelSummaries(q)
	if err != nil || len(rows) != 1 || rows[0].Name != "US| Hills HD" || rows[0].Tidy != nil {
		t.Fatal(rows, err)
	}
	if stats.Queries() != 5 || stats.Writes() != 0 {
		t.Fatal(stats.Queries(), stats.Writes(), stats.Statements())
	}
	assertTidyEmpty(t, s)
}

func assertTidyEmpty(t *testing.T, s *Service) {
	t.Helper()
	var n int
	err := s.o.DB.QueryRowContext(t.Context(), `SELECT (SELECT count(*) FROM livetv_cleanup_rules)`).Scan(&n)
	if err != nil || n != 0 {
		t.Fatalf("cleanup rows=%d err=%v", n, err)
	}
}

func TestTidyStaleEditorAfterUndo(t *testing.T) {
	ctx := t.Context()
	s := testService(t, Options{})
	if _, err := s.ImportSource(ctx, Source{ID: "coast", Name: "Coast", Playlist: m3uFixture("a=US| Hills HD")}); err != nil {
		t.Fatal(err)
	}
	req := tidyRequest{Action: "clean", All: true}
	applyGroupRule(t, s, req)
	rows, err := s.Channels(ctx)
	if err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	id := rows[0].ID
	var legacy Channel
	var raw []byte
	if err = s.o.DB.QueryRowContext(ctx, "SELECT data FROM livetv_channels WHERE id=?", id).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(raw, &legacy); err != nil || legacy.Name != "US| Hills HD" || legacy.ProviderName != "" {
		t.Fatal("downgrade spelling", legacy.Name, legacy.ProviderName, err)
	}
	req.Restore = true
	applyGroupRule(t, s, req)
	var saved Channel
	if code := ownerJSON(t, s, "PATCH", "/channels/"+id, `{"favorite":true}`, &saved); code != 200 || !saved.Favorite || saved.Name != "US| Hills HD" {
		t.Fatal(code, saved.Name, saved.Favorite)
	}
	assertTidyRestored(t, s)
}

func TestTidyRuleProjection(t *testing.T) {
	ctx := t.Context()
	s := testService(t, Options{})
	source := Source{ID: "shore", Name: "Shore", Playlist: m3uFixture("h=--- Harbor ---", "w=UK| Willow HD")}
	if _, err := s.ImportSource(ctx, source); err != nil {
		t.Fatal(err)
	}
	rows, err := s.Channels(ctx)
	if err != nil || len(rows) != 2 {
		t.Fatal(err)
	}
	h, w := rows[0], rows[1]
	if h.GuideID != "h" {
		h, w = w, h
	}
	groups := []OwnerGroup{
		{ID: "number", Name: "First", Rules: []OwnerGroupRule{{Field: "number", Op: "is", Value: h.Number}}},
		{ID: "name", Name: "Willow", Rules: []OwnerGroupRule{{Field: "name", Op: "is", Value: w.Name}}},
	}
	if err := s.SaveOwnerGroups(ctx, groups); err != nil {
		t.Fatal(err)
	}
	rule := tidyRequest{Action: "clean", Groups: []tidyGroup{{OwnerGroupID: "number"}, {OwnerGroupID: "name"}}}
	preview := tidyCall(t, s, "preview", rule, 200)
	if _, err := s.ImportSource(ctx, source); err != nil {
		t.Fatal(err)
	}
	if err := s.RefreshGuide(ctx); err != nil {
		t.Fatal(err)
	}
	rule.Revision = preview.Revision
	tidyCall(t, s, "apply", rule, 200)
	if c, err := s.DisplayChannel(ctx, h.ID); err != nil || !tidyFlags(c).Heading {
		t.Fatal(c, err)
	}
	var saved Channel
	if status := ownerJSON(t, s, "PATCH", "/channels/"+h.ID, `{"number":"975"}`, &saved); status != 200 || tidyFlags(saved).Heading {
		t.Fatal(status, saved.Name)
	}
	if c, err := s.DisplayChannel(ctx, h.ID); err != nil || tidyFlags(c).Heading {
		t.Fatal(c, err)
	}
	w.Favorite = true
	payload, _ := json.Marshal(w)
	if status := ownerJSON(t, s, "PUT", "/channels/"+w.ID, string(payload), &saved); status != 200 || saved.Name != "Willow" || !saved.Favorite {
		t.Fatal(status, saved.Name, saved.Favorite)
	}
	applyGroupRule(t, s, tidyRequest{Action: "clean", All: true})
	applyGroupRule(t, s, tidyRequest{Action: "clean", Restore: true, Groups: []tidyGroup{{SourceID: w.SourceID, Group: w.Group}}})
	if c, err := s.DisplayChannel(ctx, w.ID); err != nil || c.Name != "Willow" {
		t.Fatal(c.Name, err)
	}
	if c, err := s.Channel(ctx, w.ID); err != nil || c.Name != w.Name || c.Tidy != nil {
		t.Fatal("stored channel", c.Name, err)
	}
}

func TestTidyNeverRewritesImports(t *testing.T) {
	ctx := t.Context()
	s := testService(t, Options{})
	src := Source{ID: "shore", Name: "Shore"}
	playlist := func(n int) string {
		var b strings.Builder
		b.WriteString("#EXTM3U\n")
		for i := range n {
			fmt.Fprintf(&b, "#EXTINF:-1 tvg-id=\"h%d\" group-title=\"Shore\",--- Harbor %02d ---\nhttps://owner.invalid/%d\n", i, i, i)
		}
		return b.String()
	}
	src.Playlist = playlist(40)
	if _, err := s.ImportSource(ctx, src); err != nil {
		t.Fatal(err)
	}
	writes := countRowWrites(t, s.o.DB, "livetv_channels")
	for i, restore := range []bool{false, true} {
		applyGroupRule(t, s, tidyRequest{Action: "clean", All: true, Restore: restore})
		before, err := tidyGeneration(ctx, s.o.DB)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.ImportSource(ctx, src); err != nil {
			t.Fatal(err)
		}
		if after, err := tidyGeneration(ctx, s.o.DB); err != nil || after != before {
			t.Fatal("unchanged refresh", before, after, err)
		}
		if got := writes(); got != int64(i) {
			t.Fatalf("restore=%v: rule change and unchanged refresh wrote %d channel rows", restore, got-int64(i))
		}
		src.Playlist = playlist(41 + i)
		if _, err := s.ImportSource(ctx, src); err != nil {
			t.Fatal(err)
		}
		if got := writes(); got != int64(i+1) {
			t.Fatalf("restore=%v: adding one channel wrote %d rows", restore, got-int64(i))
		}
		visible, err := s.AllowedChannels(ctx, ownerUser())
		if err != nil || !restore && len(visible) != 0 || restore && len(visible) != 42 {
			t.Fatal(restore, len(visible), err)
		}
	}
}

func TestTidyPresentationBoundaries(t *testing.T) {
	ctx := t.Context()
	s := testService(t, Options{})
	source := Source{ID: "local", Name: "Local", Playlist: m3uFixture("a=UK| Willow HD", "b=US| Harbour HD")}
	if _, err := s.ImportSource(ctx, source); err != nil {
		t.Fatal(err)
	}
	rows, err := s.Channels(ctx)
	if err != nil || len(rows) != 2 {
		t.Fatal(rows, err)
	}
	raw := rows[0]
	before, err := s.MatchGuides(ctx, GuideMatchRequest{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	applyGroupRule(t, s, tidyRequest{Action: "clean", All: true})
	after, err := s.MatchGuides(ctx, GuideMatchRequest{DryRun: true})
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal(before, after, err)
	}
	current, err := s.Channel(ctx, raw.ID)
	if err != nil || current.Name != raw.Name || current.Tidy != nil || !reflect.DeepEqual(raw.StreamSources, current.StreamSources) {
		t.Fatal("tuning or backup inputs changed", err)
	}
	shown, err := s.DisplayChannel(ctx, raw.ID)
	if err != nil || shown.Name == raw.Name || shown.ProviderName != raw.Name {
		t.Fatal(shown, err)
	}
	if targetFromChannel(shown) != targetFromChannel(raw) {
		t.Fatal("permissions changed")
	}
	if s.cachedDisplayName(current) != shown.Name || ToFrontendChannel(shown).Name != shown.Name {
		t.Fatal("event or frontend name")
	}
	event := &core.PlaySession{LiveChannel: &core.LiveChannel{ID: current.ID, Name: current.Name}, TitleName: "Afternoon show"}
	view := s.sessionLabel(event)
	if view.LiveChannel.Name != shown.Name || event.LiveChannel.Name != raw.Name || view.TitleName != event.TitleName {
		t.Fatal("activity lost title or rewrote history")
	}
	draft := tidyRequest{Action: "clean", All: true, Restore: true}
	draft.Revision = tidyCall(t, s, "preview", draft, 200).Revision
	var edited Channel
	if status := ownerJSON(t, s, "PATCH", "/channels/"+raw.ID, `{"name":"Family"}`, &edited); status != 200 || edited.Name != "Family" {
		t.Fatal(status, edited.Name)
	}
	tidyCall(t, s, "apply", draft, 200)
	if c, err := s.DisplayChannel(ctx, raw.ID); err != nil || c.Name != "Family" {
		t.Fatal(c.Name, err)
	}
}

func TestTidyColdObserver(t *testing.T) {
	ctx := t.Context()
	observed := make(chan string, 2)
	s := testService(t, Options{ObserveSession: func(p *core.PlaySession, _ bool, _ string) { observed <- p.LiveChannel.Name }})
	if _, err := s.ImportSource(ctx, Source{ID: "local", Name: "Local", Playlist: m3uFixture("a=UK| Willow HD")}); err != nil {
		t.Fatal(err)
	}
	rows, err := s.Channels(ctx)
	if err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	applyGroupRule(t, s, tidyRequest{Action: "clean", All: true})
	// Hold the rebuild gate to prove that neither a tune nor its
	// observation waits on the first presentation snapshot.
	s.lineupMu.Lock()
	s.lineupRev = -1
	s.tidyIndex.Store(nil)
	raw, err := s.Channel(ctx, rows[0].ID)
	if err != nil || raw.Name != rows[0].Name {
		s.lineupMu.Unlock()
		t.Fatal(raw, err)
	}
	p := &core.PlaySession{LiveChannel: &core.LiveChannel{ID: raw.ID, Name: raw.Name}}
	s.o.ObserveSession(p, false, "")
	s.lineupMu.Unlock()
	if name := <-observed; name != raw.Name {
		t.Fatal(name)
	}
	if p.LiveChannel.Name != raw.Name {
		t.Fatal("changed active session")
	}
}
