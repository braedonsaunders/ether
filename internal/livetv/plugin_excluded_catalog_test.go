package livetv

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type testExcludedSealer struct{}

func (testExcludedSealer) SealField(plain string, context ...string) (string, error) {
	return "sealed:" + base64.StdEncoding.EncodeToString([]byte(strings.Join(context, "|")+"\n"+plain)), nil
}

func (testExcludedSealer) OpenField(stored string, context ...string) (string, bool, error) {
	if !strings.HasPrefix(stored, "sealed:") {
		return "", false, errors.New("not sealed")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(stored, "sealed:"))
	if err != nil {
		return "", false, err
	}
	prefix := strings.Join(context, "|") + "\n"
	s := string(raw)
	if !strings.HasPrefix(s, prefix) {
		return "", false, errors.New("aad mismatch")
	}
	return strings.TrimPrefix(s, prefix), false, nil
}

func excludedCatalogRowCount(t *testing.T, s *Service, sourceID string) int {
	t.Helper()
	var n int
	if err := s.o.DB.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM livetv_excluded_catalog WHERE source_id=?`, sourceID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestExcludedCatalogSwitchOffStoresAndReturnsNothing(t *testing.T) {
	ctx := context.Background()
	s := testService(t, Options{Sealer: testExcludedSealer{}})
	s.SetPluginLiveTVExcludedNeed(func(context.Context, string) (bool, error) { return false, nil })
	s.SetPluginLiveTVAuthorizer(func(_ context.Context, pluginID, sourceID string) (bool, bool, bool) {
		return pluginID == "community.live-events" && sourceID == "src-off", false, false
	})

	playlist := strings.Join([]string{
		"#EXTM3U",
		`#EXTINF:-1 tvg-id="sports1" group-title="Sports",Sports One`,
		"http://provider.example/user/pass/1.ts",
		`#EXTINF:-1 tvg-id="ppv1" group-title="PPV Events",PPV Main Event`,
		"http://provider.example/user/pass/2.ts",
	}, "\n")
	src, err := s.ImportSource(ctx, Source{
		ID:            "src-off",
		Name:          "Provider Off",
		ExcludeGroups: []string{"PPV Events"},
		Playlist:      playlist,
	})
	if err != nil {
		t.Fatal(err)
	}
	if n := excludedCatalogRowCount(t, s, src.ID); n != 0 {
		t.Fatalf("expected 0 excluded catalog rows when switch is off, got %d", n)
	}
	sources, err := s.PluginSources(ctx, []string{src.ID}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range sources[0].Groups {
		if g.Excluded || g.Name == "PPV Events" {
			t.Fatalf("excluded group leaked when switch is off: %+v", sources[0].Groups)
		}
	}
	page, err := s.PluginSourceChannels(ctx, src.ID, false, false, PluginChannelsOptions{IncludeExcluded: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Channels) != 1 || page.Channels[0].Excluded {
		t.Fatalf("expected only imported Sports One, got %+v", page.Channels)
	}
	if n := excludedCatalogRowCount(t, s, src.ID); n != 0 {
		t.Fatalf("expected 0 rows after unauthorized IncludeExcluded request, got %d", n)
	}
	doc := buildExcludedCatalogDoc("m3u", []Channel{{
		Name:      "PPV Main Event",
		Group:     "PPV Events",
		GuideID:   "ppv1",
		StreamURL: "http://provider.example/user/pass/2.ts",
	}})
	pluginSrc := insertPluginOwnedSource(t, s, "plugin-off", false)
	pluginCh := Channel{ID: "p-off", SourceID: pluginSrc.ID, Kind: "iptv"}
	if _, _, _, _, err := s.resolveLiveTVRef(ctx, pluginCh, src.ID, doc.Entries[0].RefID); !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("expected resolveLiveTVRef to refuse excluded ref when switch is off, got %v", err)
	}
}

func TestExcludedCatalogRevokeDeletesSealedCatalogAndRefusesTune(t *testing.T) {
	ctx := context.Background()
	s := testService(t, Options{Sealer: testExcludedSealer{}})
	var need atomic.Bool
	need.Store(true)
	s.SetPluginLiveTVExcludedNeed(func(_ context.Context, sourceID string) (bool, error) {
		return sourceID == "src-revoke" && need.Load(), nil
	})
	s.SetPluginLiveTVAuthorizer(func(_ context.Context, pluginID, sourceID string) (bool, bool, bool) {
		return pluginID == "community.live-events" && sourceID == "src-revoke", false, need.Load()
	})

	playlist := strings.Join([]string{
		"#EXTM3U",
		`#EXTINF:-1 tvg-id="sports1" group-title="Sports",Sports One`,
		"http://provider.example/secret-user/secret-pass/1.ts",
		`#EXTINF:-1 tvg-id="ppv1" group-title="PPV Events",PPV Main Event`,
		"http://provider.example/secret-user/secret-pass/2.ts",
	}, "\n")
	src, err := s.ImportSource(ctx, Source{
		ID:            "src-revoke",
		Name:          "Provider Revoke",
		ExcludeGroups: []string{"PPV Events"},
		Playlist:      playlist,
	})
	if err != nil {
		t.Fatal(err)
	}
	if n := excludedCatalogRowCount(t, s, src.ID); n != 1 {
		t.Fatalf("expected 1 sealed excluded catalog row, got %d", n)
	}
	var rawData string
	if err := s.o.DB.QueryRowContext(ctx, `SELECT data FROM livetv_excluded_catalog WHERE source_id=?`, src.ID).Scan(&rawData); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(rawData, "sealed:") || strings.Contains(rawData, "secret-pass") || strings.Contains(rawData, "provider.example") {
		t.Fatalf("excluded catalog row was not sealed: %q", rawData)
	}

	page, err := s.PluginSourceChannels(ctx, src.ID, false, true, PluginChannelsOptions{IncludeExcluded: true})
	if err != nil {
		t.Fatal(err)
	}
	var ppv PluginChannelInfo
	for _, ch := range page.Channels {
		if ch.Excluded {
			ppv = ch
		}
	}
	if ppv.ID == "" || !strings.HasPrefix(ppv.ID, "m3u:") {
		t.Fatalf("expected excluded m3u entry, got %+v", page.Channels)
	}
	pluginSrc := insertPluginOwnedSource(t, s, "plugin-revoke", false)
	pluginCh := Channel{ID: "p-revoke", SourceID: pluginSrc.ID, Kind: "iptv"}
	if u, _, authSID, _, err := s.resolveLiveTVRef(ctx, pluginCh, src.ID, ppv.ID); err != nil || u != "http://provider.example/secret-user/secret-pass/2.ts" || authSID != src.ID {
		t.Fatalf("resolveLiveTVRef while enabled = (%q, %q, %v)", u, authSID, err)
	}

	// Revoke switch and prune: catalog row must vanish and tune must fail.
	need.Store(false)
	if err := s.PrunePluginExcludedCatalogs(ctx); err != nil {
		t.Fatal(err)
	}
	if n := excludedCatalogRowCount(t, s, src.ID); n != 0 {
		t.Fatalf("expected catalog row deleted after revoke, got %d", n)
	}
	if _, _, _, _, err := s.resolveLiveTVRef(ctx, pluginCh, src.ID, ppv.ID); !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("expected ErrNotAvailable after revoke, got %v", err)
	}
}

func TestExcludedCatalogM3UTokenChangeAndDuplicateOmission(t *testing.T) {
	ctx := context.Background()
	s := testService(t, Options{Sealer: testExcludedSealer{}})
	s.SetPluginLiveTVExcludedNeed(func(context.Context, string) (bool, error) { return true, nil })
	s.SetPluginLiveTVAuthorizer(func(_ context.Context, pluginID, sourceID string) (bool, bool, bool) {
		return pluginID == "community.live-events" && sourceID == "src-m3u", false, true
	})

	playlistV1 := strings.Join([]string{
		"#EXTM3U",
		`#EXTINF:-1 tvg-id="sports1" group-title="Sports",Sports One`,
		"http://provider.example/live/1.ts",
		`#EXTINF:-1 tvg-id="ufc1" group-title="PPV Events",UFC Main`,
		"http://provider.example/ppv/ufc.ts?token=v1",
		`#EXTINF:-1 tvg-id="dup1" group-title="PPV Events",Dup Feed`,
		"http://provider.example/ppv/dup-a.ts",
		`#EXTINF:-1 tvg-id="dup1" group-title="PPV Events",Dup Feed`,
		"http://provider.example/ppv/dup-b.ts",
	}, "\n")
	src, err := s.ImportSource(ctx, Source{
		ID:            "src-m3u",
		Name:          "M3U Token",
		ExcludeGroups: []string{"PPV Events"},
		Playlist:      playlistV1,
	})
	if err != nil {
		t.Fatal(err)
	}
	page1, err := s.PluginSourceChannels(ctx, src.ID, false, true, PluginChannelsOptions{Groups: []string{"PPV Events"}, IncludeExcluded: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(page1.Channels) != 1 || page1.Channels[0].Name != "UFC Main" || !strings.HasPrefix(page1.Channels[0].ID, "m3u:") {
		t.Fatalf("expected only unique UFC Main (duplicates omitted), got %+v", page1.Channels)
	}
	refID := page1.Channels[0].ID

	// Refresh with rotated token on UFC Main: ref ID must stay identical and tune opens token=v2.
	playlistV2 := strings.ReplaceAll(playlistV1, "token=v1", "token=v2")
	if _, err := s.ImportSource(ctx, Source{
		ID:            "src-m3u",
		Name:          "M3U Token",
		ExcludeGroups: []string{"PPV Events"},
		Playlist:      playlistV2,
	}); err != nil {
		t.Fatal(err)
	}
	page2, err := s.PluginSourceChannels(ctx, src.ID, false, true, PluginChannelsOptions{Groups: []string{"PPV Events"}, IncludeExcluded: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(page2.Channels) != 1 || page2.Channels[0].ID != refID {
		t.Fatalf("expected stable refID %q after token rotation, got %+v", refID, page2.Channels)
	}
	pluginSrc := insertPluginOwnedSource(t, s, "plugin-m3u", false)
	pluginCh := Channel{ID: "p-m3u", SourceID: pluginSrc.ID, Kind: "iptv"}
	u, _, _, _, err := s.resolveLiveTVRef(ctx, pluginCh, src.ID, refID)
	if err != nil || u != "http://provider.example/ppv/ufc.ts?token=v2" {
		t.Fatalf("expected rotated URL token=v2, got (%q, %v)", u, err)
	}
}

func TestExcludedCatalogAdultGroupAndNameBlockedForAgeLimitedViewer(t *testing.T) {
	ctx := context.Background()
	s := testService(t, Options{Sealer: testExcludedSealer{}})
	s.SetPluginLiveTVExcludedNeed(func(context.Context, string) (bool, error) { return true, nil })
	var includeAdult atomic.Bool
	s.SetPluginLiveTVAuthorizer(func(_ context.Context, pluginID, sourceID string) (bool, bool, bool) {
		return pluginID == "community.live-events" && sourceID == "src-adult", includeAdult.Load(), true
	})

	playlist := strings.Join([]string{
		"#EXTM3U",
		`#EXTINF:-1 tvg-id="pub" group-title="Sports",Sports One`,
		"http://provider.example/live/1.ts",
		`#EXTINF:-1 tvg-id="a1" group-title="Adult PPV",Channel One`,
		"http://provider.example/ppv/adult-group.ts",
		`#EXTINF:-1 tvg-id="a2" group-title="Bonus Events",Late Night XXX 18+`,
		"http://provider.example/ppv/adult-name.ts",
	}, "\n")
	src, err := s.ImportSource(ctx, Source{
		ID:            "src-adult",
		Name:          "Adult Source",
		ExcludeGroups: []string{"Adult PPV", "Bonus Events"},
		Playlist:      playlist,
	})
	if err != nil {
		t.Fatal(err)
	}

	pageNoAdult, err := s.PluginSourceChannels(ctx, src.ID, false, true, PluginChannelsOptions{IncludeExcluded: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(pageNoAdult.Channels) != 1 || pageNoAdult.Channels[0].Name != "Sports One" {
		t.Fatalf("expected adult excluded entries hidden without includeAdult, got %+v", pageNoAdult.Channels)
	}

	pageAdult, err := s.PluginSourceChannels(ctx, src.ID, true, true, PluginChannelsOptions{IncludeExcluded: true})
	if err != nil {
		t.Fatal(err)
	}
	var excl []PluginChannelInfo
	for _, ch := range pageAdult.Channels {
		if ch.Excluded {
			excl = append(excl, ch)
		}
	}
	if len(excl) != 2 {
		t.Fatalf("expected 2 excluded adult entries with includeAdult=true, got %+v", excl)
	}
	pluginSrc := insertPluginOwnedSource(t, s, "plugin-adult", false)
	for _, ex := range excl {
		if !ex.Adult {
			t.Fatalf("expected Adult=true on %+v", ex)
		}
		if adult, err := s.LiveTVRefTargetsAdult(ctx, ex.StreamRef); err != nil || !adult {
			t.Fatalf("expected LiveTVRefTargetsAdult=(true, nil) for %s, got (%v, %v)", ex.StreamRef, adult, err)
		}
		// Denied when includeAdult is off.
		includeAdult.Store(false)
		unmarked := Channel{ID: "p-unmarked", SourceID: pluginSrc.ID, Kind: "iptv"}
		if _, _, _, _, err := s.resolveLiveTVRef(ctx, unmarked, src.ID, ex.ID); !errors.Is(err, core.ErrNotAvailable) {
			t.Fatalf("expected ErrNotAvailable without includeAdult for %s, got %v", ex.Name, err)
		}
		// Denied when includeAdult is on but plugin channel lacks adult mark.
		includeAdult.Store(true)
		if _, _, _, _, err := s.resolveLiveTVRef(ctx, unmarked, src.ID, ex.ID); !errors.Is(err, core.ErrNotAvailable) {
			t.Fatalf("expected ErrNotAvailable for unmarked plugin channel on %s, got %v", ex.Name, err)
		}
		// Allowed to resolve when plugin channel carries ProviderAdult, still hidden from age-limited viewers.
		marked := savePluginTestChannel(t, s, Channel{
			ID:            "p-adult-" + strings.TrimPrefix(ex.ID, "m3u:"),
			SourceID:      pluginSrc.ID,
			Name:          ex.Name,
			Number:        "2001",
			Kind:          "iptv",
			Enabled:       true,
			ProviderAdult: true,
			StreamURL:     ex.StreamRef,
			StreamSources: []StreamSource{{ID: "in-" + strings.TrimPrefix(ex.ID, "m3u:"), URL: ex.StreamRef, Enabled: true}},
		})
		if _, _, _, _, err := s.resolveLiveTVRef(ctx, marked, src.ID, ex.ID); err != nil {
			t.Fatalf("expected adult-marked plugin channel to resolve for %s, got %v", ex.Name, err)
		}
		limited := &core.User{ID: 99, MaxContentRating: "TV-PG"}
		vis, err := s.AllowedChannelsForIDs(ctx, limited, []string{marked.ID})
		if err != nil || len(vis) != 0 {
			t.Fatalf("expected age-limited viewer blocked from %s, got %+v (%v)", ex.Name, vis, err)
		}
	}
}

func TestExcludedCatalogOnDemandCooldown15Min(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	var status atomic.Int32
	status.Store(http.StatusInternalServerError)
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("action") == "get_live_streams" {
			hits.Add(1)
		}
		if code := status.Load(); code != http.StatusOK {
			http.Error(w, "panel down", int(code))
			return
		}
		switch r.URL.Query().Get("action") {
		case "":
			fmt.Fprint(w, `{"user_info":{"auth":1,"status":"Active","allowed_output_formats":["ts"]},"server_info":{}}`)
		case "get_live_categories":
			fmt.Fprint(w, `[{"category_id":"1","category_name":"Sports"},{"category_id":"2","category_name":"PPV Events"}]`)
		case "get_live_streams":
			fmt.Fprint(w, `[{"num":1,"name":"Sports 1","stream_type":"live","stream_id":10,"category_id":"1"},{"num":2,"name":"PPV 100","stream_type":"live","stream_id":100,"category_id":"2"}]`)
		}
	}))
	defer up.Close()

	s := testService(t, Options{
		Sealer:     testExcludedSealer{},
		HTTPClient: up.Client(),
		Now:        func() time.Time { return now },
	})
	s.SetPluginLiveTVExcludedNeed(func(context.Context, string) (bool, error) { return true, nil })
	s.SetPluginLiveTVAuthorizer(func(_ context.Context, pluginID, sourceID string) (bool, bool, bool) {
		return pluginID == "community.live-events" && sourceID == "xt-cool", false, true
	})

	// Seed an Xtream source directly with no excluded catalog row yet.
	src := Source{
		ID:            "xt-cool",
		Name:          "Xtream Cool",
		ExcludeGroups: []string{"PPV Events"},
		Groups:        []SourceGroup{{Name: "Sports", Channels: 1}, {Name: "PPV Events", Channels: 1, Excluded: true}},
		Auth: &SourceAuth{
			Type:     "xtream",
			Server:   up.URL,
			Username: "u",
			Password: "p",
			Output:   "ts",
		},
	}
	b, err := s.encodeSource(src)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.o.DB.ExecContext(ctx, `INSERT INTO livetv_sources (id, data) VALUES (?, ?)`, src.ID, b); err != nil {
		t.Fatal(err)
	}

	// Set status to return 500 only on get_live_streams so account/categories succeed and fail at stream fetch.
	up.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		action := r.URL.Query().Get("action")
		if action == "get_live_streams" {
			hits.Add(1)
			if code := status.Load(); code != http.StatusOK {
				http.Error(w, "panel down", int(code))
				return
			}
		}
		switch action {
		case "":
			fmt.Fprint(w, `{"user_info":{"auth":1,"status":"Active","allowed_output_formats":["ts"]},"server_info":{}}`)
		case "get_live_categories":
			fmt.Fprint(w, `[{"category_id":"1","category_name":"Sports"},{"category_id":"2","category_name":"PPV Events"}]`)
		case "get_live_streams":
			fmt.Fprint(w, `[{"num":1,"name":"Sports 1","stream_type":"live","stream_id":10,"category_id":"1"},{"num":2,"name":"PPV 100","stream_type":"live","stream_id":100,"category_id":"2"}]`)
		}
	})

	pluginSrc := insertPluginOwnedSource(t, s, "plugin-cool", false)
	pluginCh := Channel{ID: "p-cool", SourceID: pluginSrc.ID, Kind: "iptv"}

	// First failure hits provider once.
	_, _ = s.PluginSourceChannels(ctx, src.ID, false, true, PluginChannelsOptions{IncludeExcluded: true})
	if hits.Load() != 1 {
		t.Fatalf("expected 1 fetch attempt, got %d", hits.Load())
	}

	// Within 15-minute cooldown, neither listing nor resolveLiveTVRef hits provider again.
	now = now.Add(5 * time.Minute)
	_, _ = s.PluginSourceChannels(ctx, src.ID, false, true, PluginChannelsOptions{IncludeExcluded: true})
	now = now.Add(9*time.Minute + 59*time.Second)
	_, _, _, _, _ = s.resolveLiveTVRef(ctx, pluginCh, src.ID, "xt:100")
	if hits.Load() != 1 {
		t.Fatalf("expected provider NOT called again within 15m cooldown, got %d", hits.Load())
	}

	// After 15m, provider succeeds and saves catalog (xt:100).
	now = now.Add(2 * time.Minute)
	status.Store(http.StatusOK)
	page, err := s.PluginSourceChannels(ctx, src.ID, false, true, PluginChannelsOptions{IncludeExcluded: true})
	if err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 2 {
		t.Fatalf("expected 2nd fetch after cooldown, got %d", hits.Load())
	}
	if len(page.Channels) != 1 || page.Channels[0].ID != "xt:100" {
		t.Fatalf("expected xt:100 after successful fetch, got %+v", page.Channels)
	}

	// Missing entry inside cooldown from the 16m fetch must NOT re-fetch.
	now = now.Add(10 * time.Second)
	if _, _, _, _, err := s.resolveLiveTVRef(ctx, pluginCh, src.ID, "xt:999"); !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("expected ErrNotAvailable for missing xt:999, got %v", err)
	}
	if hits.Load() != 2 {
		t.Fatalf("expected missing entry inside cooldown not to re-fetch, got %d", hits.Load())
	}

	// After another 15m, missing entry may trigger at most 1 fetch, then cools down again.
	now = now.Add(16 * time.Minute)
	if _, _, _, _, err := s.resolveLiveTVRef(ctx, pluginCh, src.ID, "xt:999"); !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("expected ErrNotAvailable for missing xt:999, got %v", err)
	}
	if hits.Load() != 3 {
		t.Fatalf("expected 3rd fetch after missing-entry cooldown expired, got %d", hits.Load())
	}
	now = now.Add(3 * time.Minute)
	if _, _, _, _, err := s.resolveLiveTVRef(ctx, pluginCh, src.ID, "xt:999"); !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("expected ErrNotAvailable for missing xt:999, got %v", err)
	}
	if hits.Load() != 3 {
		t.Fatalf("expected missing entry still cooling down at +3m, got %d", hits.Load())
	}
}

func TestExcludedCatalogSharesSingleConnectionLimit(t *testing.T) {
	var open, total atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !authenticated(r) {
			http.Error(w, "denied", http.StatusUnauthorized)
			return
		}
		total.Add(1)
		open.Add(1)
		defer open.Add(-1)
		w.Header().Set("Content-Type", "video/mp2t")
		for i := 0; ; i++ {
			if _, err := fmt.Fprintf(w, "PKT%05d", i); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(2 * time.Millisecond):
			}
		}
	}))
	defer up.Close()

	tc := &fakeTranscoder{}
	s := testService(t, Options{Transcoder: tc, HTTPClient: up.Client(), Sealer: testExcludedSealer{}})
	s.SetPluginLiveTVExcludedNeed(func(context.Context, string) (bool, error) { return true, nil })
	s.SetPluginLiveTVAuthorizer(func(_ context.Context, pluginID, sourceID string) (bool, bool, bool) {
		return pluginID == "community.live-events" && sourceID == "provider-excl", false, true
	})

	ctx := context.Background()
	playlist := strings.Join([]string{
		"#EXTM3U",
		`#EXTINF:-1 tvg-id="one" group-title="Sports",One`,
		up.URL + "/live/1.ts",
		`#EXTINF:-1 tvg-id="ppv" group-title="PPV Events",PPV Main`,
		up.URL + "/live/ppv.ts",
	}, "\n")
	if _, err := s.ImportSource(ctx, Source{
		ID:            "provider-excl",
		Name:          "Provider Excl",
		Auth:          relayAuth(),
		ExcludeGroups: []string{"PPV Events"},
		Playlist:      playlist,
	}); err != nil {
		t.Fatal(err)
	}
	e, err := s.sourceEntry(ctx, "provider-excl")
	if err != nil {
		t.Fatal(err)
	}
	e.limit = 1
	s.setSourceEntry("provider-excl", e)

	cs, err := s.SourceChannels(ctx, "provider-excl")
	if err != nil || len(cs) != 1 {
		t.Fatalf("expected only 1 imported channel, got %v (%d)", err, len(cs))
	}
	normalCh := cs[0]

	page, err := s.PluginSourceChannels(ctx, "provider-excl", false, true, PluginChannelsOptions{Groups: []string{"PPV Events"}, IncludeExcluded: true})
	if err != nil || len(page.Channels) != 1 {
		t.Fatalf("expected 1 excluded PPV channel, got %+v (%v)", page.Channels, err)
	}
	excl := page.Channels[0]

	pluginSrc := insertPluginOwnedSource(t, s, "plugin-excl-limit", false)
	pExcl := savePluginTestChannel(t, s, Channel{
		ID:            "p-excl-ppv",
		SourceID:      pluginSrc.ID,
		Name:          "Plugin PPV",
		Number:        "2001",
		Kind:          "iptv",
		Enabled:       true,
		StreamURL:     excl.StreamRef,
		StreamSources: []StreamSource{{ID: "p-excl-in", URL: excl.StreamRef, Enabled: true, AuthSourceID: "provider-excl"}},
	})

	// Open normal Live TV channel (uses the single allowed connection).
	first, err := s.Tune(ctx, &core.User{ID: 1}, normalCh.ID, core.ClientCaps{})
	if err != nil {
		t.Fatalf("tune normal channel: %v", err)
	}
	// Excluded-group plugin channel must share the limit of 1 and be rejected while normal is open.
	if _, err := s.Tune(ctx, &core.User{ID: 2}, pExcl.ID, core.ClientCaps{}); !errors.Is(err, ErrProviderBusy) || !errors.Is(err, core.ErrStreamLimit) {
		t.Fatalf("excluded plugin channel on busy 1-conn account: got %v, want ErrProviderBusy/ErrStreamLimit", err)
	}

	s.Stop(ctx, first.ID, &core.User{ID: 1})
	deadline := time.Now().Add(time.Minute)
	for open.Load() != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if open.Load() != 0 {
		t.Fatal("provider connection still open after stopping viewer 1")
	}

	// Now that the slot is free, excluded-group plugin channel opens cleanly.
	second, err := s.Tune(ctx, &core.User{ID: 2}, pExcl.ID, core.ClientCaps{})
	if err != nil {
		t.Fatalf("tune excluded plugin channel after slot freed: %v", err)
	}
	s.Stop(ctx, second.ID, &core.User{ID: 2})
	deadline = time.Now().Add(time.Minute)
	for open.Load() != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if open.Load() != 0 {
		t.Fatal("provider connection still open after stopping viewer 2")
	}
}

type countingExcludedSealer struct {
	testExcludedSealer
	opens        atomic.Int64
	failNextOpen atomic.Bool
}

func (c *countingExcludedSealer) OpenField(stored string, context ...string) (string, bool, error) {
	if len(context) > 0 && context[0] == "livetv_excluded_catalog" {
		c.opens.Add(1)
		if c.failNextOpen.CompareAndSwap(true, false) {
			return "", false, errors.New("transient excluded catalog open failure")
		}
	}
	return c.testExcludedSealer.OpenField(stored, context...)
}

func TestExcludedCatalogOpenCountBoundedAcrossPaginationAndTTL(t *testing.T) {
	ctx := context.Background()
	var clockMu sync.Mutex
	curNow := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curNow
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		curNow = curNow.Add(d)
		clockMu.Unlock()
	}

	sealer := &countingExcludedSealer{}
	s := testService(t, Options{Sealer: sealer, Now: getNow})
	var need atomic.Bool
	need.Store(true)
	s.SetPluginLiveTVExcludedNeed(func(_ context.Context, sourceID string) (bool, error) {
		return sourceID == "src-page" && need.Load(), nil
	})
	s.SetPluginLiveTVAuthorizer(func(_ context.Context, pluginID, sourceID string) (bool, bool, bool) {
		return pluginID == "community.live-events" && sourceID == "src-page", false, need.Load()
	})

	var sb strings.Builder
	sb.WriteString("#EXTM3U\n")
	for i := 1; i <= 5; i++ {
		fmt.Fprintf(&sb, "#EXTINF:-1 tvg-id=\"s%d\" group-title=\"Sports\",Sports %d\nhttp://provider.example/live/%d.ts\n", i, i, i)
	}
	for i := 1; i <= 250; i++ {
		fmt.Fprintf(&sb, "#EXTINF:-1 tvg-id=\"p%d\" group-title=\"PPV Events\",PPV Event %03d\nhttp://provider.example/ppv/%d.ts\n", i, i, i)
	}
	src, err := s.ImportSource(ctx, Source{
		ID:            "src-page",
		Name:          "Provider Page",
		ExcludeGroups: []string{"PPV Events"},
		Playlist:      sb.String(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := sealer.opens.Load(); got != 0 {
		t.Fatalf("expected 0 excluded catalog opens after ImportSource, got %d", got)
	}

	// Walk all pages (11 pages of 25 for 255 channels): catalog must open once.
	seen := map[string]bool{}
	cursor := ""
	pages := 0
	for {
		page, err := s.PluginSourceChannels(ctx, src.ID, false, true, PluginChannelsOptions{
			IncludeExcluded: true,
			Limit:           25,
			Cursor:          cursor,
		})
		if err != nil {
			t.Fatal(err)
		}
		pages++
		for _, ch := range page.Channels {
			if seen[ch.ID] {
				t.Fatalf("duplicate channel %s across pages", ch.ID)
			}
			seen[ch.ID] = true
		}
		if !page.Truncated || page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
		if pages > 20 {
			t.Fatal("pagination did not terminate")
		}
	}
	if len(seen) != 255 {
		t.Fatalf("expected 255 unique channels across %d pages, got %d", pages, len(seen))
	}
	if got := sealer.opens.Load(); got != 1 {
		t.Fatalf("expected excluded catalog opened exactly once across %d pages, got %d", pages, got)
	}

	// Advance past idle TTL: next read must reopen once.
	advance(excludedCatalogCacheTTL + 10*time.Second)
	if _, err := s.PluginSourceChannels(ctx, src.ID, false, true, PluginChannelsOptions{IncludeExcluded: true, Limit: 25}); err != nil {
		t.Fatal(err)
	}
	if got := sealer.opens.Load(); got != 2 {
		t.Fatalf("expected excluded catalog reopened once after TTL expiry, got %d", got)
	}

	// Revoke and prune: cache and DB row must both vanish.
	need.Store(false)
	if err := s.PrunePluginExcludedCatalogs(ctx); err != nil {
		t.Fatal(err)
	}
	if n := excludedCatalogRowCount(t, s, src.ID); n != 0 {
		t.Fatalf("expected 0 excluded catalog rows after prune, got %d", n)
	}
	after, err := s.PluginSourceChannels(ctx, src.ID, false, false, PluginChannelsOptions{IncludeExcluded: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, ch := range after.Channels {
		if ch.Excluded {
			t.Fatalf("excluded channel %s leaked after revoke", ch.ID)
		}
	}
}

func TestExcludedCatalogErrorCheckingNeedPreservesCatalog(t *testing.T) {
	ctx := context.Background()
	s := testService(t, Options{Sealer: testExcludedSealer{}})
	needErr := errors.New("database temporarily unavailable")
	var mode atomic.Int32 // 0=needed, 1=error, 2=not needed
	s.SetPluginLiveTVExcludedNeed(func(_ context.Context, sourceID string) (bool, error) {
		if sourceID != "src-err" {
			return false, nil
		}
		switch mode.Load() {
		case 0:
			return true, nil
		case 1:
			return false, needErr
		default:
			return false, nil
		}
	})

	playlist := strings.Join([]string{
		"#EXTM3U",
		`#EXTINF:-1 tvg-id="s1" group-title="Sports",Sports One`,
		"http://provider.example/live/1.ts",
		`#EXTINF:-1 tvg-id="p1" group-title="PPV Events",PPV Main`,
		"http://provider.example/ppv/1.ts",
	}, "\n")
	src, err := s.ImportSource(ctx, Source{
		ID:            "src-err",
		Name:          "Provider Err",
		ExcludeGroups: []string{"PPV Events"},
		Playlist:      playlist,
	})
	if err != nil {
		t.Fatal(err)
	}
	if n := excludedCatalogRowCount(t, s, src.ID); n != 1 {
		t.Fatalf("expected 1 excluded catalog row, got %d", n)
	}

	// Transient read failure during prune must return the error and keep the row.
	mode.Store(1)
	if err := s.PrunePluginExcludedCatalogs(ctx); !errors.Is(err, needErr) {
		t.Fatalf("expected PrunePluginExcludedCatalogs error %v, got %v", needErr, err)
	}
	if n := excludedCatalogRowCount(t, s, src.ID); n != 1 {
		t.Fatalf("expected row preserved when need check fails during prune, got %d", n)
	}

	// Transient read failure during applyGroupRules must also keep the row.
	if _, err := s.ImportSource(ctx, Source{
		ID:            "src-err",
		Name:          "Provider Err",
		ExcludeGroups: []string{"PPV Events"},
		Playlist:      playlist,
	}); err != nil {
		t.Fatal(err)
	}
	if n := excludedCatalogRowCount(t, s, src.ID); n != 1 {
		t.Fatalf("expected row preserved when need check fails during ImportSource, got %d", n)
	}

	// Clear "no" deletes the row cleanly.
	mode.Store(2)
	if err := s.PrunePluginExcludedCatalogs(ctx); err != nil {
		t.Fatalf("unexpected error on clear false prune: %v", err)
	}
	if n := excludedCatalogRowCount(t, s, src.ID); n != 0 {
		t.Fatalf("expected row deleted on clear false, got %d", n)
	}
}

func TestExcludedCatalogOnDemandFetchSurvivesFirstCallerCancel(t *testing.T) {
	ctx := context.Background()
	started := make(chan struct{})
	release := make(chan struct{})
	var hits atomic.Int32
	var startOnce sync.Once
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		startOnce.Do(func() { close(started) })
		<-release
		fmt.Fprint(w, strings.Join([]string{
			"#EXTM3U",
			`#EXTINF:-1 tvg-id="s1" group-title="Sports",Sports 1`,
			"http://provider.example/live/1.ts",
			`#EXTINF:-1 tvg-id="ppv1" group-title="PPV Events",PPV Main Event`,
			"http://provider.example/ppv/1.ts",
		}, "\n"))
	}))
	defer up.Close()

	s := testService(t, Options{
		Sealer:     testExcludedSealer{},
		HTTPClient: up.Client(),
	})
	s.SetPluginLiveTVExcludedNeed(func(context.Context, string) (bool, error) { return true, nil })
	s.SetPluginLiveTVAuthorizer(func(_ context.Context, pluginID, sourceID string) (bool, bool, bool) {
		return pluginID == "community.live-events" && sourceID == "m3u-detach", false, true
	})

	// Seed an M3U source directly with no excluded catalog row yet.
	src := Source{
		ID:            "m3u-detach",
		Name:          "M3U Detach",
		Kind:          "m3u",
		HasPlaylist:   true,
		PlaylistURL:   up.URL + "/playlist.m3u",
		ExcludeGroups: []string{"PPV Events"},
		Groups:        []SourceGroup{{Name: "Sports", Channels: 1}, {Name: "PPV Events", Channels: 1, Excluded: true}},
	}
	b, err := s.encodeSource(src)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.o.DB.ExecContext(ctx, `INSERT INTO livetv_sources (id, data) VALUES (?, ?)`, src.ID, b); err != nil {
		t.Fatal(err)
	}

	ctx1, cancel1 := context.WithCancel(ctx)
	defer cancel1()
	type fetchRes struct {
		doc    *excludedCatalogDoc
		loaded bool
		err    error
	}
	res1 := make(chan fetchRes, 1)
	res2 := make(chan fetchRes, 1)
	go func() {
		doc, loaded, err := s.refreshExcludedCatalogOnDemand(ctx1, src.ID)
		res1 <- fetchRes{doc, loaded, err}
	}()
	<-started
	go func() {
		doc, loaded, err := s.refreshExcludedCatalogOnDemand(ctx, src.ID)
		res2 <- fetchRes{doc, loaded, err}
	}()
	// Give caller 2 a moment to join the singleflight before cancelling caller 1.
	time.Sleep(20 * time.Millisecond)
	cancel1()

	r1 := <-res1
	if !errors.Is(r1.err, context.Canceled) {
		t.Fatalf("expected caller 1 context.Canceled, got %v", r1.err)
	}
	close(release)
	r2 := <-res2
	if r2.err != nil || !r2.loaded || r2.doc == nil || len(r2.doc.Entries) != 1 {
		t.Fatalf("expected caller 2 to succeed with 1 excluded entry, got loaded=%v doc=%+v err=%v", r2.loaded, r2.doc, r2.err)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected provider hit exactly once, got %d", hits.Load())
	}
	if n := excludedCatalogRowCount(t, s, src.ID); n != 1 {
		t.Fatalf("expected 1 excluded catalog row saved, got %d", n)
	}
}

func TestLiveTVRefAdultCheckerNotFoundVsError(t *testing.T) {
	ctx := context.Background()
	sealer := &countingExcludedSealer{}
	s := testService(t, Options{Sealer: sealer})
	s.SetPluginLiveTVExcludedNeed(func(context.Context, string) (bool, error) { return true, nil })
	s.SetPluginLiveTVAuthorizer(func(_ context.Context, pluginID, sourceID string) (bool, bool, bool) {
		return pluginID == "community.live-events" && sourceID == "src-chk", true, true
	})

	playlist := strings.Join([]string{
		"#EXTM3U",
		`#EXTINF:-1 tvg-id="s1" group-title="Sports",Sports One`,
		"http://provider.example/live/1.ts",
		`#EXTINF:-1 tvg-id="a1" group-title="Adult PPV",Adult Channel`,
		"http://provider.example/adult/1.ts",
	}, "\n")
	src, err := s.ImportSource(ctx, Source{
		ID:            "src-chk",
		Name:          "Provider Check",
		ExcludeGroups: []string{"Adult PPV"},
		Playlist:      playlist,
	})
	if err != nil {
		t.Fatal(err)
	}
	page, err := s.PluginSourceChannels(ctx, src.ID, true, true, PluginChannelsOptions{IncludeExcluded: true})
	if err != nil {
		t.Fatal(err)
	}
	var adultRef string
	for _, ch := range page.Channels {
		if ch.Excluded {
			adultRef = ch.StreamRef
		}
	}
	if adultRef == "" {
		t.Fatalf("expected excluded adult channel, got %+v", page.Channels)
	}

	// Not-found source, channel, and excluded ref stay (false, nil).
	checker := s.NewLiveTVRefAdultChecker()
	for _, ref := range []string{
		"livetv-ref://missing-src/xt:1",
		FormatLiveTVRefURL(src.ID, "ch:missing"),
		FormatLiveTVRefURL(src.ID, "xt:999999"),
	} {
		adult, err := checker.TargetsAdult(ctx, ref)
		if err != nil || adult {
			t.Fatalf("TargetsAdult(%q) = (%v, %v), want (false, nil)", ref, adult, err)
		}
	}

	// Transient open error must return (false, err) and NOT be cached.
	freshChecker := s.NewLiveTVRefAdultChecker()
	s.invalidateExcludedCatalogCache(src.ID)
	sealer.failNextOpen.Store(true)
	if adult, err := freshChecker.TargetsAdult(ctx, adultRef); err == nil || adult {
		t.Fatalf("expected (false, err) on transient open failure, got (%v, %v)", adult, err)
	}
	adult, err := freshChecker.TargetsAdult(ctx, adultRef)
	if err != nil || !adult {
		t.Fatalf("expected retry on same checker to succeed with (true, nil), got (%v, %v)", adult, err)
	}
}
