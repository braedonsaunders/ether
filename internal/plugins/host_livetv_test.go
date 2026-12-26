package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func installLiveTVReaderPlugin(t *testing.T, env *testEnv, id string, withPerm bool) Record {
	t.Helper()
	perms := map[string]any{}
	if withPerm {
		perms["livetv"] = "read"
	}
	man := map[string]any{
		"id":      id,
		"version": "1.0.0",
		"name":    "LiveTV Reader",
		"ether": map[string]any{
			"protocol":     1,
			"kind":         "livetv_source",
			"summary":      "Reads granted IPTV sources",
			"capabilities": []string{"livetv_channels"},
			"runtime":      map[string]any{"kind": "hosted", "entry": "src/plugin.js"},
			"permissions":  perms,
			"contributes":  map[string]any{"channels": map[string]any{"refresh": "30m", "test": true}},
		},
	}
	raw, err := json.Marshal(man)
	if err != nil {
		t.Fatal(err)
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if err := m.Validate(); err != nil {
		t.Fatalf("m.Validate: %v", err)
	}
	rec := Record{
		ID:          id,
		Name:        "LiveTV Reader",
		Version:     "1.0.0",
		Enabled:     true,
		SourceKind:  "test",
		Manifest:    m,
		ManifestRaw: raw,
	}
	if err := env.m.store.upsert(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	return rec
}

func TestHostLiveTVPermissionGrantsRevocationAndSanitization(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t)
	env.m.deps.Backends.LiveTVSources = func(_ context.Context, ids []string, _ []string, _ bool) ([]GrantedLiveTVSource, error) {
		out := make([]GrantedLiveTVSource, 0, len(ids)+1)
		for _, id := range ids {
			out = append(out, GrantedLiveTVSource{ID: id, Name: "Source " + id, Kind: "xtream", ChannelCount: 2})
		}
		// Defense-in-depth: backend returning an extra ungranted source must be filtered out.
		out = append(out, GrantedLiveTVSource{ID: "ungranted-extra", Name: "Secret", Kind: "xtream", ChannelCount: 99})
		return out, nil
	}
	env.m.deps.Backends.LiveTVChannels = func(_ context.Context, sourceID string, includeAdult bool, includeExcluded bool, opts LiveTVChannelsOptions) (LiveTVChannelsPage, error) {
		if !includeExcluded && opts.IncludeExcluded {
			t.Fatalf("host must clear opts.IncludeExcluded when source is not granted excluded access")
		}
		return LiveTVChannelsPage{
			Channels: []GrantedLiveTVChannel{
				{
					ID:        "ch1",
					SourceID:  sourceID,
					Name:      "Sports HD",
					Group:     "Sports",
					Logo:      "https://user:pass@cdn.example.com/logo.png?token=secret&w=200",
					Enabled:   true,
					Adult:     includeAdult,
					Excluded:  includeExcluded && opts.IncludeExcluded,
					StreamRef: "livetv-ref://" + sourceID + "/ch:101",
				},
				{
					// Raw HTTP URL instead of livetv-ref:// must be dropped.
					ID:        "bad-url",
					SourceID:  sourceID,
					Name:      "Leak",
					Enabled:   true,
					StreamRef: "https://provider.example/live/alice/pw/999.ts",
				},
				{
					// Mismatched sourceID must be dropped.
					ID:        "bad-src",
					SourceID:  "other",
					Name:      "Other",
					Enabled:   true,
					StreamRef: "livetv-ref://other/ch:202",
				},
			},
		}, nil
	}

	// Plugin without permissions.livetv is denied.
	noPerm := installLiveTVReaderPlugin(t, env, "community.noperm", false)
	if _, err := env.m.HostFor(noPerm.ID).LiveTVSources(ctx); !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("expected ErrPermissionDenied without permission, got %v", err)
	}
	if env.m.AllowsLiveTVSource(ctx, noPerm.ID, "src-a") {
		t.Fatal("AllowsLiveTVSource must be false without permissions.livetv")
	}

	// Plugin with permissions.livetv: "read" but no granted sources returns empty slice.
	rec := installLiveTVReaderPlugin(t, env, "community.reader", true)
	h := env.m.HostFor(rec.ID)
	sources, err := h.LiveTVSources(ctx)
	if err != nil {
		t.Fatalf("LiveTVSources with no grants: %v", err)
	}
	if len(sources) != 0 {
		t.Fatalf("expected 0 sources before grant, got %+v", sources)
	}
	if _, err := h.LiveTVChannels(ctx, "src-a", LiveTVChannelsOptions{}); !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("expected ErrPermissionDenied for ungranted source, got %v", err)
	}

	// Grant src-a (with whitespace and duplicate to test normalization).
	if err := env.m.SetGrants(ctx, rec.ID, Grants{LiveTVSources: []string{" src-a ", "src-a", ""}}); err != nil {
		t.Fatal(err)
	}
	saved, err := env.m.GrantsOf(ctx, rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved.LiveTVSources) != 1 || saved.LiveTVSources[0] != "src-a" {
		t.Fatalf("expected normalized grant [src-a], got %+v", saved.LiveTVSources)
	}
	if !env.m.AllowsLiveTVSource(ctx, rec.ID, "src-a") {
		t.Fatal("expected AllowsLiveTVSource(src-a) == true")
	}
	if env.m.AllowsLiveTVSource(ctx, rec.ID, "src-b") {
		t.Fatal("expected AllowsLiveTVSource(src-b) == false")
	}

	// Route gating: LiveTVSources allowed on owner/options/view/live/sync/test/configure routes, denied on client routes.
	for _, p := range []string{
		"/ether/options/selectedGroups?q=sp",
		"/ether/view/overview",
		"/ether/v1/live/events/events",
		"/ether/channels.json",
		"/ether/test",
		"/ether/configure",
	} {
		if _, err := h.LiveTVSources(WithCallContext(ctx, p, "")); err != nil {
			t.Fatalf("expected LiveTVSources allowed on %q, got %v", p, err)
		}
	}
	for _, p := range []string{"/stream/tv/123.json", "/ether/v1/frontend/browse", "/ether/health"} {
		if _, err := h.LiveTVSources(WithCallContext(ctx, p, "")); !errors.Is(err, ErrPermissionDenied) {
			t.Fatalf("expected LiveTVSources denied on %q, got %v", p, err)
		}
	}

	// Route gating: LiveTVChannels allowed on sync/live/test/job routes, denied on options/view/client routes.
	for _, p := range []string{
		"/ether/channels.json",
		"/ether/v1/live/events/events",
		"/ether/test",
		"/ether/job/sync",
	} {
		if _, err := h.LiveTVChannels(WithCallContext(ctx, p, ""), "src-a", LiveTVChannelsOptions{}); err != nil {
			t.Fatalf("expected LiveTVChannels allowed on %q, got %v", p, err)
		}
	}
	for _, p := range []string{"/ether/options/selectedGroups", "/ether/view/overview", "/stream/tv/123.json"} {
		if _, err := h.LiveTVChannels(WithCallContext(ctx, p, ""), "src-a", LiveTVChannelsOptions{}); !errors.Is(err, ErrPermissionDenied) {
			t.Fatalf("expected LiveTVChannels denied on %q, got %v", p, err)
		}
	}

	// Non-client call returns only granted source and sanitized channels.
	sources, err = h.LiveTVSources(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(sources) != 1 || sources[0].ID != "src-a" {
		t.Fatalf("expected only [src-a], got %+v", sources)
	}
	page, err := h.LiveTVChannels(ctx, "src-a", LiveTVChannelsOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Channels) != 1 {
		t.Fatalf("expected 1 sanitized channel, got %+v", page)
	}
	if page.Channels[0].StreamRef != "livetv-ref://src-a/ch:101" {
		t.Fatalf("unexpected streamRef: %q", page.Channels[0].StreamRef)
	}
	if strings.Contains(page.Channels[0].Logo, "user") || strings.Contains(page.Channels[0].Logo, "pass") || strings.Contains(page.Channels[0].Logo, "token") || strings.Contains(page.Channels[0].Logo, "secret") {
		t.Fatalf("logo leaked credentials: %q", page.Channels[0].Logo)
	}
	if !strings.Contains(page.Channels[0].Logo, "w=200") {
		t.Fatalf("expected non-sensitive logo query param preserved, got %q", page.Channels[0].Logo)
	}
	// Owner adult grant propagates to backend and LiveTVGrantFor.
	adultTrue := true
	if err := env.m.SetGrants(ctx, rec.ID, Grants{LiveTVSources: []string{"src-a"}, LiveTVIncludeAdult: &adultTrue}); err != nil {
		t.Fatal(err)
	}
	if allowed, incAdult, incExcl := env.m.LiveTVGrantFor(ctx, rec.ID, "src-a"); !allowed || !incAdult || incExcl {
		t.Fatalf("expected LiveTVGrantFor = (true, true, false), got (%v, %v, %v)", allowed, incAdult, incExcl)
	}
	adultPage, err := h.LiveTVChannels(ctx, "src-a", LiveTVChannelsOptions{IncludeExcluded: true})
	if err != nil || len(adultPage.Channels) != 1 || !adultPage.Channels[0].Adult || adultPage.Channels[0].Excluded {
		t.Fatalf("expected includeAdult=true and excluded forced off, got %+v (%v)", adultPage, err)
	}
	// Enabling per-source excluded switch grants excluded access only for that source.
	if err := env.m.SetGrants(ctx, rec.ID, Grants{
		LiveTVSources:         []string{"src-a"},
		LiveTVExcludedSources: []string{"src-a", "src-ungranted"},
		LiveTVIncludeAdult:    &adultTrue,
	}); err != nil {
		t.Fatal(err)
	}
	if saved, err := env.m.GrantsOf(ctx, rec.ID); err != nil || len(saved.LiveTVExcludedSources) != 1 || saved.LiveTVExcludedSources[0] != "src-a" {
		t.Fatalf("expected LiveTVExcludedSources intersected to [src-a], got %+v (%v)", saved.LiveTVExcludedSources, err)
	}
	if allowed, incAdult, incExcl := env.m.LiveTVGrantFor(ctx, rec.ID, "src-a"); !allowed || !incAdult || !incExcl {
		t.Fatalf("expected LiveTVGrantFor = (true, true, true), got (%v, %v, %v)", allowed, incAdult, incExcl)
	}
	exclPage, err := h.LiveTVChannels(ctx, "src-a", LiveTVChannelsOptions{IncludeExcluded: true})
	if err != nil || len(exclPage.Channels) != 1 || !exclPage.Channels[0].Excluded {
		t.Fatalf("expected includeExcluded propagated when granted, got %+v (%v)", exclPage, err)
	}

	// Revoking "livetv" immediately denies both host calls and AllowsLiveTVSource.
	if err := env.m.SetGrants(ctx, rec.ID, Grants{LiveTVSources: []string{"src-a"}, Revoked: []string{"livetv"}}); err != nil {
		t.Fatal(err)
	}
	if env.m.AllowsLiveTVSource(ctx, rec.ID, "src-a") {
		t.Fatal("expected AllowsLiveTVSource == false after revoke")
	}
	if _, err := h.LiveTVSources(ctx); !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("expected ErrPermissionDenied after revoke, got %v", err)
	}

	// PermissionSheet and PermissionDiff include the plain-language line.
	lines, _, _ := PermissionSheet(rec.Manifest)
	foundLine := false
	for _, l := range lines {
		if l == "Reads IPTV channels from sources you choose" {
			foundLine = true
		}
	}
	if !foundLine {
		t.Fatalf("PermissionSheet missing livetv line: %+v", lines)
	}
	diff := PermissionDiff(noPerm.Manifest, rec.Manifest)
	foundDiff := false
	for _, l := range diff {
		if l == "Reads IPTV channels from sources you choose" {
			foundDiff = true
		}
	}
	if !foundDiff {
		t.Fatalf("PermissionDiff missing livetv line: %+v", diff)
	}
}

func TestSanitizeLiveTVLogoURL(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"file:///etc/passwd", ""},
		{"javascript:alert(1)", ""},
		{"https://alice:secret@cdn.example.com/a.png?password=123&auth=tok&size=sm", "https://cdn.example.com/a.png?size=sm"},
		{"http://cdn.example.com/icon.png", "http://cdn.example.com/icon.png"},
	}
	for _, tc := range cases {
		if got := sanitizeLiveTVLogoURL(tc.in); got != tc.want {
			t.Errorf("sanitizeLiveTVLogoURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestHostedHostLiveTVDispatch(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t)
	env.m.deps.Backends.LiveTVSources = func(_ context.Context, ids []string, _ []string, _ bool) ([]GrantedLiveTVSource, error) {
		return []GrantedLiveTVSource{{ID: ids[0], Name: "Granted Src", Kind: "xtream", ChannelCount: 1}}, nil
	}
	env.m.deps.Backends.LiveTVChannels = func(_ context.Context, sourceID string, _ bool, _ bool, opts LiveTVChannelsOptions) (LiveTVChannelsPage, error) {
		if opts.Limit != 50 || opts.Cursor != "c0" || len(opts.Groups) != 1 || opts.Groups[0] != "Sports" {
			t.Fatalf("unexpected opts: %+v", opts)
		}
		return LiveTVChannelsPage{
			Channels: []GrantedLiveTVChannel{{
				ID:        "c1",
				SourceID:  sourceID,
				Name:      "Game 1",
				Enabled:   true,
				StreamRef: "livetv-ref://" + sourceID + "/ch:777",
			}},
			NextCursor: "c1",
			Truncated:  true,
		}, nil
	}
	rec := installLiveTVReaderPlugin(t, env, "community.wasm-reader", true)
	if err := env.m.SetGrants(ctx, rec.ID, Grants{LiveTVSources: []string{"src-1"}}); err != nil {
		t.Fatal(err)
	}
	bridge := hostBridge{h: env.m.HostFor(rec.ID)}
	rawSrc, err := bridge.CallHost(ctx, "livetv.sources", json.RawMessage(`[]`))
	if err != nil {
		t.Fatalf("livetv.sources: %v", err)
	}
	var sources []GrantedLiveTVSource
	if err := json.Unmarshal(rawSrc, &sources); err != nil || len(sources) != 1 || sources[0].ID != "src-1" {
		t.Fatalf("unexpected livetv.sources result: %s (%v)", rawSrc, err)
	}
	rawCh, err := bridge.CallHost(ctx, "livetv.channels", json.RawMessage(`["src-1",{"groups":["Sports"],"limit":50,"cursor":"c0"}]`))
	if err != nil {
		t.Fatalf("livetv.channels: %v", err)
	}
	var page LiveTVChannelsPage
	if err := json.Unmarshal(rawCh, &page); err != nil || len(page.Channels) != 1 || page.Channels[0].StreamRef != "livetv-ref://src-1/ch:777" || !page.Truncated || page.NextCursor != "c1" {
		t.Fatalf("unexpected livetv.channels result: %s (%v)", rawCh, err)
	}
	if _, err := bridge.CallHost(ctx, "livetv.channels", json.RawMessage(`["src-1","not-an-object"]`)); err == nil {
		t.Fatal("expected fault on invalid livetv.channels options")
	}
}
