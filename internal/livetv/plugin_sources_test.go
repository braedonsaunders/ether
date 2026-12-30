package livetv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestLiveTVRefParseAndFormat(t *testing.T) {
	ref := FormatLiveTVRefURL("src-1", "ch:4201")
	sid, eid, ok := ParseLiveTVRefURL(ref)
	if !ok || sid != "src-1" || eid != "ch:4201" {
		t.Fatalf("ParseLiveTVRefURL(%q) = (%q, %q, %v)", ref, sid, eid, ok)
	}

	for _, bad := range []string{
		"",
		"http://src-1/ch:1",
		"livetv-ref://user:pass@src-1/ch:1",
		"livetv-ref://src-1/ch:1?foo=bar",
		"livetv-ref://src-1/ch:1#frag",
		"livetv-ref://src-1/xt:1234",
		"livetv-ref://src-1/m3u:abcdef",
		"livetv-ref://src-1/bad:1",
		"livetv-ref://src-1/ch:",
		"livetv-ref://src-1/a/b",
	} {
		if _, _, ok := ParseLiveTVRefURL(bad); ok {
			t.Errorf("ParseLiveTVRefURL(%q) unexpectedly succeeded", bad)
		}
	}
}

func insertPluginOwnedSource(t *testing.T, s *Service, id string, disabled bool) Source {
	t.Helper()
	src := Source{
		ID:          id,
		Name:        "Plugin " + id,
		Kind:        "plugin:community.live-events/channels",
		PlaylistURL: "plugin:community.live-events/channels",
		Disabled:    disabled,
	}
	b, err := s.encodeSource(src)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.o.DB.ExecContext(context.Background(), `INSERT INTO livetv_sources (id, data) VALUES (?, ?)`, src.ID, b); err != nil {
		t.Fatal(err)
	}
	s.forgetSourceAuth(src.ID)
	return src
}

func savePluginTestChannel(t *testing.T, s *Service, ch Channel) Channel {
	t.Helper()
	if _, err := s.SaveChannel(context.Background(), ch); err != nil {
		t.Fatalf("SaveChannel(%s): %v", ch.ID, err)
	}
	got, err := s.Channel(context.Background(), ch.ID)
	if err != nil {
		t.Fatalf("Channel(%s): %v", ch.ID, err)
	}
	return got
}

func TestPluginSourcesAndPagination(t *testing.T) {
	ctx := context.Background()
	var playlistHost string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, strings.Join([]string{
			"#EXTM3U",
			`#EXTINF:-1 tvg-id="c1" tvg-logo="` + playlistHost + `/secret-user/secret-pass/logo.png" group-title="Sports",Sports One`,
			"http://provider.example/secret-user/secret-pass/101.ts",
			`#EXTINF:-1 tvg-id="c2" tvg-logo="https://cdn.example/logo.png" group-title="Sports",Sports Two`,
			"http://provider.example/secret-user/secret-pass/102.ts",
			`#EXTINF:-1 tvg-id="c3" group-title="Sports",Sports Three`,
			"http://provider.example/secret-user/secret-pass/103.ts",
			`#EXTINF:-1 tvg-id="ppv1" group-title="PPV Events",Excluded PPV`,
			"http://provider.example/secret-user/secret-pass/202.ts",
			`#EXTINF:-1 tvg-id="xxx1" group-title="Adult 18+",Adult Channel`,
			"http://provider.example/secret-user/secret-pass/303.ts",
		}, "\n"))
	}))
	defer up.Close()
	playlistHost = up.URL

	s := testService(t, Options{HTTPClient: up.Client()})
	m3uSrc, err := s.ImportSource(ctx, Source{
		ID:            "iptv-m3u",
		Name:          "Provider M3U",
		PlaylistURL:   up.URL + "/list.m3u?token=supersecret",
		ExcludeGroups: []string{"PPV Events"},
		HideAdult:     false,
		RefreshHours:  6,
	})
	if err != nil {
		t.Fatalf("ImportSource m3u: %v", err)
	}

	disabledSrc := Source{ID: "iptv-off", Name: "Disabled", PlaylistURL: up.URL + "/list.m3u", Disabled: true}
	db, _ := s.encodeSource(disabledSrc)
	if _, err := s.o.DB.ExecContext(ctx, `INSERT INTO livetv_sources (id, data) VALUES (?, ?)`, disabledSrc.ID, db); err != nil {
		t.Fatal(err)
	}
	pluginSrc := insertPluginOwnedSource(t, s, "plugin-src", false)

	// PluginSources omits disabled/plugin sources, excluded groups, and adult groups (unless includeAdult=true).
	gotSources, err := s.PluginSources(ctx, []string{m3uSrc.ID, disabledSrc.ID, pluginSrc.ID, "missing"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(gotSources) != 1 || gotSources[0].ID != m3uSrc.ID || gotSources[0].Kind != "m3u" {
		t.Fatalf("expected [%s], got %+v", m3uSrc.ID, gotSources)
	}
	for _, g := range gotSources[0].Groups {
		if g.Name == "PPV Events" {
			t.Fatalf("excluded group PPV Events leaked into PluginSources: %+v", gotSources[0].Groups)
		}
		if g.Name == "Adult 18+" {
			t.Fatalf("adult group leaked without includeAdult: %+v", gotSources[0].Groups)
		}
	}
	srcJSON, _ := json.Marshal(gotSources)
	if strings.Contains(string(srcJSON), "supersecret") || strings.Contains(string(srcJSON), up.URL) {
		t.Fatalf("PluginSources leaked URL/credentials: %s", srcJSON)
	}

	withAdultSources, err := s.PluginSources(ctx, []string{m3uSrc.ID}, true)
	if err != nil {
		t.Fatal(err)
	}
	foundAdultGroup := false
	for _, g := range withAdultSources[0].Groups {
		if g.Name == "Adult 18+" && g.Adult {
			foundAdultGroup = true
		}
	}
	if !foundAdultGroup {
		t.Fatalf("expected Adult 18+ group when includeAdult=true, got %+v", withAdultSources[0].Groups)
	}

	// Paginate through the 3 Sports channels using limit=2 + cursor.
	page1, err := s.PluginSourceChannels(ctx, m3uSrc.ID, false, PluginChannelsOptions{Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(page1.Channels) != 2 || !page1.Truncated || page1.NextCursor == "" {
		t.Fatalf("unexpected page1: %+v", page1)
	}
	for _, ch := range page1.Channels {
		if !strings.HasPrefix(ch.StreamRef, "livetv-ref://iptv-m3u/ch:") {
			t.Fatalf("expected ch: ref, got %q", ch.StreamRef)
		}
		if ch.Name == "Sports One" && ch.Logo != "" {
			t.Errorf("logo from the playlist source host must be omitted, got %q", ch.Logo)
		}
		if ch.Name == "Sports Two" && ch.Logo != "https://cdn.example/logo.png" {
			t.Errorf("external logo should be retained, got %q", ch.Logo)
		}
	}
	page2, err := s.PluginSourceChannels(ctx, m3uSrc.ID, false, PluginChannelsOptions{Limit: 2, Cursor: page1.NextCursor})
	if err != nil {
		t.Fatal(err)
	}
	if len(page2.Channels) != 1 || page2.Truncated || page2.NextCursor != "" {
		t.Fatalf("unexpected page2: %+v", page2)
	}
	chJSON, _ := json.Marshal(append(page1.Channels, page2.Channels...))
	if strings.Contains(string(chJSON), "secret-user") || strings.Contains(string(chJSON), "secret-pass") || strings.Contains(string(chJSON), "provider.example") {
		t.Fatalf("PluginSourceChannels leaked provider credentials: %s", chJSON)
	}

	// Disabled channel is included only when IncludeDisabled is set.
	target := page1.Channels[0]
	fullCh, err := s.Channel(ctx, target.ID)
	if err != nil {
		t.Fatal(err)
	}
	fullCh.Enabled = false
	savePluginTestChannel(t, s, fullCh)

	enabledOnly, err := s.PluginSourceChannels(ctx, m3uSrc.ID, false, PluginChannelsOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(enabledOnly.Channels) != 2 {
		t.Fatalf("expected 2 enabled channels, got %d", len(enabledOnly.Channels))
	}
	withDisabled, err := s.PluginSourceChannels(ctx, m3uSrc.ID, false, PluginChannelsOptions{IncludeDisabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(withDisabled.Channels) != 3 {
		t.Fatalf("expected 3 channels with IncludeDisabled, got %d", len(withDisabled.Channels))
	}
}

func TestLiveTVLogoUsesSourceHost(t *testing.T) {
	serverSource := Source{Auth: &SourceAuth{Server: "https://panel.example:8443"}}
	if !liveTVLogoUsesSourceHost(serverSource, Channel{}, "https://PANEL.example/username/password/logo.png") {
		t.Fatal("expected Xtream server-host logo to be omitted")
	}
	playlistSource := Source{
		PlaylistURL: "https://provider.example/user/pass/list.m3u?token=secret",
		Logins:      []ProviderLogin{{PlaylistURL: "https://backup.example/user/pass/list.m3u"}},
	}
	if !liveTVLogoUsesSourceHost(playlistSource, Channel{}, "https://provider.example/user/pass/logo.png") {
		t.Fatal("expected playlist-host logo to be omitted")
	}
	if !liveTVLogoUsesSourceHost(playlistSource, Channel{}, "https://backup.example/user/pass/logo.png") {
		t.Fatal("expected provider-login playlist-host logo to be omitted")
	}
	streamCh := Channel{
		StreamURL: "https://stream-panel.example/user/pass/101.ts",
		StreamSources: []StreamSource{
			{URL: "https://stream-backup.example/user/pass/101.ts", Enabled: true},
		},
	}
	if !liveTVLogoUsesSourceHost(playlistSource, streamCh, "https://stream-panel.example/user/pass/logo.png") {
		t.Fatal("expected channel StreamURL-host logo to be omitted")
	}
	if !liveTVLogoUsesSourceHost(playlistSource, streamCh, "https://stream-backup.example/user/pass/logo.png") {
		t.Fatal("expected channel StreamSources-host logo to be omitted")
	}
	if liveTVLogoUsesSourceHost(playlistSource, streamCh, "https://cdn.example/logo.png") {
		t.Fatal("ordinary external CDN logo should be retained")
	}
}

func TestPluginSourcesMergedChannelRestricted(t *testing.T) {
	ctx := context.Background()
	s := testService(t, Options{})
	src, err := s.ImportSource(ctx, Source{
		ID:   "iptv-merge",
		Name: "Merge Test",
		Playlist: strings.Join([]string{
			"#EXTM3U",
			`#EXTINF:-1 tvg-id="a" group-title="Sports",Channel A`,
			"http://provider.example/a.ts",
			`#EXTINF:-1 tvg-id="b" group-title="Sports",Channel B`,
			"http://provider.example/b.ts",
		}, "\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	stored, err := s.SourceChannels(ctx, src.ID)
	if err != nil {
		t.Fatal(err)
	}
	var chA, chB Channel
	for _, ch := range stored {
		if ch.Name == "Channel A" {
			chA = ch
		} else if ch.Name == "Channel B" {
			chB = ch
		}
	}
	chB.Private = true
	chB.InputMerge = &ChannelInputMerge{
		Match: "all",
		Rules: []OwnerGroupRule{
			{Field: "name", Op: "matches", Value: `(?i)^channel a$`},
		},
	}
	chB = savePluginTestChannel(t, s, chB)
	chA, err = s.Channel(ctx, chA.ID)
	if err != nil {
		t.Fatal(err)
	}
	if chA.MergedInto != chB.ID {
		t.Fatalf("expected Channel A MergedInto=%q, got %q", chB.ID, chA.MergedInto)
	}

	page, err := s.PluginSourceChannels(ctx, src.ID, false, PluginChannelsOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Channels) != 0 {
		t.Fatalf("expected merged channel A and private channel B omitted, got %+v", page.Channels)
	}

	pluginSrc := insertPluginOwnedSource(t, s, "plugin-merge", false)
	pluginCh := Channel{ID: "p-merge", SourceID: pluginSrc.ID, Kind: "iptv"}
	s.SetPluginLiveTVAuthorizer(func(_ context.Context, pluginID, sourceID string) (bool, bool) {
		return pluginID == "community.live-events" && sourceID == src.ID, false
	})
	if _, _, _, _, err := s.resolveLiveTVRef(ctx, pluginCh, src.ID, "ch:"+chA.ID); !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("expected resolveLiveTVRef to refuse merged channel A, got %v", err)
	}
}

func TestPluginSourceChannelsLargePaginationAndBoundedMemory(t *testing.T) {
	ctx := context.Background()
	makePlaylist := func(n int) string {
		var b strings.Builder
		b.WriteString("#EXTM3U\n")
		for i := 0; i < n; i++ {
			fmt.Fprintf(&b, "#EXTINF:-1 tvg-id=\"ch-%05d\" group-title=\"Sports\",Channel %05d\nhttp://provider.example/%d.ts\n", i, i, i)
		}
		return b.String()
	}

	const smallN = 200
	const largeN = 4000
	smallSvc := testService(t, Options{})
	smallSrc, err := smallSvc.ImportSource(ctx, Source{ID: "iptv-small", Name: "Small", Playlist: makePlaylist(smallN)})
	if err != nil {
		t.Fatalf("import small: %v", err)
	}
	largeSvc := testService(t, Options{})
	largeSrc, err := largeSvc.ImportSource(ctx, Source{ID: "iptv-large", Name: "Large", Playlist: makePlaylist(largeN)})
	if err != nil {
		t.Fatalf("import large: %v", err)
	}

	// Paginate completely across the 4,000-channel source and assert every channel appears exactly once in sorted ID order.
	seen := make(map[string]bool, largeN)
	var cursor, lastID, midCursor string
	pages := 0
	for {
		page, err := largeSvc.PluginSourceChannels(ctx, largeSrc.ID, false, PluginChannelsOptions{Limit: 250, Cursor: cursor})
		if err != nil {
			t.Fatalf("page %d: %v", pages, err)
		}
		pages++
		for _, ch := range page.Channels {
			if lastID != "" && ch.ID <= lastID {
				t.Fatalf("IDs not strictly increasing: %q <= %q", ch.ID, lastID)
			}
			if seen[ch.ID] {
				t.Fatalf("duplicate channel ID %q", ch.ID)
			}
			seen[ch.ID] = true
			lastID = ch.ID
			if len(seen) == largeN/2 {
				midCursor = ch.ID
			}
		}
		if !page.Truncated {
			if page.NextCursor != "" {
				t.Fatalf("last page should have empty NextCursor, got %q", page.NextCursor)
			}
			break
		}
		if page.NextCursor == "" || page.NextCursor != lastID {
			t.Fatalf("unexpected NextCursor %q (lastID %q)", page.NextCursor, lastID)
		}
		cursor = page.NextCursor
	}
	if len(seen) != largeN {
		t.Fatalf("got %d unique channels across %d pages, want %d", len(seen), pages, largeN)
	}

	if raceEnabled {
		return // the race detector empties pools at will, so what a page allocates says nothing
	}

	// Warm caches and measure heap bytes allocated per page (small vs 20x larger source).
	smallWarm, err := smallSvc.PluginSourceChannels(ctx, smallSrc.ID, false, PluginChannelsOptions{Limit: 50})
	if err != nil || len(smallWarm.Channels) != 50 {
		t.Fatalf("small warm: %d (%v)", len(smallWarm.Channels), err)
	}
	smallMidCursor := smallWarm.Channels[len(smallWarm.Channels)-1].ID
	if _, err := largeSvc.PluginSourceChannels(ctx, largeSrc.ID, false, PluginChannelsOptions{Limit: 50, Cursor: midCursor}); err != nil {
		t.Fatalf("large warm: %v", err)
	}

	// The counter is the whole process's, and the service works beside this. The call that
	// was least disturbed shows what a page costs.
	measureAllocPerPage := func(s *Service, srcID, cur string) uint64 {
		t.Helper()
		least := uint64(math.MaxUint64)
		var before, after runtime.MemStats
		for range 50 {
			runtime.ReadMemStats(&before)
			page, err := s.PluginSourceChannels(ctx, srcID, false, PluginChannelsOptions{Limit: 50, Cursor: cur})
			runtime.ReadMemStats(&after)
			if err != nil || len(page.Channels) != 50 {
				t.Fatalf("measure page (%s): len=%d err=%v", srcID, len(page.Channels), err)
			}
			least = min(least, after.TotalAlloc-before.TotalAlloc)
		}
		return least
	}

	smallBytes := measureAllocPerPage(smallSvc, smallSrc.ID, smallMidCursor)
	largeBytes := measureAllocPerPage(largeSvc, largeSrc.ID, midCursor)
	t.Logf("PluginSourceChannels per-page alloc: %d ch = %d B, %d ch = %d B", smallN, smallBytes, largeN, largeBytes)
	if largeBytes > 512*1024 {
		t.Fatalf("large source per-page alloc = %d B, want <= %d B", largeBytes, 512*1024)
	}
	if smallBytes > 0 && largeBytes > smallBytes*4 {
		t.Fatalf("per-page alloc scaled with lineup size: small=%d B large=%d B (ratio=%.2fx)", smallBytes, largeBytes, float64(largeBytes)/float64(smallBytes))
	}
}

func TestPluginSourcesViewerLimits(t *testing.T) {
	ctx := context.Background()
	s := testService(t, Options{})
	src, err := s.ImportSource(ctx, Source{
		ID:        "iptv-limits",
		Name:      "Limits Provider",
		HideAdult: false,
		Playlist: strings.Join([]string{
			"#EXTM3U",
			`#EXTINF:-1 group-title="General",Public Channel`,
			"http://provider.example/public.ts",
			`#EXTINF:-1 group-title="General",Private Channel`,
			"http://provider.example/private.ts",
			`#EXTINF:-1 group-title="General",PIN Channel`,
			"http://provider.example/pin.ts",
			`#EXTINF:-1 group-title="General",PIN Title Channel`,
			"http://provider.example/pintitle.ts",
			`#EXTINF:-1 group-title="General",Rated Channel`,
			"http://provider.example/rated.ts",
			`#EXTINF:-1 group-title="Adult 18+",Adult Channel`,
			"http://provider.example/adult.ts",
		}, "\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	stored, err := s.SourceChannels(ctx, src.ID)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]Channel{}
	for _, ch := range stored {
		byName[ch.Name] = ch
	}

	priv := byName["Private Channel"]
	priv.Private = true
	priv = savePluginTestChannel(t, s, priv)

	pinCh := byName["PIN Channel"]
	pinCh.PINLocked = true
	pinCh = savePluginTestChannel(t, s, pinCh)

	pinTitleCh := byName["PIN Title Channel"]
	pinTitleCh.PINLockedTitles = []string{"Late Show"}
	pinTitleCh = savePluginTestChannel(t, s, pinTitleCh)

	ratedCh := byName["Rated Channel"]
	ratedCh.Rating = "TV-MA"
	ratedCh = savePluginTestChannel(t, s, ratedCh)

	adultCh := byName["Adult Channel"]
	adultCh.ProviderAdult = true
	adultCh = savePluginTestChannel(t, s, adultCh)

	pubCh := byName["Public Channel"]

	page, err := s.PluginSourceChannels(ctx, src.ID, false, PluginChannelsOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Channels) != 1 || page.Channels[0].ID != pubCh.ID {
		t.Fatalf("expected only Public Channel without adult grant, got %+v", page.Channels)
	}

	pageAdult, err := s.PluginSourceChannels(ctx, src.ID, true, PluginChannelsOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(pageAdult.Channels) != 2 {
		t.Fatalf("expected Public + Adult channels with includeAdult=true, got %+v", pageAdult.Channels)
	}

	pluginSrc := insertPluginOwnedSource(t, s, "plugin-limits", false)
	pluginCh := Channel{ID: "p-limits", SourceID: pluginSrc.ID, Kind: "iptv"}
	var includeAdult atomic.Bool
	s.SetPluginLiveTVAuthorizer(func(_ context.Context, pluginID, sourceID string) (bool, bool) {
		return pluginID == "community.live-events" && sourceID == src.ID, includeAdult.Load()
	})

	for _, restricted := range []Channel{priv, pinCh, pinTitleCh, ratedCh, adultCh} {
		if _, _, _, _, err := s.resolveLiveTVRef(ctx, pluginCh, src.ID, "ch:"+restricted.ID); !errors.Is(err, core.ErrNotAvailable) {
			t.Fatalf("expected resolveLiveTVRef to deny %s, got %v", restricted.Name, err)
		}
	}
	if u, _, _, _, err := s.resolveLiveTVRef(ctx, pluginCh, src.ID, "ch:"+pubCh.ID); err != nil || u != "http://provider.example/public.ts" {
		t.Fatalf("expected public channel allowed, got (%q, %v)", u, err)
	}
	// Enabling owner adult grant allows the adult channel at tune time.
	includeAdult.Store(true)
	if _, _, _, _, err := s.resolveLiveTVRef(ctx, pluginCh, src.ID, "ch:"+adultCh.ID); !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("expected adult target refused when plugin channel lacks adult mark, got %v", err)
	}
	pluginAdultCh := pluginCh
	pluginAdultCh.Name = "Plugin Adult Channel"
	pluginAdultCh.Number = "101"
	pluginAdultCh.ProviderAdult = true
	pluginAdultCh.StreamURL = "http://provider.example/adult.ts"
	pluginAdultCh.StreamSources = []StreamSource{{ID: "p-limits-adult", URL: pluginAdultCh.StreamURL, Enabled: true}}
	if u, _, _, _, err := s.resolveLiveTVRef(ctx, pluginAdultCh, src.ID, "ch:"+adultCh.ID); err != nil || u != "http://provider.example/adult.ts" {
		t.Fatalf("expected adult channel allowed with owner grant and adult plugin channel, got (%q, %v)", u, err)
	}
	pluginAdultCh = savePluginTestChannel(t, s, pluginAdultCh)
	visible, err := s.AllowedChannelsForIDs(ctx, &core.User{ID: 2, MaxContentRating: "TV-PG"}, []string{pluginAdultCh.ID})
	if err != nil || len(visible) != 0 {
		t.Fatalf("expected age-limited viewer to not see adult plugin channel, got %+v (%v)", visible, err)
	}
}

func TestPluginLiveTVDisabledPluginSource(t *testing.T) {
	ctx := context.Background()
	s := testService(t, Options{})
	iptvSrc, err := s.ImportSource(ctx, Source{
		ID:       "iptv-on",
		Name:     "Enabled IPTV",
		Playlist: "#EXTM3U\n#EXTINF:-1 group-title=\"Sports\",Main\nhttp://provider.example/main.ts\n",
	})
	if err != nil {
		t.Fatal(err)
	}
	chs, err := s.SourceChannels(ctx, iptvSrc.ID)
	if err != nil || len(chs) != 1 {
		t.Fatalf("SourceChannels: %v (%d)", err, len(chs))
	}

	pluginSrc := insertPluginOwnedSource(t, s, "plugin-disabled", true)
	ref := FormatLiveTVRefURL(iptvSrc.ID, "ch:"+chs[0].ID)
	pluginCh := Channel{
		ID:            "p-ch",
		SourceID:      pluginSrc.ID,
		Kind:          "iptv",
		Enabled:       true,
		StreamURL:     ref,
		StreamSources: []StreamSource{{ID: "in-1", URL: ref, Enabled: true, AuthSourceID: iptvSrc.ID}},
	}
	s.SetPluginLiveTVAuthorizer(func(_ context.Context, pluginID, sourceID string) (bool, bool) {
		return pluginID == "community.live-events" && sourceID == iptvSrc.ID, false
	})

	if !s.sourcePaused(ctx, pluginCh) {
		t.Fatal("expected sourcePaused=true for disabled plugin source even when input AuthSourceID is enabled")
	}
	if _, _, _, _, err := s.resolveLiveTVRef(ctx, pluginCh, iptvSrc.ID, "ch:"+chs[0].ID); !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("expected resolveLiveTVRef to refuse disabled plugin source, got %v", err)
	}
}

func TestPluginLiveTVRefRedirectUsesTheOwnersProviderPolicy(t *testing.T) {
	const start = "https://provider.example/live.m3u8"
	const edge = "https://edge.example/live.m3u8"
	var edgeRequests, pluginChecks atomic.Int64
	client := &http.Client{Transport: lifecycleTransport(func(req *http.Request) (*http.Response, error) {
		res := &http.Response{Request: req, Header: make(http.Header), Body: http.NoBody, StatusCode: http.StatusOK}
		switch req.URL.String() {
		case start:
			res.StatusCode = http.StatusFound
			res.Header.Set("Location", edge)
		case edge:
			edgeRequests.Add(1)
			res.Body = io.NopCloser(strings.NewReader("#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\npart.ts\n#EXT-X-ENDLIST\n"))
		case "https://edge.example/part.ts":
			res.Body = io.NopCloser(strings.NewReader("provider media"))
		default:
			t.Errorf("unexpected upstream request to %s", req.URL.Hostname())
			return nil, errors.New("unexpected upstream request")
		}
		return res, nil
	})}
	s := testService(t, Options{HTTPClient: client})
	s.pluginStreamClient = client
	ctx := t.Context()
	src, err := s.ImportSource(ctx, Source{ID: "provider-ref", Name: "Provider", Playlist: "#EXTM3U\n#EXTINF:-1,News\n" + start + "\n"})
	if err != nil {
		t.Fatal(err)
	}
	channels, err := s.SourceChannels(ctx, src.ID)
	if err != nil || len(channels) != 1 {
		t.Fatalf("provider channels: count=%d err=%v", len(channels), err)
	}
	plugin := insertPluginOwnedSource(t, s, "plugin-redirect-ref", false)
	s.SetPluginLiveTVAuthorizer(func(_ context.Context, pluginID, sourceID string) (bool, bool) {
		return pluginID == "community.live-events" && sourceID == src.ID, false
	})
	s.SetPluginStreamURLAuthorizer(func(ctx context.Context, pluginID string, u, start *url.URL, _ func(string) bool) (context.Context, bool, bool, error) {
		pluginChecks.Add(1)
		if pluginID == "community.live-events" && u.Hostname() == "provider.example" && start == nil {
			return ctx, true, false, nil // manifest declaration only
		}
		return ctx, false, false, errStreamDestination
	})
	ref := FormatLiveTVRefURL(src.ID, "ch:"+channels[0].ID)
	ch := savePluginTestChannel(t, s, Channel{
		ID: "plugin-redirect", SourceID: plugin.ID, Name: "Plugin channel", Number: "1001", Kind: "iptv", Enabled: true,
		StreamSources: []StreamSource{
			{ID: "ref", URL: ref, AuthSourceID: src.ID, Enabled: true},
			{ID: "direct", URL: start, Enabled: true, Priority: 1},
		},
	})
	for _, candidate := range ch.StreamSources {
		t.Run(candidate.ID, func(t *testing.T) {
			beforeEdge, beforeChecks := edgeRequests.Load(), pluginChecks.Load()
			input := candidate
			raw, headers, err := s.resolveStreamSource(ctx, ch, &input)
			if err != nil || raw != start {
				t.Fatalf("resolve provider input: %v", err)
			}
			input.URL = raw
			ss := &session{info: SessionInfo{Channel: ch}, ctx: ctx, archiveInput: true}
			if err := s.grantInputForContext(ctx, ss, input, headers, false, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { s.revokeInput(ss) })
			root, err := s.relayInput(ss)
			if err != nil {
				t.Fatal(err)
			}
			code, _, body := relayGet(t, root, nil)
			if candidate.ID == "direct" {
				if code != http.StatusBadGateway || edgeRequests.Load() != beforeEdge || pluginChecks.Load() <= beforeChecks {
					t.Fatalf("plugin HTTP input escaped its manifest grant: status=%d", code)
				}
				return
			}
			refs := playlistURIs(body)
			if code != http.StatusOK || len(refs) != 1 {
				t.Fatalf("referenced provider playlist: status=%d resources=%d", code, len(refs))
			}
			code, _, body = relayGet(t, refs[0], nil)
			if code != http.StatusOK || body != "provider media" || edgeRequests.Load() != beforeEdge+1 || pluginChecks.Load() != beforeChecks {
				t.Fatalf("reference did not play with the owner's provider policy: status=%d", code)
			}
		})
	}
}

func TestPluginLiveTVBackupInputUsesOwnAuthAndLimit(t *testing.T) {
	ctx := context.Background()
	s := testService(t, Options{})
	srcA, err := s.ImportSource(ctx, Source{
		ID:       "provider-a",
		Name:     "Provider A",
		Auth:     &SourceAuth{Type: "headers", Headers: map[string]string{"X-Provider": "A"}},
		Playlist: "#EXTM3U\n#EXTINF:-1 group-title=\"Sports\",Game\nhttp://a.example/game.ts\n",
	})
	if err != nil {
		t.Fatal(err)
	}
	srcB, err := s.ImportSource(ctx, Source{
		ID:       "provider-b",
		Name:     "Provider B",
		Auth:     &SourceAuth{Type: "headers", Headers: map[string]string{"X-Provider": "B"}},
		Playlist: "#EXTM3U\n#EXTINF:-1 group-title=\"Sports\",Game B\nhttp://b.example/game.ts\n",
	})
	if err != nil {
		t.Fatal(err)
	}
	chs, err := s.SourceChannels(ctx, srcA.ID)
	if err != nil || len(chs) != 1 {
		t.Fatalf("SourceChannels(srcA): %v (%d)", err, len(chs))
	}
	// Replace channel's enabled input with a backup owned by provider-b.
	ch := chs[0]
	ch.StreamSources = []StreamSource{
		{ID: "a-off", Name: "Primary A", URL: "http://a.example/game.ts", Enabled: false, Priority: 0, AuthSourceID: srcA.ID},
		{ID: "b-on", Name: "Backup B", URL: "http://b.example/game.ts", Enabled: true, Priority: 1, AuthSourceID: srcB.ID, Headers: map[string]string{"X-Input": "from-b"}},
	}
	ch.StreamURL = "http://b.example/game.ts"
	ch = savePluginTestChannel(t, s, ch)

	pluginSrc := insertPluginOwnedSource(t, s, "plugin-backup-auth", false)
	ref := FormatLiveTVRefURL(srcA.ID, "ch:"+ch.ID)
	pluginCh := Channel{
		ID:            "p-game",
		SourceID:      pluginSrc.ID,
		Kind:          "iptv",
		Enabled:       true,
		StreamURL:     ref,
		StreamSources: []StreamSource{{ID: "in-1", URL: ref, Enabled: true, AuthSourceID: srcA.ID}},
	}
	s.SetPluginLiveTVAuthorizer(func(_ context.Context, pluginID, sourceID string) (bool, bool) {
		return pluginID == "community.live-events" && sourceID == srcA.ID, false
	})

	input := pluginCh.StreamSources[0]
	resolvedURL, headers, err := s.resolveStreamSource(ctx, pluginCh, &input)
	if err != nil {
		t.Fatalf("resolveStreamSource: %v", err)
	}
	if resolvedURL != "http://b.example/game.ts" {
		t.Fatalf("resolvedURL = %q, want http://b.example/game.ts", resolvedURL)
	}
	if input.AuthSourceID != srcB.ID {
		t.Fatalf("AuthSourceID = %q, want %q", input.AuthSourceID, srcB.ID)
	}
	if headers.Get("X-Provider") != "B" || headers.Get("X-Input") != "from-b" {
		t.Fatalf("expected provider-b headers, got %+v", headers)
	}
}

func TestPluginLiveTVRefRestrictedToPluginAndBlockedFromBackups(t *testing.T) {
	ctx := context.Background()
	s := testService(t, Options{})
	iptvSrc, err := s.ImportSource(ctx, Source{
		ID:       "iptv-main",
		Name:     "Main IPTV",
		Playlist: "#EXTM3U\n#EXTINF:-1 group-title=\"Sports\",ESPN\nhttp://provider.example/espn.ts\n",
	})
	if err != nil {
		t.Fatal(err)
	}
	chs, err := s.SourceChannels(ctx, iptvSrc.ID)
	if err != nil || len(chs) != 1 {
		t.Fatalf("SourceChannels: %v (%d)", err, len(chs))
	}
	s.SetPluginLiveTVAuthorizer(func(_ context.Context, pluginID, sourceID string) (bool, bool) {
		return pluginID == "community.live-events" && sourceID == iptvSrc.ID, false
	})

	// Non-plugin channel and channel without SourceID are refused even when grant is active.
	normalCh := Channel{ID: "normal-1", SourceID: iptvSrc.ID, Kind: "iptv", Enabled: true}
	if _, _, _, _, err := s.resolveLiveTVRef(ctx, normalCh, iptvSrc.ID, "ch:"+chs[0].ID); !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("expected normal channel refused, got %v", err)
	}
	orphanCh := Channel{ID: "orphan-1", SourceID: "", Kind: "iptv", Enabled: true}
	if _, _, _, _, err := s.resolveLiveTVRef(ctx, orphanCh, iptvSrc.ID, "ch:"+chs[0].ID); !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("expected channel with empty SourceID refused, got %v", err)
	}

	// Automatic backups must never pick a livetv-ref:// donor input.
	ref := FormatLiveTVRefURL(iptvSrc.ID, "ch:"+chs[0].ID)
	pluginSrc := insertPluginOwnedSource(t, s, "plugin-donor", false)
	donor := Channel{
		ID:            "plugin-ch",
		SourceID:      pluginSrc.ID,
		Name:          "ESPN",
		Kind:          "iptv",
		Enabled:       true,
		StreamURL:     ref,
		StreamSources: []StreamSource{{ID: "ref-in", URL: ref, Enabled: true, AuthSourceID: iptvSrc.ID}},
	}
	if _, ok := donorPrimaryStream(donor); ok {
		t.Fatal("donorPrimaryStream must ignore livetv-ref:// inputs")
	}

	// Input merge rules must never attach a livetv-ref:// input to a normal channel.
	target := Channel{
		ID:            "target-espn",
		SourceID:      iptvSrc.ID,
		Name:          "ESPN",
		Kind:          "iptv",
		Enabled:       true,
		StreamURL:     "http://provider.example/espn.ts",
		StreamSources: []StreamSource{{ID: "target-in", URL: "http://provider.example/espn.ts", Enabled: true}},
		InputMerge: &ChannelInputMerge{
			Rules: []OwnerGroupRule{{Field: "name", Op: "contains", Value: "ESPN"}},
		},
	}
	universe := []Channel{target, donor}
	changed := reconcileChannelInputMerges(universe, []Source{iptvSrc, pluginSrc}, func(string, StreamSource) int { return 0 })
	if len(changed) != 0 || len(universe[0].StreamSources) != 1 {
		t.Fatalf("reconcileChannelInputMerges copied livetv-ref:// input: changed=%v streams=%+v", changed, universe[0].StreamSources)
	}
}

func TestPluginLiveTVSharesProviderConnectionLimit(t *testing.T) {
	var open, total atomic.Int64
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
			if _, err := fmt.Fprintf(w, "PKT\x00%05d", i); err != nil {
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
	s := testService(t, Options{Transcoder: tc, HTTPClient: up.Client()})
	ctx := context.Background()
	playlist := "#EXTM3U\n#EXTINF:-1 tvg-id=\"one\",One\n" + up.URL + "/live/1.ts\n#EXTINF:-1 tvg-id=\"two\",Two\n" + up.URL + "/live/2.ts\n"
	if _, err := s.ImportSource(ctx, Source{ID: "provider", Name: "Provider", Auth: relayAuth(), Playlist: playlist}); err != nil {
		t.Fatal(err)
	}
	e, err := s.sourceEntry(ctx, "provider")
	if err != nil {
		t.Fatal(err)
	}
	e.limit = 1
	s.setSourceEntry("provider", e)

	cs, err := s.SourceChannels(ctx, "provider")
	if err != nil || len(cs) != 2 {
		t.Fatalf("SourceChannels: %v (%d)", err, len(cs))
	}
	one, two := cs[0], cs[1]

	pluginSrc := insertPluginOwnedSource(t, s, "plugin-live", false)
	s.SetPluginLiveTVAuthorizer(func(_ context.Context, pluginID, sourceID string) (bool, bool) {
		return pluginID == "community.live-events" && sourceID == "provider", false
	})
	refOne := FormatLiveTVRefURL("provider", "ch:"+one.ID)
	refTwo := FormatLiveTVRefURL("provider", "ch:"+two.ID)
	pOne := savePluginTestChannel(t, s, Channel{
		ID:            "p-one",
		SourceID:      pluginSrc.ID,
		Name:          "Plugin One",
		Number:        "1001",
		Kind:          "iptv",
		Enabled:       true,
		StreamURL:     refOne,
		StreamSources: []StreamSource{{ID: "p-one-in", URL: refOne, Enabled: true, AuthSourceID: "provider"}},
	})
	pTwo := savePluginTestChannel(t, s, Channel{
		ID:            "p-two",
		SourceID:      pluginSrc.ID,
		Name:          "Plugin Two",
		Number:        "1002",
		Kind:          "iptv",
		Enabled:       true,
		StreamURL:     refTwo,
		StreamSources: []StreamSource{{ID: "p-two-in", URL: refTwo, Enabled: true, AuthSourceID: "provider"}},
	})

	first, err := s.Tune(ctx, &core.User{ID: 1}, one.ID, core.ClientCaps{})
	if err != nil {
		t.Fatalf("tune original channel: %v", err)
	}
	second, err := s.Tune(ctx, &core.User{ID: 2}, pOne.ID, core.ClientCaps{})
	if err != nil {
		t.Fatalf("tune plugin channel referencing same upstream: %v", err)
	}
	if total.Load() != 1 {
		t.Fatalf("original + plugin channel on same upstream opened %d connections, want 1", total.Load())
	}
	if _, err := s.Tune(ctx, &core.User{ID: 3}, pTwo.ID, core.ClientCaps{}); !errors.Is(err, ErrProviderBusy) || !errors.Is(err, core.ErrStreamLimit) {
		t.Fatalf("second channel via plugin on 1-connection account: got %v, want ErrProviderBusy/ErrStreamLimit", err)
	}
	s.Stop(ctx, first.ID, &core.User{ID: 1})
	if s.inputRelay.taps.open("provider") != 1 {
		t.Fatal("plugin viewer lost shared connection after original stopped")
	}
	s.Stop(ctx, second.ID, &core.User{ID: 2})
	if s.inputRelay.taps.open("provider") != 0 {
		t.Fatal("shared connection outlived last viewer")
	}
	deadline := time.Now().Add(time.Minute)
	for open.Load() != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if open.Load() != 0 {
		t.Fatal("provider connection still open after both viewers stopped")
	}
}
