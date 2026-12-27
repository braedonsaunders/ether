package livetv

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestCapViewerChannelsDropsPluginInputsAndCaps(t *testing.T) {
	var cs []Channel
	cs = append(cs, Channel{ID: "plugin", StreamSources: []StreamSource{{ID: "p", URL: "plugin://owner.plugin/stream"}}})
	cs = append(cs, Channel{ID: "mixed", StreamSources: []StreamSource{
		{ID: "p", URL: "plugin://owner.plugin/stream"},
		{ID: "h", URL: "https://provider.example/live/1.ts"},
	}})
	for i := range MaxViewerSourceChannels + 3 {
		cs = append(cs, Channel{ID: "c" + string(rune('a'+i%26)), StreamSources: []StreamSource{{URL: "http://provider.example/live.ts"}}})
	}
	out, capped := capViewerChannels(cs)
	if len(out) != MaxViewerSourceChannels {
		t.Fatalf("kept %d channels, want %d", len(out), MaxViewerSourceChannels)
	}
	// "mixed" keeps only its HTTP input; "plugin" has none left and is gone.
	if out[0].ID != "mixed" || len(out[0].StreamSources) != 1 || out[0].StreamSources[0].ID != "h" {
		t.Fatalf("first channel = %+v", out[0])
	}
	if capped != 4 {
		t.Fatalf("capped = %d, want 4", capped)
	}
	if len(cs[1].StreamSources) != 2 {
		t.Fatal("capViewerChannels changed the caller's inputs")
	}
}

func TestLimitViewerSource(t *testing.T) {
	ok := Source{Name: "Mine", PlaylistURL: "https://provider.example/list.m3u", VOD: true, RefreshHours: 1, ActivityRefreshMinutes: 30, Playlist: "#EXTM3U", LoginPool: true,
		PlaybackCDNDomains: []string{"cdn.example"}, Auth: &SourceAuth{Type: "basic", Username: "me", Password: "pw", Headers: map[string]string{"Cookie": "x"}}}
	if err := limitViewerSource(&ok); err != nil {
		t.Fatal(err)
	}
	if ok.VOD || ok.Playlist != "" || ok.LoginPool || ok.PlaybackCDNDomains != nil || ok.ActivityRefreshMinutes != 0 || ok.Auth.Headers != nil {
		t.Fatalf("viewer source kept owner-only settings: %+v", ok)
	}
	if ok.RefreshHours != minViewerRefreshHours {
		t.Fatalf("refresh hours = %d, want %d", ok.RefreshHours, minViewerRefreshHours)
	}
	for name, src := range map[string]Source{
		"plugin":   {Kind: "plugin:owner.plugin/channels", PlaylistURL: "https://provider.example/list.m3u"},
		"xtream":   {PlaylistURL: "https://provider.example/list.m3u", Auth: &SourceAuth{Type: "xtream"}},
		"no url":   {Playlist: "#EXTM3U"},
		"file url": {PlaylistURL: "file:///etc/passwd"},
		"guide":    {PlaylistURL: "https://provider.example/list.m3u", GuideURL: "ftp://provider.example/epg.xml"},
	} {
		var invalid ViewerSourceError
		if err := limitViewerSource(&src); !errors.As(err, &invalid) {
			t.Fatalf("%s: err = %v", name, err)
		}
	}
}

func TestChannelPermittedViewerChannel(t *testing.T) {
	own := Channel{ID: "own", Private: true, Viewer: 7}
	public := Channel{ID: "public"}
	for _, tc := range []struct {
		name string
		u    *core.User
		pol  Policy
		c    Channel
		want bool
	}{
		{"its viewer", &core.User{ID: 7}, Policy{}, own, true},
		{"its viewer restricted", &core.User{ID: 7}, Policy{Restricted: true}, own, true},
		{"its viewer with Live TV off", &core.User{ID: 7}, Policy{Disabled: true}, own, false},
		{"another viewer", &core.User{ID: 8}, Policy{}, own, false},
		{"another viewer granted", &core.User{ID: 8}, Policy{Granted: []string{"own"}}, own, false},
		{"owner in an app", &core.User{ID: 1, IsOwner: true}, Policy{}, own, false},
		{"owner console", &core.User{IsOwner: true}, Policy{}, own, true},
		{"public channel", &core.User{ID: 8}, Policy{}, public, true},
		{"nobody", nil, Policy{}, public, false},
	} {
		if got := channelPermitted(tc.u, tc.pol, tc.c); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestViewerStreamPolicyIsPublicOnly(t *testing.T) {
	p := streamURLPolicy{publicOnly: true}
	if !p.guarded() || p.identity() == "" {
		t.Fatal("viewer policy is not guarded")
	}
	u, _ := url.Parse("https://provider.example/live.m3u8")
	if _, guarded, err := p.authorizeURL(context.Background(), u); err != nil || !guarded {
		t.Fatalf("public stream: guarded=%v err=%v", guarded, err)
	}
	for _, raw := range []string{"plugin://owner.plugin/stream", "file:///etc/passwd", "rtsp://provider.example/x"} {
		if err := p.checkRaw(context.Background(), raw); err == nil {
			t.Fatalf("%s allowed", raw)
		}
	}
	client := &http.Client{Transport: http.DefaultTransport}
	s := &Service{pluginStreamClient: &http.Client{Transport: http.DefaultTransport}}
	s.applyStreamURLPolicy(client, p)
	if _, ok := client.Transport.(streamURLTransport); !ok {
		t.Fatalf("viewer stream transport = %T", client.Transport)
	}
}

func TestViewerSourceRefreshFloor(t *testing.T) {
	at := guideTestNow
	near := at.Add(90 * time.Minute)
	src := Source{Viewer: 7, PlaylistURL: "https://provider.example/list.m3u", GuideURL: "https://provider.example/epg.xml", UpdatedAt: at, RefreshHours: 1}
	if n, _ := nextRefresh(src, &near); n.Before(at.Add(minViewerRefreshHours * time.Hour)) {
		t.Fatalf("viewer source refreshes at %v, before the %dh floor", n.Sub(at), minViewerRefreshHours)
	}
}

func TestViewerChannelsStayWithTheirViewer(t *testing.T) {
	ctx := t.Context()
	var allowed atomic.Bool
	allowed.Store(true)
	s := testService(t, Options{ViewerSources: allowed.Load})
	own := testChannel()
	own.ID, own.Number, own.Name, own.Viewer = "own", "9", "Viewer channel", 7
	if _, err := s.SaveChannel(ctx, own); err != nil {
		t.Fatal(err)
	}
	if err := s.refreshVirtualGuide(ctx); err != nil {
		t.Fatal(err)
	}
	owner := &core.User{ID: 1, IsOwner: true}
	if !s.VisibleTo(ctx, &core.User{ID: 7}) || s.VisibleTo(ctx, &core.User{ID: 8}) || s.VisibleTo(ctx, owner) {
		t.Fatal("Live TV offered to someone other than the channel's viewer")
	}
	saveAccessChannels(t, s, "public")
	if err := s.refreshVirtualGuide(ctx); err != nil {
		t.Fatal(err)
	}
	stored, err := s.Channel(ctx, "own")
	if err != nil {
		t.Fatal(err)
	}
	if !stored.Private || stored.Viewer != 7 {
		t.Fatalf("stored viewer channel: private=%v viewer=%d", stored.Private, stored.Viewer)
	}
	if got := visibleChannels(t, s, &core.User{ID: 7}); !slices.Equal(got, []string{"own", "public"}) {
		t.Fatalf("its viewer sees %v", got)
	}
	for _, u := range []*core.User{{ID: 8}, owner} {
		if got := visibleChannels(t, s, u); !slices.Equal(got, []string{"public"}) {
			t.Fatalf("user %d sees %v", u.ID, got)
		}
	}
	// The owner's grant never shares a viewer's own channel.
	if err := s.SetChannelViewers(ctx, "own", ChannelViewers{Allow: []int64{8}}); err != nil {
		t.Fatal(err)
	}
	if got := visibleChannels(t, s, &core.User{ID: 8}); !slices.Equal(got, []string{"public"}) {
		t.Fatalf("granted viewer sees %v", got)
	}
	// Switching viewer sources off hides it from its viewer too.
	allowed.Store(false)
	if got := visibleChannels(t, s, &core.User{ID: 7}); !slices.Equal(got, []string{"public"}) {
		t.Fatalf("viewer sources off, its viewer sees %v", got)
	}
	if err := s.DeleteChannel(ctx, "public"); err != nil {
		t.Fatal(err)
	}
	if s.VisibleTo(ctx, &core.User{ID: 7}) {
		t.Fatal("viewer sources off, Live TV still offered for a viewer's own channel")
	}
}

func TestViewerSourceRefusesPrivateAddresses(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte("#EXTM3U\n#EXTINF:-1,Local\nhttp://127.0.0.1/stream.ts\n"))
	}))
	t.Cleanup(srv.Close)
	s := testService(t, Options{ViewerSources: func() bool { return true }})
	ctx := t.Context()
	if _, err := s.ImportSource(ctx, Source{ID: "mine", Name: "Mine", PlaylistURL: srv.URL + "/list.m3u", Viewer: 7}); err == nil {
		t.Fatal("a viewer source fetched a loopback address")
	}
	if hits.Load() != 0 {
		t.Fatalf("the loopback server was reached %d times", hits.Load())
	}
	if _, err := s.SaveViewerSource(ctx, 7, ViewerSourceInput{Name: "Mine", PlaylistURL: srv.URL + "/list.m3u"}); err == nil {
		t.Fatal("SaveViewerSource accepted a loopback address")
	}
	if _, err := s.ViewerSource(ctx, 7); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("a refused source was stored: %v", err)
	}
	off := testService(t, Options{})
	var invalid ViewerSourceError
	if _, err := off.SaveViewerSource(ctx, 7, ViewerSourceInput{Name: "Mine", PlaylistURL: "https://provider.example/list.m3u"}); !errors.As(err, &invalid) {
		t.Fatalf("viewer sources off: err = %v", err)
	}
}
