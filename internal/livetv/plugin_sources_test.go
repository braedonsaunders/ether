package livetv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestLiveTVRefParseAndFormat(t *testing.T) {
	ref := FormatLiveTVRefURL("src-1", "xt:4201")
	sid, eid, ok := ParseLiveTVRefURL(ref)
	if !ok || sid != "src-1" || eid != "xt:4201" {
		t.Fatalf("ParseLiveTVRefURL(%q) = (%q, %q, %v)", ref, sid, eid, ok)
	}

	for _, bad := range []string{
		"",
		"http://src-1/xt:1",
		"livetv-ref://user:pass@src-1/xt:1",
		"livetv-ref://src-1/xt:1?foo=bar",
		"livetv-ref://src-1/xt:1#frag",
		"livetv-ref://src-1/xt:notdigits",
		"livetv-ref://src-1/bad:1",
		"livetv-ref://src-1/ch:",
		"livetv-ref://src-1/a/b",
	} {
		if _, _, ok := ParseLiveTVRefURL(bad); ok {
			t.Errorf("ParseLiveTVRefURL(%q) unexpectedly succeeded", bad)
		}
	}
}

func TestPluginSourcesCatalogAndPlaybackAuthz(t *testing.T) {
	ctx := context.Background()
	var playlistHits atomic.Int64
	now := time.Date(2026, 12, 25, 18, 0, 0, 0, time.UTC)

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		playlistHits.Add(1)
		fmt.Fprint(w, strings.Join([]string{
			"#EXTM3U",
			`#EXTINF:-1 tvg-id="espn" group-title="Sports",ESPN Live`,
			"http://provider.example/secret-user/secret-pass/101.ts",
			`#EXTINF:-1 tvg-id="ppv1" group-title="PPV Events",UFC 320 Main Card`,
			"http://provider.example/secret-user/secret-pass/202.ts",
			`#EXTINF:-1 tvg-id="xxx1" group-title="Adult 18+",Adult Channel`,
			"http://provider.example/secret-user/secret-pass/303.ts",
		}, "\n"))
	}))
	defer up.Close()

	s := testService(t, Options{
		HTTPClient: up.Client(),
		Now:        func() time.Time { return now },
	})

	// Import an M3U source with PPV Events and Adult 18+ excluded from normal lineup.
	m3uSrc, err := s.ImportSource(ctx, Source{
		ID:            "iptv-m3u",
		Name:          "Provider M3U",
		PlaylistURL:   up.URL + "/list.m3u?token=supersecret",
		ExcludeGroups: []string{"PPV Events"},
		HideAdult:     true,
		RefreshHours:  6,
	})
	if err != nil {
		t.Fatalf("ImportSource m3u: %v", err)
	}
	if playlistHits.Load() != 1 {
		t.Fatalf("expected 1 playlist fetch, got %d", playlistHits.Load())
	}

	// Add disabled and plugin sources; PluginSources must exclude both.
	disabledSrc := Source{ID: "iptv-off", Name: "Disabled", PlaylistURL: up.URL + "/list.m3u", Disabled: true}
	b, _ := s.encodeSource(disabledSrc)
	if _, err := s.o.DB.ExecContext(ctx, `INSERT INTO livetv_sources (id, data) VALUES (?, ?)`, disabledSrc.ID, b); err != nil {
		t.Fatal(err)
	}
	pluginSrc := Source{ID: "plugin-src", Name: "Plugin Src", Kind: "plugin:community.live-events/channels", PlaylistURL: "plugin:community.live-events/channels"}
	pb, _ := s.encodeSource(pluginSrc)
	if _, err := s.o.DB.ExecContext(ctx, `INSERT INTO livetv_sources (id, data) VALUES (?, ?)`, pluginSrc.ID, pb); err != nil {
		t.Fatal(err)
	}

	// Add an inline-uploaded M3U source (PlaylistURL empty, Playlist set); PluginSources must include it.
	inlineSrc, err := s.ImportSource(ctx, Source{
		ID:       "iptv-inline",
		Name:     "Inline M3U",
		Playlist: "#EXTM3U\n#EXTINF:-1 group-title=\"News\",News 24\nhttp://provider.example/news.ts\n",
	})
	if err != nil {
		t.Fatalf("ImportSource inline: %v", err)
	}

	gotSources, err := s.PluginSources(ctx, []string{m3uSrc.ID, inlineSrc.ID, disabledSrc.ID, pluginSrc.ID, "missing"})
	if err != nil {
		t.Fatal(err)
	}
	if len(gotSources) != 2 || gotSources[0].ID != m3uSrc.ID || gotSources[1].ID != inlineSrc.ID || gotSources[1].Kind != "m3u" {
		t.Fatalf("expected [%s, %s], got %+v", m3uSrc.ID, inlineSrc.ID, gotSources)
	}
	srcJSON, _ := json.Marshal(gotSources)
	if strings.Contains(string(srcJSON), "supersecret") || strings.Contains(string(srcJSON), up.URL) {
		t.Fatalf("PluginSources leaked URL/credentials: %s", srcJSON)
	}

	// Stored-only channel read excludes PPV Events and Adult 18+.
	importedOnly, err := s.PluginSourceChannels(ctx, m3uSrc.ID, PluginChannelsOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(importedOnly) != 1 || importedOnly[0].Name != "ESPN Live" || !strings.HasPrefix(importedOnly[0].StreamRef, "livetv-ref://iptv-m3u/ch:") {
		t.Fatalf("unexpected imported-only channels: %+v", importedOnly)
	}

	// IncludeExcluded reads excluded PPV Events from the sealed catalog snapshot without leaking URLs.
	withExcluded, err := s.PluginSourceChannels(ctx, m3uSrc.ID, PluginChannelsOptions{
		Groups:          []string{"PPV Events"},
		IncludeExcluded: true,
		MaxAgeSec:       60, // clamped to 15m; should NOT re-fetch provider
	})
	if err != nil {
		t.Fatal(err)
	}
	if playlistHits.Load() != 1 {
		t.Fatalf("expected 15m throttle to avoid re-fetch, got %d hits", playlistHits.Load())
	}
	if len(withExcluded) != 1 || withExcluded[0].Name != "UFC 320 Main Card" || !withExcluded[0].Excluded {
		t.Fatalf("unexpected excluded channel result: %+v", withExcluded)
	}
	if !strings.HasPrefix(withExcluded[0].StreamRef, "livetv-ref://iptv-m3u/m3u:") {
		t.Fatalf("expected m3u: ref, got %q", withExcluded[0].StreamRef)
	}
	chJSON, _ := json.Marshal(withExcluded)
	if strings.Contains(string(chJSON), "secret-user") || strings.Contains(string(chJSON), "secret-pass") || strings.Contains(string(chJSON), "provider.example") {
		t.Fatalf("PluginSourceChannels leaked provider credentials: %s", chJSON)
	}

	// Authorizer check: allowed resolves to native provider URL; revoked fails immediately.
	var allowed atomic.Bool
	allowed.Store(true)
	s.SetPluginLiveTVAuthorizer(func(_ context.Context, pluginID, sourceID string) bool {
		return allowed.Load() && pluginID == "community.live-events" && sourceID == m3uSrc.ID
	})

	ownerCh := Channel{ID: "evt-1", SourceID: pluginSrc.ID, Kind: "iptv", Enabled: true}
	refInput := StreamSource{ID: "r1", URL: withExcluded[0].StreamRef, Enabled: true, AuthSourceID: m3uSrc.ID}
	resolved, _, err := s.ResolveStreamSource(ctx, ownerCh, refInput)
	if err != nil {
		t.Fatalf("ResolveStreamSource allowed: %v", err)
	}
	if resolved != "http://provider.example/secret-user/secret-pass/202.ts" {
		t.Fatalf("unexpected resolved URL: %q", resolved)
	}

	allowed.Store(false)
	if _, _, err := s.ResolveStreamSource(ctx, ownerCh, refInput); !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("expected ErrNotAvailable after revoke, got %v", err)
	}

	// DeleteSource removes catalog snapshot row too.
	if err := s.DeleteSource(ctx, m3uSrc.ID); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := s.o.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM livetv_source_catalog WHERE source_id=?`, m3uSrc.ID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("expected livetv_source_catalog row deleted, got %d", count)
	}
}

func TestPluginSourcesM3UWithLivePathAndXtreamRefs(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 25, 18, 0, 0, 0, time.UTC)

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/export.m3u":
			// Xtream-style M3U export URL containing /live/ must still emit m3u: refs for M3U sources.
			fmt.Fprint(w, strings.Join([]string{
				"#EXTM3U",
				`#EXTINF:-1 tvg-id="ppv1" group-title="PPV",Boxing Main Event`,
				"http://panel.example/live/alice/secret/202.ts",
			}, "\n"))
		case "/xmltv.php":
			fmt.Fprint(w, "<tv></tv>")
		case "/player_api.php":
			action := r.URL.Query().Get("action")
			switch action {
			case "":
				fmt.Fprint(w, `{"user_info":{"auth":1,"status":"Active","allowed_output_formats":["m3u8","ts"]},"server_info":{"timezone":"UTC"}}`)
			case "get_live_categories":
				fmt.Fprint(w, `[{"category_id":"1","category_name":"Sports"},{"category_id":"2","category_name":"PPV"}]`)
			case "get_live_streams":
				fmt.Fprint(w, `[{"num":1,"name":"ESPN","stream_id":101,"stream_type":"live","category_id":"1"},{"num":2,"name":"UFC Main","stream_id":4201,"stream_type":"live","category_id":"2"}]`)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer up.Close()

	s := testService(t, Options{
		HTTPClient: up.Client(),
		Now:        func() time.Time { return now },
	})
	s.SetPluginLiveTVAuthorizer(func(_ context.Context, pluginID, sourceID string) bool {
		return pluginID == "community.live-events"
	})

	pluginSrc := Source{ID: "plugin-src", Name: "Plugin Src", Kind: "plugin:community.live-events/channels", PlaylistURL: "plugin:community.live-events/channels"}
	pb, _ := s.encodeSource(pluginSrc)
	if _, err := s.o.DB.ExecContext(ctx, `INSERT INTO livetv_sources (id, data) VALUES (?, ?)`, pluginSrc.ID, pb); err != nil {
		t.Fatal(err)
	}
	ownerCh := Channel{ID: "evt-1", SourceID: pluginSrc.ID, Kind: "iptv", Enabled: true}

	// 1. M3U source containing /live/ URL emits m3u: ref and resolves cleanly.
	m3uSrc, err := s.ImportSource(ctx, Source{
		ID:            "m3u-live-path",
		Name:          "M3U Export",
		PlaylistURL:   up.URL + "/export.m3u",
		ExcludeGroups: []string{"PPV"},
	})
	if err != nil {
		t.Fatalf("ImportSource m3u-live-path: %v", err)
	}
	m3uChs, err := s.PluginSourceChannels(ctx, m3uSrc.ID, PluginChannelsOptions{Groups: []string{"PPV"}, IncludeExcluded: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(m3uChs) != 1 || !strings.HasPrefix(m3uChs[0].StreamRef, "livetv-ref://m3u-live-path/m3u:") {
		t.Fatalf("expected m3u: ref for /live/ URL in M3U source, got %+v", m3uChs)
	}
	gotURL, _, err := s.ResolveStreamSource(ctx, ownerCh, StreamSource{ID: "m1", URL: m3uChs[0].StreamRef, Enabled: true})
	if err != nil || gotURL != "http://panel.example/live/alice/secret/202.ts" {
		t.Fatalf("ResolveStreamSource m3u /live/ URL = (%q, %v)", gotURL, err)
	}

	// 2. Xtream source emits xt: ref for excluded group and resolves with provider auth.
	xtSrc, err := s.ImportSource(ctx, Source{
		ID:            "xt-src",
		Name:          "Xtream Panel",
		Auth:          &SourceAuth{Type: "xtream", Server: up.URL, Username: "alice", Password: "pw", Output: "m3u8"},
		ExcludeGroups: []string{"PPV"},
	})
	if err != nil {
		t.Fatalf("ImportSource xt-src: %v", err)
	}
	xtChs, err := s.PluginSourceChannels(ctx, xtSrc.ID, PluginChannelsOptions{Groups: []string{"PPV"}, IncludeExcluded: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(xtChs) != 1 || xtChs[0].StreamRef != "livetv-ref://xt-src/xt:4201" {
		t.Fatalf("expected xt:4201 ref, got %+v", xtChs)
	}
	gotXtURL, _, err := s.ResolveStreamSource(ctx, ownerCh, StreamSource{ID: "x1", URL: xtChs[0].StreamRef, Enabled: true})
	wantXtURL := up.URL + "/live/alice/pw/4201.m3u8"
	if err != nil || gotXtURL != wantXtURL {
		t.Fatalf("ResolveStreamSource xt = (%q, %v), want %q", gotXtURL, err, wantXtURL)
	}
}
