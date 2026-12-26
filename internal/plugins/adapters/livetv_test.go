package adapters_test

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/agent/tools"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
	"github.com/braedonsaunders/ether/internal/plugins/wasm"
	"github.com/braedonsaunders/ether/internal/store"
)

type livetvTestHarness struct {
	db  *sql.DB
	tv  *livetv.Service
	mgr *plugins.Manager
	reg *extend.Registry
	rt  *listChannelFakeRuntime
	now time.Time
}

func newLiveTVTestHarness(t *testing.T) *livetvTestHarness {
	t.Helper()
	db := store.OpenTest(t)
	now := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)

	tv, err := livetv.New(livetv.Options{
		DB:  db,
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tv.Close() })

	reg := extend.New()
	rt := &listChannelFakeRuntime{routes: map[string]func(plugins.Request) (plugins.Response, error){}}

	mgr, err := plugins.New(plugins.Deps{
		DB:       db,
		Registry: reg,
		Tools:    tools.NewCatalogue(),
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		IsLeader: func() bool { return true },
		Now:      func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	mgr.RegisterRuntime("hosted", func(_ plugins.Installed) (plugins.Runtime, error) {
		return rt, nil
	})
	adapters.Attach(mgr, nil, nil, tv)

	return &livetvTestHarness{
		db:  db,
		tv:  tv,
		mgr: mgr,
		reg: reg,
		rt:  rt,
		now: now,
	}
}

func installLiveTVPlugin(t *testing.T, mgr *plugins.Manager) plugins.Record {
	t.Helper()
	man := map[string]any{
		"id":      "community.livetv.fast",
		"version": "1.0.0",
		"name":    "FAST channels",
		"ether": map[string]any{
			"protocol":     1,
			"kind":         "livetv_source",
			"summary":      "Live fast channels for the household",
			"runtime":      map[string]any{"kind": "hosted", "entry": "dist/plugin.js"},
			"capabilities": []string{"livetv_channels"},
			"permissions":  map[string]any{"network": []string{"stream.example", "backup.example", "cdn.example"}},
			"contributes": map[string]any{
				"channels": map[string]any{
					"refresh": "6h",
					"test":    true,
				},
			},
		},
	}
	rawMan, err := json.Marshal(man)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{
		"dist/plugin.js": []byte("// fast channels plugin"),
	}
	preview, err := mgr.PreviewInstall(context.Background(), plugins.Source{
		Kind:     "studio",
		Manifest: rawMan,
		Files:    files,
	})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := mgr.Install(context.Background(), preview, plugins.InstallOptions{AcceptAddedPermissions: true})
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

func TestLiveTVChannelSourceImportGuideAndLazyStreamOpen(t *testing.T) {
	h := newLiveTVTestHarness(t)
	ctx := context.Background()

	rec := installLiveTVPlugin(t, h.mgr)
	kindID := extend.PluginID(rec.ID, "channels")

	sk, ok := h.tv.KindRegistry().Lookup(kindID)
	if !ok {
		t.Fatalf("expected Live TV SourceKind %s to be registered", kindID)
	}
	sd := sk.Describe()
	if sd.Editor != "plugin" || !sd.YieldsChannels || !sd.YieldsGuide {
		t.Fatalf("unexpected SourceDescribe: %+v", sd)
	}
	desc, ok := h.reg.Get(extend.KindLiveTVSource, kindID)
	if !ok {
		t.Fatalf("expected extend descriptor for %s", kindID)
	}
	meta, err := extend.MetaOf[map[string]any](desc)
	if err != nil {
		t.Fatal(err)
	}
	if meta["yieldsChannels"] != true || meta["yieldsGuide"] != true {
		t.Fatalf("unexpected Live TV descriptor meta: %+v", meta)
	}

	h.rt.routes["/ether/open/unlisted"] = func(plugins.Request) (plugins.Response, error) {
		return plugins.Response{Status: 200, Body: json.RawMessage(`{"url":"https://unlisted.example/backup.m3u8"}`)}, nil
	}

	progStart := h.now.Add(-30 * time.Minute).Format(time.RFC3339)
	progEnd := h.now.Add(30 * time.Minute).Format(time.RFC3339)

	h.rt.routes["/ether/channels.json"] = func(_ plugins.Request) (plugins.Response, error) {
		return plugins.Response{
			Status: 200,
			Body: json.RawMessage(`{
				"channels": [
					{
						"id": "scifi-hd",
						"name": "Sci-Fi 24/7",
						"number": 42,
						"group": "Movies",
						"logo": "https://cdn.example/scifi.png",
						"adult": true,
						"streams": [
							{"id": "scifi-primary", "name": "Primary CDN"},
							{"openId": "scifi-backup", "name": "Backup Open"}
						]
					}
				]
			}`),
		}, nil
	}
	h.rt.routes["/ether/guide/scifi-hd.json"] = func(req plugins.Request) (plugins.Response, error) {
		if !strings.Contains(req.Path, "from=") || !strings.Contains(req.Path, "to=") {
			t.Fatalf("expected from and to query parameters on guide request, got %s", req.Path)
		}
		payload := map[string]any{
			"programmes": []map[string]any{
				{
					"title":   "Galactic Odyssey",
					"summary": "Deep space exploration.",
					"rating":  "TV-PG",
					"start":   progStart,
					"end":     progEnd,
				},
			},
		}
		raw, _ := json.Marshal(payload)
		return plugins.Response{Status: 200, Body: raw}, nil
	}

	src, err := h.tv.ImportSource(ctx, livetv.Source{
		Name:        "FAST Lineup",
		PlaylistURL: kindID,
	})
	if err != nil {
		t.Fatalf("ImportSource failed: %v", err)
	}
	if src.RefreshHours != 6 {
		t.Fatalf("expected RefreshHours=6 from plugin manifest refresh=6h, got %d", src.RefreshHours)
	}
	if src.ChannelCount != 1 {
		t.Fatalf("expected 1 imported channel, got %d", src.ChannelCount)
	}

	channels, err := h.tv.Channels(ctx)
	if err != nil {
		t.Fatalf("Channels failed: %v", err)
	}
	if len(channels) != 1 {
		t.Fatalf("expected 1 persisted channel, got %d", len(channels))
	}
	ch := channels[0]
	if ch.Name != "Sci-Fi 24/7" || ch.Number != "42" || ch.Group != "Movies" {
		t.Fatalf("unexpected channel metadata: %+v", ch)
	}
	if !ch.ProviderAdult {
		t.Fatal("expected imported channel to retain the plugin's adult classification")
	}
	if len(ch.StreamSources) != 2 {
		t.Fatalf("expected 2 stream sources, got %+v", ch.StreamSources)
	}
	if ch.StreamSources[0].URL != "plugin://"+rec.ID+"/stream/tv/scifi-primary" {
		t.Fatalf("unexpected primary stream URL: %s", ch.StreamSources[0].URL)
	}
	if ch.StreamSources[1].URL != "plugin://"+rec.ID+"/open/scifi-backup" {
		t.Fatalf("unexpected backup stream URL: %s", ch.StreamSources[1].URL)
	}
	if ch.StreamSources[0].AuthSourceID != src.ID || ch.StreamSources[1].AuthSourceID != src.ID {
		t.Fatalf("expected all plugin stream sources to carry AuthSourceID=%q, got %+v", src.ID, ch.StreamSources)
	}

	// Verify EPG guide programmes were imported and matched to the channel.
	owner := &core.User{ID: 1, IsOwner: true}
	progs, err := h.tv.Guide(ctx, owner, h.now.Add(-time.Hour), h.now.Add(time.Hour))
	if err != nil {
		t.Fatalf("Guide failed: %v", err)
	}
	if len(progs) != 1 || progs[0].ChannelID != ch.ID || progs[0].Item.Title != "Galactic Odyssey" {
		t.Fatalf("expected imported EPG programme on channel %s, got %+v", ch.ID, progs)
	}

	// Lazy tune-time stream resolution via /stream/tv/{id}.json and /ether/open/{id}.
	h.rt.routes["/stream/tv/scifi-primary.json"] = func(_ plugins.Request) (plugins.Response, error) {
		return plugins.Response{
			Status: 200,
			Body: json.RawMessage(`{
				"streams": [
					{
						"url": "https://stream.example/scifi/master.m3u8",
						"behaviorHints": {
							"proxyHeaders": {
								"request": {"X-Auth-Token": "tok-123"}
							}
						}
					}
				]
			}`),
		}, nil
	}
	h.rt.routes["/ether/open/scifi-backup"] = func(_ plugins.Request) (plugins.Response, error) {
		return plugins.Response{
			Status: 200,
			Body: json.RawMessage(`{
				"url": "https://backup.example/scifi/index.m3u8",
				"headers": {"Referer": "https://fast.example/"}
			}`),
		}, nil
	}

	u1, hdr1, err := h.tv.ResolveStreamSource(ctx, ch, ch.StreamSources[0])
	if err != nil {
		t.Fatalf("ResolveStreamSource primary failed: %v", err)
	}
	if u1 != "https://stream.example/scifi/master.m3u8" || hdr1.Get("X-Auth-Token") != "tok-123" {
		t.Fatalf("unexpected resolved primary stream: url=%q hdr=%v", u1, hdr1)
	}

	u2, hdr2, err := h.tv.ResolveStreamSource(ctx, ch, ch.StreamSources[1])
	if err != nil {
		t.Fatalf("ResolveStreamSource backup failed: %v", err)
	}
	if u2 != "https://backup.example/scifi/index.m3u8" || hdr2.Get("Referer") != "https://fast.example/" {
		t.Fatalf("unexpected resolved backup stream: url=%q hdr=%v", u2, hdr2)
	}

	direct := ch.StreamSources[0]
	direct.URL = "https://stream.example/scifi/master.m3u8"
	if raw, _, err := h.tv.ResolveStreamSource(ctx, ch, direct); err != nil || raw != direct.URL {
		t.Fatalf("declared direct stream: %q, %v", raw, err)
	}
	direct.URL = "https://unlisted.example/scifi/master.m3u8"
	if _, _, err := h.tv.ResolveStreamSource(ctx, ch, direct); !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("unlisted direct stream: %v", err)
	}
	lazy := ch.StreamSources[1]
	lazy.URL = "plugin://" + rec.ID + "/ether/open/unlisted"
	if _, _, err := h.tv.ResolveStreamSource(ctx, ch, lazy); !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("unlisted resolved stream: %v", err)
	}

	// Disabling unregisters the Live TV source kind; re-enabling restores it; removing deletes it.
	if err := h.mgr.SetEnabled(ctx, rec.ID, false); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.tv.KindRegistry().Lookup(kindID); ok {
		t.Fatal("expected Live TV SourceKind to be unregistered on disable")
	}
	if err := h.mgr.SetEnabled(ctx, rec.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.tv.KindRegistry().Lookup(kindID); !ok {
		t.Fatal("expected Live TV SourceKind to be re-registered on enable")
	}
	if err := h.mgr.Remove(ctx, rec.ID, false); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.tv.KindRegistry().Lookup(kindID); ok {
		t.Fatal("expected Live TV SourceKind to be unregistered on remove")
	}
}

func TestLiveTVHealthFailureOnOpenAndFetch(t *testing.T) {
	h := newLiveTVTestHarness(t)
	ctx := context.Background()

	rec := installLiveTVPlugin(t, h.mgr)
	kindID := extend.PluginID(rec.ID, "channels")

	h.rt.routes["/ether/channels.json"] = func(_ plugins.Request) (plugins.Response, error) {
		return plugins.Response{Status: 502, Body: json.RawMessage(`{"error":"bad gateway"}`)}, nil
	}
	if _, err := h.tv.ImportSource(ctx, livetv.Source{Name: "Broken", PlaylistURL: kindID}); err == nil {
		t.Fatal("expected ImportSource error when /ether/channels.json returns HTTP 502")
	}

	health, err := h.mgr.HealthOf(ctx, rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(health.Failures) != 1 || health.Status != "error" {
		t.Fatalf("expected 1 recorded health failure after 502, got %+v", health)
	}

	// Stream open failure also records a plugin health failure and returns core.ErrNotAvailable.
	h.rt.routes["/ether/open/broken-stream"] = func(_ plugins.Request) (plugins.Response, error) {
		return plugins.Response{Status: 500, Body: json.RawMessage(`{"error":"failed"}`)}, nil
	}
	_, _, err = h.tv.ResolveStreamSource(ctx, livetv.Channel{ID: "ch1"}, livetv.StreamSource{
		ID:  "s1",
		URL: "plugin://" + rec.ID + "/ether/open/broken-stream",
	})
	if !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("expected ErrNotAvailable on failed plugin stream open, got %v", err)
	}
	health, err = h.mgr.HealthOf(ctx, rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(health.Failures) != 2 {
		t.Fatalf("expected 2 recorded health failures, got %+v", health)
	}
}

func TestLiveTVHostedRefreshGetsGrantedLimitsWhileViewerAndHealthKeepRouteCaps(t *testing.T) {
	db := store.OpenTest(t)
	now := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)

	tv, err := livetv.New(livetv.Options{
		DB:  db,
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tv.Close() })

	eng := wasm.NewEngine(slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { _ = eng.Close() })

	mgr, err := plugins.New(plugins.Deps{
		DB:       db,
		Registry: extend.New(),
		Tools:    tools.NewCatalogue(),
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		IsLeader: func() bool { return true },
		Now:      func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	mgr.RegisterRuntime("hosted", plugins.HostedRuntimeFactory(eng))
	adapters.Attach(mgr, nil, nil, tv)

	var (
		mu       sync.Mutex
		observed = map[string]struct {
			Deadline       string `json:"deadline"`
			UnitBudget     int64  `json:"unitBudget"`
			HeaderDeadline string `json:"headerDeadline"`
		}{}
	)
	recordFromLogs := func(ctx context.Context, pluginID string) {
		for _, key := range []string{"channels", "guide", "stream", "open", "health"} {
			raw, ok, err := mgr.HostFor(pluginID).KVGet(ctx, "lim:"+key)
			if err != nil || !ok {
				continue
			}
			var v struct {
				Deadline       string `json:"deadline"`
				UnitBudget     int64  `json:"unitBudget"`
				HeaderDeadline string `json:"headerDeadline"`
			}
			if json.Unmarshal(raw, &v) == nil {
				mu.Lock()
				observed[key] = v
				mu.Unlock()
			}
		}
	}

	progStart := now.Add(-30 * time.Minute).Format(time.RFC3339)
	progEnd := now.Add(30 * time.Minute).Format(time.RFC3339)

	man := map[string]any{
		"id":      "community.livetv.sports",
		"version": "1.0.0",
		"name":    "Sports Live TV",
		"ether": map[string]any{
			"protocol": 1,
			"kind":     "livetv_source",
			"summary":  "Live sports channels and event guide",
			"runtime": map[string]any{
				"kind":  "hosted",
				"entry": "dist/plugin.js",
				"limits": map[string]any{
					"deadline":   "2h",
					"unitBudget": int64(5000000),
				},
			},
			"capabilities": []string{"livetv_channels"},
			"permissions":  map[string]any{"network": []string{"stream.example", "backup.example", "cdn.example"}},
			"contributes": map[string]any{
				"channels": map[string]any{
					"refresh": "2h",
					"test":    true,
				},
			},
		},
	}
	rawMan, err := json.Marshal(man)
	if err != nil {
		t.Fatal(err)
	}
	js := `
globalThis.handle = function(req) {
  const lim = ether.runtime.limits();
  const snap = JSON.stringify({
    deadline: lim.deadline,
    unitBudget: lim.unitBudget,
    headerDeadline: (req.headers && req.headers["X-Ether-Deadline"]) || "",
  });
  const p = req.path || "";
  if (p === "/ether/channels.json") {
    ether.kv.put("lim:channels", snap);
    return {
      status: 200,
      body: {
        channels: [{
          id: "sports-main",
          name: "Sports Main",
          number: 101,
          streams: [
            { id: "sports-stream", name: "Main Feed" },
            { openId: "sports-open", name: "Backup Feed" }
          ]
        }]
      }
    };
  }
  if (p.indexOf("/ether/guide/sports-main.json") === 0) {
    ether.kv.put("lim:guide", snap);
    return {
      status: 200,
      body: {
        programmes: [{
          title: "Championship Live",
          start: "` + progStart + `",
          end: "` + progEnd + `"
        }]
      }
    };
  }
  if (p === "/stream/tv/sports-stream.json") {
    ether.kv.put("lim:stream", snap);
    return { status: 200, body: { streams: [{ url: "https://cdn.example/live.m3u8" }] } };
  }
  if (p === "/ether/open/sports-open") {
    ether.kv.put("lim:open", snap);
    return { status: 200, body: { url: "https://cdn.example/backup.m3u8" } };
  }
  if (p === "/ether/health") {
    ether.kv.put("lim:health", snap);
    return { status: 200, body: { status: "ok" } };
  }
  return { status: 404, body: {} };
};
`
	ctx := context.Background()
	prev, err := mgr.PreviewInstall(ctx, plugins.Source{
		Kind:     "studio",
		Manifest: rawMan,
		Files:    map[string][]byte{"dist/plugin.js": []byte(js)},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := mgr.Install(ctx, prev, plugins.InstallOptions{AcceptAddedPermissions: true})
	if err != nil {
		t.Fatal(err)
	}

	kindID := extend.PluginID(rec.ID, "channels")
	if _, err := tv.ImportSource(ctx, livetv.Source{Name: "Sports", PlaylistURL: kindID}); err != nil {
		t.Fatalf("ImportSource: %v", err)
	}
	channels, err := tv.Channels(ctx)
	if err != nil || len(channels) != 1 {
		t.Fatalf("Channels: %v (%d)", err, len(channels))
	}
	ch := channels[0]
	for i, ss := range ch.StreamSources {
		if _, _, err := tv.ResolveStreamSource(ctx, ch, ss); err != nil {
			t.Fatalf("ResolveStreamSource[%d]: %v", i, err)
		}
	}
	if _, err := mgr.CheckHealth(ctx, rec.ID); err != nil {
		t.Fatalf("CheckHealth: %v", err)
	}

	recordFromLogs(ctx, rec.ID)

	for _, tc := range []struct {
		key      string
		deadline string
		units    int64
		wantHdr  time.Time
	}{
		{"channels", "2h0m0s", 5000000, now.Add(2 * time.Hour)},
		{"guide", "2h0m0s", 5000000, now.Add(2 * time.Hour)},
		{"stream", "10s", 100000, now.Add(10 * time.Second)},
		{"open", "3s", 30000, now.Add(3 * time.Second)},
		{"health", "5s", 5000000, now.Add(5 * time.Second)},
	} {
		got, ok := observed[tc.key]
		if !ok {
			t.Fatalf("missing observed limits for %s", tc.key)
		}
		if got.Deadline != tc.deadline || got.UnitBudget != tc.units {
			t.Fatalf("%s: got deadline=%q unitBudget=%d, want %q / %d", tc.key, got.Deadline, got.UnitBudget, tc.deadline, tc.units)
		}
		if got.HeaderDeadline != tc.wantHdr.UTC().Format(time.RFC3339) {
			t.Fatalf("%s: got X-Ether-Deadline=%q, want %q", tc.key, got.HeaderDeadline, tc.wantHdr.UTC().Format(time.RFC3339))
		}
	}
}

func TestLiveTVAdapterStreamRefGrantEnforcement(t *testing.T) {
	ctx := context.Background()
	h := newLiveTVTestHarness(t)
	man := map[string]any{
		"id":      "community.livetv.reader",
		"version": "1.0.0",
		"name":    "Live Events Reader",
		"ether": map[string]any{
			"protocol":     1,
			"kind":         "livetv_source",
			"summary":      "Uses granted IPTV sources",
			"capabilities": []string{"livetv_channels"},
			"runtime":      map[string]any{"kind": "hosted", "entry": "plugin.js"},
			"permissions":  map[string]any{"livetv": "read"},
			"contributes":  map[string]any{"channels": map[string]any{"refresh": "30m", "test": true}},
		},
	}
	raw, err := json.Marshal(man)
	if err != nil {
		t.Fatal(err)
	}
	preview, err := h.mgr.PreviewInstall(ctx, plugins.Source{
		Kind:     "studio",
		Manifest: raw,
		Files:    map[string][]byte{"plugin.js": []byte("// reader plugin")},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := h.mgr.Install(ctx, preview, plugins.InstallOptions{AcceptAddedPermissions: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.mgr.SetGrants(ctx, rec.ID, plugins.Grants{LiveTVSources: []string{"iptv-a"}}); err != nil {
		t.Fatal(err)
	}

	h.rt.routes["/ether/channels.json"] = func(plugins.Request) (plugins.Response, error) {
		return plugins.Response{
			Status: 200,
			Body: json.RawMessage(`{
				"channels": [
					{
						"id": "evt1",
						"name": "Match 1",
						"streams": [
							{"name": "Granted", "streamRef": "livetv-ref://iptv-a/ch:101", "priority": 0},
							{"name": "Ungranted", "streamRef": "livetv-ref://iptv-b/ch:202", "priority": 1}
						]
					},
					{
						"id": "evt2",
						"name": "Only Ungranted",
						"streams": [
							{"name": "Ungranted", "streamRef": "livetv-ref://iptv-b/ch:303", "priority": 0}
						]
					}
				]
			}`),
		}, nil
	}

	kindID := "plugin:" + rec.ID + "/channels"
	if _, err := h.tv.ImportSource(ctx, livetv.Source{Name: "Events", Kind: kindID, PlaylistURL: kindID}); err != nil {
		t.Fatalf("ImportSource: %v", err)
	}
	channels, err := h.tv.Channels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(channels) != 1 || channels[0].Name != "Match 1" {
		t.Fatalf("expected only Match 1 (evt2 dropped), got %+v", channels)
	}
	if len(channels[0].StreamSources) != 1 {
		t.Fatalf("expected only 1 granted streamSource, got %+v", channels[0].StreamSources)
	}
	ss := channels[0].StreamSources[0]
	if ss.URL != "livetv-ref://iptv-a/ch:101" || ss.AuthSourceID != "iptv-a" {
		t.Fatalf("unexpected stream source: %+v", ss)
	}
}

func TestLiveTVPluginChannelInheritsAdultFromRefAndBlocksAgeLimitedViewer(t *testing.T) {
	ctx := context.Background()
	h := newLiveTVTestHarness(t)

	iptvSrc, err := h.tv.ImportSource(ctx, livetv.Source{
		ID:        "iptv-adult",
		Name:      "Household IPTV",
		HideAdult: false,
		Playlist: strings.Join([]string{
			"#EXTM3U",
			`#EXTINF:-1 tvg-id="adult1" group-title="Adult",Adult Feed`,
			"http://provider.example/adult.ts",
			`#EXTINF:-1 tvg-id="reg1" group-title="General",Regular Feed`,
			"http://provider.example/regular.ts",
		}, "\n"),
	})
	if err != nil {
		t.Fatalf("ImportSource upstream: %v", err)
	}

	upstream, err := h.tv.SourceChannels(ctx, iptvSrc.ID)
	if err != nil {
		t.Fatal(err)
	}
	var adultCh, regularCh livetv.Channel
	for _, ch := range upstream {
		switch ch.Name {
		case "Adult Feed":
			adultCh = ch
		case "Regular Feed":
			regularCh = ch
		}
	}
	if adultCh.ID == "" || !adultCh.ProviderAdult {
		t.Fatalf("expected adult upstream channel with ProviderAdult=true, got %+v", adultCh)
	}
	if regularCh.ID == "" || regularCh.ProviderAdult {
		t.Fatalf("expected regular upstream channel with ProviderAdult=false, got %+v", regularCh)
	}

	man := map[string]any{
		"id":      "community.livetv.adultref",
		"version": "1.0.0",
		"name":    "Live Events Reader",
		"ether": map[string]any{
			"protocol":     1,
			"kind":         "livetv_source",
			"summary":      "Uses granted IPTV sources",
			"capabilities": []string{"livetv_channels"},
			"runtime":      map[string]any{"kind": "hosted", "entry": "plugin.js"},
			"permissions":  map[string]any{"livetv": "read"},
			"contributes":  map[string]any{"channels": map[string]any{"refresh": "30m", "test": true}},
		},
	}
	raw, err := json.Marshal(man)
	if err != nil {
		t.Fatal(err)
	}
	preview, err := h.mgr.PreviewInstall(ctx, plugins.Source{
		Kind:     "studio",
		Manifest: raw,
		Files:    map[string][]byte{"plugin.js": []byte("// adult ref reader")},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := h.mgr.Install(ctx, preview, plugins.InstallOptions{AcceptAddedPermissions: true})
	if err != nil {
		t.Fatal(err)
	}
	includeAdult := true
	if err := h.mgr.SetGrants(ctx, rec.ID, plugins.Grants{
		LiveTVSources:      []string{iptvSrc.ID},
		LiveTVIncludeAdult: &includeAdult,
	}); err != nil {
		t.Fatal(err)
	}

	h.rt.routes["/ether/channels.json"] = func(plugins.Request) (plugins.Response, error) {
		payload, err := json.Marshal(map[string]any{
			"channels": []map[string]any{
				{
					"id":     "late-night",
					"name":   "Late Night Relay",
					"number": 500,
					"group":  "Late Night",
					"streams": []map[string]any{
						{"name": "Relay", "streamRef": "livetv-ref://" + iptvSrc.ID + "/ch:" + adultCh.ID},
					},
				},
				{
					"id":     "switch-later",
					"name":   "Switch Later Relay",
					"number": 501,
					"group":  "General",
					"streams": []map[string]any{
						{"name": "Relay", "streamRef": "livetv-ref://" + iptvSrc.ID + "/ch:" + regularCh.ID},
					},
				},
			},
		})
		if err != nil {
			return plugins.Response{}, err
		}
		return plugins.Response{Status: 200, Body: payload}, nil
	}

	kindID := "plugin:" + rec.ID + "/channels"
	pluginSrc, err := h.tv.ImportSource(ctx, livetv.Source{Name: "Events", Kind: kindID, PlaylistURL: kindID})
	if err != nil {
		t.Fatalf("ImportSource plugin: %v", err)
	}
	pluginChannels, err := h.tv.SourceChannels(ctx, pluginSrc.ID)
	if err != nil {
		t.Fatal(err)
	}
	var pluginAdultCh, pluginLaterCh livetv.Channel
	for _, ch := range pluginChannels {
		switch ch.Name {
		case "Late Night Relay":
			pluginAdultCh = ch
		case "Switch Later Relay":
			pluginLaterCh = ch
		}
	}
	if pluginAdultCh.ID == "" || !pluginAdultCh.ProviderAdult {
		t.Fatalf("expected plugin channel referencing adult target to inherit ProviderAdult=true, got %+v", pluginAdultCh)
	}
	if pluginLaterCh.ID == "" || pluginLaterCh.ProviderAdult {
		t.Fatalf("expected plugin channel referencing regular target to start non-adult, got %+v", pluginLaterCh)
	}

	limited := &core.User{ID: 2, MaxContentRating: "TV-PG"}
	listed, err := h.tv.AllowedChannels(ctx, limited)
	if err != nil {
		t.Fatalf("AllowedChannels(limited): %v", err)
	}
	for _, ch := range listed {
		if ch.ID == pluginAdultCh.ID {
			t.Fatalf("age-limited viewer saw adult plugin channel in AllowedChannels: %+v", ch)
		}
	}
	byID, err := h.tv.AllowedChannelsForIDs(ctx, limited, []string{pluginAdultCh.ID})
	if err != nil || len(byID) != 0 {
		t.Fatalf("AllowedChannelsForIDs(limited) = %+v (%v), want empty", byID, err)
	}
	if _, err := h.tv.AllowedChannel(ctx, limited, pluginAdultCh.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("AllowedChannel(limited) err = %v, want ErrNotFound", err)
	}
	if _, err := h.tv.Tune(ctx, limited, pluginAdultCh.ID, core.ClientCaps{ClientID: "limited-1"}); !errors.Is(err, core.ErrUnauthorized) {
		t.Fatalf("Tune(limited) err = %v, want ErrUnauthorized", err)
	}

	unrestricted := &core.User{ID: 1}
	allowedOwner, err := h.tv.AllowedChannelsForIDs(ctx, unrestricted, []string{pluginAdultCh.ID})
	if err != nil || len(allowedOwner) != 1 || allowedOwner[0].ID != pluginAdultCh.ID {
		t.Fatalf("AllowedChannelsForIDs(unrestricted) = %+v (%v), want [%s]", allowedOwner, err, pluginAdultCh.ID)
	}
	resolved, _, err := h.tv.ResolveStreamSource(ctx, pluginAdultCh, pluginAdultCh.StreamSources[0])
	if err != nil || resolved != "http://provider.example/adult.ts" {
		t.Fatalf("ResolveStreamSource(adult relay) = (%q, %v), want adult URL", resolved, err)
	}

	// Regular target starts open, then becomes adult on refresh without refreshing the plugin channel.
	if u, _, err := h.tv.ResolveStreamSource(ctx, pluginLaterCh, pluginLaterCh.StreamSources[0]); err != nil || u != "http://provider.example/regular.ts" {
		t.Fatalf("ResolveStreamSource(regular relay) = (%q, %v), want regular URL", u, err)
	}
	if _, err := h.tv.ImportSource(ctx, livetv.Source{
		ID:        iptvSrc.ID,
		Name:      "Household IPTV",
		HideAdult: false,
		Playlist: strings.Join([]string{
			"#EXTM3U",
			`#EXTINF:-1 tvg-id="adult1" group-title="Adult",Adult Feed`,
			"http://provider.example/adult.ts",
			`#EXTINF:-1 tvg-id="reg1" group-title="Adult",Regular Feed`,
			"http://provider.example/regular.ts",
		}, "\n"),
	}); err != nil {
		t.Fatalf("ImportSource upstream reclassify: %v", err)
	}
	if _, _, err := h.tv.ResolveStreamSource(ctx, pluginLaterCh, pluginLaterCh.StreamSources[0]); !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("ResolveStreamSource(target turned adult) err = %v, want ErrNotAvailable", err)
	}
}

func TestLiveTVExcludedCatalogPrunedOnSetGrantsDisableAndRemove(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	tv, err := livetv.New(livetv.Options{DB: db, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tv.Close() })
	rt := &listChannelFakeRuntime{routes: map[string]func(plugins.Request) (plugins.Response, error){}}
	mgr, err := plugins.New(plugins.Deps{
		DB:       db,
		Registry: extend.New(),
		Tools:    tools.NewCatalogue(),
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		IsLeader: func() bool { return true },
		Now:      func() time.Time { return now },
		Backends: plugins.Backends{
			LiveTVPruneExcludedCatalogs: tv.PrunePluginExcludedCatalogs,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	mgr.RegisterRuntime("hosted", func(_ plugins.Installed) (plugins.Runtime, error) { return rt, nil })
	adapters.Attach(mgr, nil, nil, tv)

	man, err := json.Marshal(map[string]any{
		"id":      "community.live-events",
		"version": "1.0.0",
		"name":    "Live Events",
		"ether": map[string]any{
			"protocol":    1,
			"kind":        "livetv_source",
			"summary":     "Events",
			"runtime":     map[string]any{"kind": "hosted", "entry": "plugin.js"},
			"permissions": map[string]any{"livetv": "read"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	preview, err := mgr.PreviewInstall(ctx, plugins.Source{Kind: "studio", Manifest: man, Files: map[string][]byte{"plugin.js": []byte("// excl")}})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := mgr.Install(ctx, preview, plugins.InstallOptions{AcceptAddedPermissions: true})
	if err != nil {
		t.Fatal(err)
	}

	const srcID = "iptv-excl"
	playlist := strings.Join([]string{
		"#EXTM3U",
		`#EXTINF:-1 tvg-id="s1" group-title="Sports",Sports 1`,
		"http://provider.example/1.ts",
		`#EXTINF:-1 tvg-id="p1" group-title="PPV",PPV 1`,
		"http://provider.example/ppv.ts",
	}, "\n")
	countRows := func() int {
		t.Helper()
		var n int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM livetv_excluded_catalog WHERE source_id=?`, srcID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// Enable excluded grant -> refresh creates row.
	if err := mgr.SetGrants(ctx, rec.ID, plugins.Grants{
		LiveTVSources:         []string{srcID},
		LiveTVExcludedSources: []string{srcID},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tv.ImportSource(ctx, livetv.Source{ID: srcID, Name: "IPTV", ExcludeGroups: []string{"PPV"}, Playlist: playlist}); err != nil {
		t.Fatal(err)
	}
	if got := countRows(); got != 1 {
		t.Fatalf("expected 1 excluded catalog row, got %d", got)
	}

	// Taking back excluded switch deletes row immediately.
	if err := mgr.SetGrants(ctx, rec.ID, plugins.Grants{
		LiveTVSources:         []string{srcID},
		LiveTVExcludedSources: []string{},
	}); err != nil {
		t.Fatal(err)
	}
	if got := countRows(); got != 0 {
		t.Fatalf("expected row deleted after revoking excluded switch, got %d", got)
	}

	// Re-grant & re-import, then disable plugin -> row deleted immediately.
	if err := mgr.SetGrants(ctx, rec.ID, plugins.Grants{
		LiveTVSources:         []string{srcID},
		LiveTVExcludedSources: []string{srcID},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tv.ImportSource(ctx, livetv.Source{ID: srcID, Name: "IPTV", ExcludeGroups: []string{"PPV"}, Playlist: playlist}); err != nil {
		t.Fatal(err)
	}
	if got := countRows(); got != 1 {
		t.Fatalf("expected 1 excluded catalog row after re-import, got %d", got)
	}
	if err := mgr.SetEnabled(ctx, rec.ID, false); err != nil {
		t.Fatal(err)
	}
	if got := countRows(); got != 0 {
		t.Fatalf("expected row deleted after disabling plugin, got %d", got)
	}

	// Re-enable & re-import, then remove plugin -> row deleted immediately.
	if err := mgr.SetEnabled(ctx, rec.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := tv.ImportSource(ctx, livetv.Source{ID: srcID, Name: "IPTV", ExcludeGroups: []string{"PPV"}, Playlist: playlist}); err != nil {
		t.Fatal(err)
	}
	if got := countRows(); got != 1 {
		t.Fatalf("expected 1 excluded catalog row before remove, got %d", got)
	}
	if err := mgr.Remove(ctx, rec.ID, false); err != nil {
		t.Fatal(err)
	}
	if got := countRows(); got != 0 {
		t.Fatalf("expected row deleted after removing plugin, got %d", got)
	}
}

type countingAdapterSealer struct {
	opens        atomic.Int64
	failNextOpen atomic.Bool
}

func (c *countingAdapterSealer) SealField(plain string, context ...string) (string, error) {
	return "sealed:" + base64.StdEncoding.EncodeToString([]byte(strings.Join(context, "|")+"\n"+plain)), nil
}

func (c *countingAdapterSealer) OpenField(stored string, context ...string) (string, bool, error) {
	if len(context) > 0 && context[0] == "livetv_excluded_catalog" {
		c.opens.Add(1)
		if c.failNextOpen.CompareAndSwap(true, false) {
			return "", false, errors.New("transient excluded catalog read failure")
		}
	}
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

func TestLiveTVPluginFetchOpensExcludedCatalogOnceForManyRefs(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	sealer := &countingAdapterSealer{}
	tv, err := livetv.New(livetv.Options{DB: db, Sealer: sealer, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tv.Close() })
	rt := &listChannelFakeRuntime{routes: map[string]func(plugins.Request) (plugins.Response, error){}}
	mgr, err := plugins.New(plugins.Deps{
		DB:       db,
		Registry: extend.New(),
		Tools:    tools.NewCatalogue(),
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		IsLeader: func() bool { return true },
		Now:      func() time.Time { return now },
		Backends: plugins.Backends{
			LiveTVPruneExcludedCatalogs: tv.PrunePluginExcludedCatalogs,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	mgr.RegisterRuntime("hosted", func(_ plugins.Installed) (plugins.Runtime, error) { return rt, nil })
	adapters.Attach(mgr, nil, nil, tv)

	man, err := json.Marshal(map[string]any{
		"id":      "community.live-events",
		"version": "1.0.0",
		"name":    "Live Events",
		"ether": map[string]any{
			"protocol":     1,
			"kind":         "livetv_source",
			"summary":      "Events",
			"capabilities": []string{"livetv_channels"},
			"runtime":      map[string]any{"kind": "hosted", "entry": "plugin.js"},
			"permissions":  map[string]any{"livetv": "read"},
			"contributes": map[string]any{
				"channels": map[string]any{"refresh": "6h", "test": true},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	preview, err := mgr.PreviewInstall(ctx, plugins.Source{Kind: "studio", Manifest: man, Files: map[string][]byte{"plugin.js": []byte("// fetch")}})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := mgr.Install(ctx, preview, plugins.InstallOptions{AcceptAddedPermissions: true})
	if err != nil {
		t.Fatal(err)
	}

	const srcID = "iptv-many"
	includeAdult := true
	if err := mgr.SetGrants(ctx, rec.ID, plugins.Grants{
		LiveTVSources:         []string{srcID},
		LiveTVExcludedSources: []string{srcID},
		LiveTVIncludeAdult:    &includeAdult,
	}); err != nil {
		t.Fatal(err)
	}

	// Verify AnyPluginNeedsLiveTVExcluded returns an error on cancelled context
	// rather than masking it as (false, nil).
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if needed, err := mgr.AnyPluginNeedsLiveTVExcluded(cancelledCtx, srcID); err == nil || needed {
		t.Fatalf("expected (false, err) on cancelled context, got (%v, %v)", needed, err)
	}

	var sb strings.Builder
	sb.WriteString("#EXTM3U\n")
	sb.WriteString("#EXTINF:-1 tvg-id=\"s1\" group-title=\"Sports\",Sports 1\nhttp://provider.example/live/1.ts\n")
	for i := 1; i <= 95; i++ {
		fmt.Fprintf(&sb, "#EXTINF:-1 tvg-id=\"ppv%d\" group-title=\"PPV Events\",PPV Event %d\nhttp://provider.example/ppv/%d.ts\n", i, i, i)
	}
	for i := 1; i <= 5; i++ {
		fmt.Fprintf(&sb, "#EXTINF:-1 tvg-id=\"ad%d\" group-title=\"Adult PPV\",Adult %d\nhttp://provider.example/adult/%d.ts\n", i, i, i)
	}
	if _, err := tv.ImportSource(ctx, livetv.Source{
		ID:            srcID,
		Name:          "IPTV Many",
		ExcludeGroups: []string{"PPV Events", "Adult PPV"},
		Playlist:      sb.String(),
	}); err != nil {
		t.Fatal(err)
	}

	page, err := tv.PluginSourceChannels(ctx, srcID, true, true, livetv.PluginChannelsOptions{IncludeExcluded: true, Limit: 200})
	if err != nil {
		t.Fatal(err)
	}
	var excl []livetv.PluginChannelInfo
	for _, ch := range page.Channels {
		if ch.Excluded {
			excl = append(excl, ch)
		}
	}
	if len(excl) < 60 {
		t.Fatalf("expected at least 60 excluded channels, got %d", len(excl))
	}
	// Reset open counter after listing, then expire/drop the service instance cache
	// via a second ImportSource? Simpler: create a fresh Service on the same DB.
	sealer2 := &countingAdapterSealer{}
	tv2, err := livetv.New(livetv.Options{DB: db, Sealer: sealer2, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tv2.Close() })
	adapters.Attach(mgr, nil, nil, tv2)

	// Build 60 plugin channels covering all 5 adult entries + 55 non-adult entries,
	// with 2 streams on the first 10 channels (70 total livetv-ref:// checks).
	wantAdult := map[string]bool{}
	var chosen []livetv.PluginChannelInfo
	for _, ch := range excl {
		if ch.Adult && len(chosen) < 5 {
			chosen = append(chosen, ch)
		}
	}
	for _, ch := range excl {
		if len(chosen) >= 60 {
			break
		}
		if !ch.Adult {
			chosen = append(chosen, ch)
		}
	}
	rawChannels := make([]map[string]any, 0, len(chosen))
	for i, ch := range chosen {
		rawID := fmt.Sprintf("ev-%d", i+1)
		wantAdult[ch.Name] = ch.Adult
		streams := []map[string]any{{"id": rawID + "-a", "name": "Primary", "url": ch.StreamRef}}
		if i < 10 {
			streams = append(streams, map[string]any{"id": rawID + "-b", "name": "Backup", "url": ch.StreamRef})
		}
		rawChannels = append(rawChannels, map[string]any{
			"id":         rawID,
			"name":       ch.Name,
			"group":      "Live Events",
			"streams":    streams,
			"programmes": []map[string]any{},
		})
	}
	payload, err := json.Marshal(map[string]any{"channels": rawChannels})
	if err != nil {
		t.Fatal(err)
	}
	rt.routes["/ether/channels.json"] = func(_ plugins.Request) (plugins.Response, error) {
		return plugins.Response{Status: 200, Body: payload}, nil
	}

	pluginKind := extend.PluginID(rec.ID, "channels")
	pluginSrc, err := tv2.ImportSource(ctx, livetv.Source{
		ID:   "plugin-many-refs",
		Name: "Plugin Many Refs",
		Kind: pluginKind,
	})
	if err != nil {
		t.Fatal(err)
	}
	imported, err := tv2.SourceChannels(ctx, pluginSrc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(imported) != 60 {
		t.Fatalf("expected 60 imported plugin channels, got %d", len(imported))
	}
	adultCount := 0
	for _, ch := range imported {
		if ch.ProviderAdult != wantAdult[ch.Name] {
			t.Fatalf("channel %q ProviderAdult=%v, want %v", ch.Name, ch.ProviderAdult, wantAdult[ch.Name])
		}
		if ch.ProviderAdult {
			adultCount++
		}
	}
	if adultCount != 5 {
		t.Fatalf("expected 5 adult plugin channels propagated, got %d", adultCount)
	}
	if got := sealer2.opens.Load(); got != 1 {
		t.Fatalf("expected excluded catalog opened exactly once across 60 channels / 70 refs, got %d", got)
	}
}

func TestLiveTVPluginFetchReadErrorPreservesPreviousChannelsAndAdultMarks(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	sealer := &countingAdapterSealer{}
	tv, err := livetv.New(livetv.Options{DB: db, Sealer: sealer, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tv.Close() })
	rt := &listChannelFakeRuntime{routes: map[string]func(plugins.Request) (plugins.Response, error){}}
	mgr, err := plugins.New(plugins.Deps{
		DB:       db,
		Registry: extend.New(),
		Tools:    tools.NewCatalogue(),
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		IsLeader: func() bool { return true },
		Now:      func() time.Time { return now },
		Backends: plugins.Backends{
			LiveTVPruneExcludedCatalogs: tv.PrunePluginExcludedCatalogs,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	mgr.RegisterRuntime("hosted", func(_ plugins.Installed) (plugins.Runtime, error) { return rt, nil })
	adapters.Attach(mgr, nil, nil, tv)

	man, err := json.Marshal(map[string]any{
		"id":      "community.live-events",
		"version": "1.0.0",
		"name":    "Live Events",
		"ether": map[string]any{
			"protocol":     1,
			"kind":         "livetv_source",
			"summary":      "Events",
			"capabilities": []string{"livetv_channels"},
			"runtime":      map[string]any{"kind": "hosted", "entry": "plugin.js"},
			"permissions":  map[string]any{"livetv": "read"},
			"contributes": map[string]any{
				"channels": map[string]any{"refresh": "6h", "test": true},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	preview, err := mgr.PreviewInstall(ctx, plugins.Source{Kind: "studio", Manifest: man, Files: map[string][]byte{"plugin.js": []byte("// err-preserve")}})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := mgr.Install(ctx, preview, plugins.InstallOptions{AcceptAddedPermissions: true})
	if err != nil {
		t.Fatal(err)
	}

	const srcID = "iptv-err-preserve"
	includeAdult := true
	if err := mgr.SetGrants(ctx, rec.ID, plugins.Grants{
		LiveTVSources:         []string{srcID},
		LiveTVExcludedSources: []string{srcID},
		LiveTVIncludeAdult:    &includeAdult,
	}); err != nil {
		t.Fatal(err)
	}

	playlist := strings.Join([]string{
		"#EXTM3U",
		`#EXTINF:-1 tvg-id="s1" group-title="Sports",Sports 1`,
		"http://provider.example/live/1.ts",
		`#EXTINF:-1 tvg-id="p1" group-title="PPV Events",PPV Main`,
		"http://provider.example/ppv/1.ts",
		`#EXTINF:-1 tvg-id="a1" group-title="Adult PPV",Late Channel`,
		"http://provider.example/adult/1.ts",
	}, "\n")
	if _, err := tv.ImportSource(ctx, livetv.Source{
		ID:            srcID,
		Name:          "IPTV Preserve",
		ExcludeGroups: []string{"PPV Events", "Adult PPV"},
		Playlist:      playlist,
	}); err != nil {
		t.Fatal(err)
	}
	page, err := tv.PluginSourceChannels(ctx, srcID, true, true, livetv.PluginChannelsOptions{IncludeExcluded: true})
	if err != nil {
		t.Fatal(err)
	}
	var ppvRef, adultRef string
	for _, ch := range page.Channels {
		if ch.Name == "PPV Main" {
			ppvRef = ch.StreamRef
		}
		if ch.Name == "Late Channel" {
			adultRef = ch.StreamRef
		}
	}
	if ppvRef == "" || adultRef == "" {
		t.Fatalf("expected both excluded refs, got %+v", page.Channels)
	}

	payload, err := json.Marshal(map[string]any{
		"channels": []map[string]any{
			{"id": "ev-ppv", "name": "PPV Main", "group": "Live Events", "streams": []map[string]any{{"id": "s-ppv", "url": ppvRef}}, "programmes": []map[string]any{}},
			{"id": "ev-late", "name": "Late Channel", "group": "Live Events", "streams": []map[string]any{{"id": "s-late", "url": adultRef}}, "programmes": []map[string]any{}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	rt.routes["/ether/channels.json"] = func(_ plugins.Request) (plugins.Response, error) {
		return plugins.Response{Status: 200, Body: payload}, nil
	}

	pluginKind := extend.PluginID(rec.ID, "channels")
	pluginSrc, err := tv.ImportSource(ctx, livetv.Source{
		ID:   "plugin-err-preserve",
		Name: "Plugin Preserve",
		Kind: pluginKind,
	})
	if err != nil {
		t.Fatal(err)
	}
	checkMarks := func(svc *livetv.Service, label string) {
		t.Helper()
		chs, err := svc.SourceChannels(ctx, pluginSrc.ID)
		if err != nil {
			t.Fatalf("%s: SourceChannels: %v", label, err)
		}
		if len(chs) != 2 {
			t.Fatalf("%s: expected 2 channels, got %d", label, len(chs))
		}
		got := map[string]bool{}
		for _, ch := range chs {
			got[ch.Name] = ch.ProviderAdult
		}
		if got["PPV Main"] || !got["Late Channel"] {
			t.Fatalf("%s: unexpected ProviderAdult marks: %+v", label, got)
		}
	}
	checkMarks(tv, "initial")

	// Fresh Service on same DB whose first excluded catalog open fails:
	// Fetch must fail and leave previously imported channels and marks intact.
	sealer2 := &countingAdapterSealer{}
	sealer2.failNextOpen.Store(true)
	tv2, err := livetv.New(livetv.Options{DB: db, Sealer: sealer2, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tv2.Close() })
	adapters.Attach(mgr, nil, nil, tv2)

	if _, err := tv2.ImportSource(ctx, livetv.Source{
		ID:   pluginSrc.ID,
		Name: "Plugin Preserve",
		Kind: pluginKind,
	}); err == nil {
		t.Fatal("expected ImportSource to fail when excluded catalog open fails during Fetch")
	}
	checkMarks(tv2, "after failed fetch")

	// Subsequent fetch succeeds and keeps the exact same marks.
	if _, err := tv2.ImportSource(ctx, livetv.Source{
		ID:   pluginSrc.ID,
		Name: "Plugin Preserve",
		Kind: pluginKind,
	}); err != nil {
		t.Fatalf("expected retry ImportSource to succeed, got %v", err)
	}
	checkMarks(tv2, "after retry fetch")
}
