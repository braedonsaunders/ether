package sessions

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"sync/atomic"

	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/caps"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontends/mediabrowser"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestRequestQueryCredential(t *testing.T) {
	refused := []string{
		"https://ether.example/Videos/1/stream?Static=true&api_key=standing-secret",
		"https://ether.example/Videos/1/stream?ApiKey=standing-secret",
		"https://ether.example/Videos/1/stream?X-Emby-Token=standing-secret",
		"https://ether.example/Videos/1/stream?X-MediaBrowser-Token=standing-secret",
		"https://ether.example/Videos/1/stream?X-Emby-Authorization=MediaBrowser%20Token%3Dsecret",
		"https://ether.example/Videos/1/stream?X-Plex-Token=standing-secret",
		"https://ether.example/Videos/1/stream?Authorization=Bearer+secret",
		"https://ether.example/Videos/1/stream?token=standing-secret",
		"https://ether.example/Videos/1/stream?access_token=standing-secret",
		"https://ether.example/Videos/1/stream?X-Ether-Delivery-Token=grant",
		"https://ether.example/Videos/1/stream?bad=%ZZ",
	}
	for _, raw := range refused {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("parse %q: %v", raw, err)
		}
		if !caps.RequestQueryCredential(u) {
			t.Errorf("caps.RequestQueryCredential(%q) = false, want true", raw)
		}
	}

	allowed := []string{
		"https://ether.example/sessions/media/id/grant/file",
		"https://ether.example/Videos/1/stream?Static=true&MediaSourceId=ms1",
	}
	for _, raw := range allowed {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("parse %q: %v", raw, err)
		}
		if caps.RequestQueryCredential(u) {
			t.Errorf("caps.RequestQueryCredential(%q) = true, want false", raw)
		}
	}
}

type redirectProbePlayback struct {
	*fakePlayback
	link         core.DirectSourceLink
	allow        bool
	previewCalls int
	finalCalls   int
	rangeCalls   int
	lastRange    string
	failedIDs    []string
}

func (p *redirectProbePlayback) MediaRedirect(_ context.Context, _ string, _ bool, preview bool, byteRange string) (core.DirectSourceLink, bool) {
	p.lastRange = byteRange
	if preview {
		p.previewCalls++
	} else {
		p.finalCalls++
	}
	if !p.allow {
		return core.DirectSourceLink{}, false
	}
	return p.link, true
}

func (p *redirectProbePlayback) RedirectFailed(id string) bool {
	p.failedIDs = append(p.failedIDs, id)
	return true
}

func (p *redirectProbePlayback) ServeRange(w http.ResponseWriter, _ *http.Request, _ string) {
	p.rangeCalls++
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("relayed-bytes"))
}

func newDirectDeliveryBroker(t *testing.T, now *time.Time, protocol frontend.Protocol, pb *redirectProbePlayback) (*Broker, string, string) {
	t.Helper()
	viewer := &core.Viewer{ID: 7, Username: "alice"}
	active := func(_ context.Context, id int64) (*core.Viewer, error) {
		if id != viewer.ID {
			return nil, core.ErrUnauthorized
		}
		return viewer, nil
	}
	bus := NewEventBus(nil, active)
	t.Cleanup(bus.Close)
	b, err := NewBroker(BrokerDeps{
		SurfacePolicy: testSessionPolicy,
		Playback:      pb,
		ActiveViewer:  active,
		Lookup: func(_ context.Context, _ *core.Viewer, _ core.Device, key core.RatingKey) (*core.Title, error) {
			return &core.Title{Key: key}, nil
		},
		CanPlay:      func(*core.Viewer, bool, time.Time) bool { return true },
		BitrateLimit: func(*core.Viewer) int { return 0 },
		Progress:     &fakeProgress{},
		OnTimeline:   func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
		Events:       bus,
		Now:          func() time.Time { return *now },
	})
	if err != nil {
		t.Fatalf("NewBroker: %v", err)
	}
	t.Cleanup(func() { b.Close(context.Background()) })

	const sessionID = "sess-direct-1"
	const grant = "secret-session-grant-token"
	b.mu.Lock()
	b.sessions[sessionID] = &brokerSession{
		public: frontend.Session{
			ID:       sessionID,
			Protocol: protocol,
			ViewerID: viewer.ID,
			Item:     101,
		},
		grant:    grant,
		playID:   "play-1",
		format:   frontend.StreamDirect,
		decision: core.Decision{Kind: core.DecisionDirectPlay},
		opts:     core.DecideOptions{DirectPlay: true},
	}
	b.mu.Unlock()
	return b, sessionID, grant
}

func TestDirectDeliveryGrantUsesCredentialFreeFirstHop(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	pb := &redirectProbePlayback{
		fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{}},
		link:         core.DirectSourceLink{URL: "https://cdn.example/movie.mkv", Edge: "cdn.example"},
		allow:        true,
	}
	b, sessionID, grant := newDirectDeliveryBroker(t, &now, "jellyfin", pb)

	// Hop 1: client hits a mounted /jellyfin/sessions/media/{id}/{grant}/file
	// route (StripPrefix strips /jellyfin from r.URL.Path while RequestURI keeps
	// the mounted wire path).
	req1 := httptest.NewRequest(http.MethodGet, "/jellyfin/sessions/media/"+sessionID+"/"+grant+"/file?ignored=1", nil)
	req1.URL.Path = "/sessions/media/" + sessionID + "/" + grant + "/file"
	req1.Header.Set("Range", "bytes=0-1023")
	rec1 := httptest.NewRecorder()
	b.ServeMediaFor("jellyfin", rec1, req1)

	if rec1.Code != http.StatusTemporaryRedirect {
		t.Fatalf("hop 1 status = %d, want 307", rec1.Code)
	}
	loc1 := rec1.Header().Get("Location")
	if !strings.HasPrefix(loc1, "../direct/") || !strings.HasSuffix(loc1, "/file") {
		t.Fatalf("hop 1 Location = %q, want ../direct/<token>/file", loc1)
	}
	if strings.Contains(loc1, grant) || strings.Contains(loc1, "?") {
		t.Fatalf("hop 1 Location %q must not carry grant or query", loc1)
	}
	if rec1.Header().Get("Cache-Control") != "no-store" || rec1.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("hop 1 headers = Cache-Control:%q Referrer-Policy:%q", rec1.Header().Get("Cache-Control"), rec1.Header().Get("Referrer-Policy"))
	}
	if pb.previewCalls != 1 || pb.finalCalls != 0 {
		t.Fatalf("hop 1 previewCalls=%d finalCalls=%d, want 1/0", pb.previewCalls, pb.finalCalls)
	}

	// Resolving the relative Location against the mounted wire URL keeps /jellyfin
	// and drops both the live session grant and query parameters.
	baseURL, _ := url.Parse("https://ether.example/jellyfin/sessions/media/" + sessionID + "/" + grant + "/file?ignored=1")
	resolved, err := baseURL.Parse(loc1)
	if err != nil {
		t.Fatalf("resolve %q: %v", loc1, err)
	}
	if !strings.HasPrefix(resolved.Path, "/jellyfin/sessions/media/"+sessionID+"/direct/") || !strings.HasSuffix(resolved.Path, "/file") {
		t.Fatalf("resolved hop 2 path = %q", resolved.Path)
	}
	if strings.Contains(resolved.String(), grant) || resolved.RawQuery != "" {
		t.Fatalf("resolved hop 2 URL %q leaked grant or query", resolved.String())
	}
	hopPath := strings.TrimPrefix(resolved.Path, "/jellyfin")

	// Hop 2 with mixed credentials must be refused (404) without redirecting.
	mixed := httptest.NewRequest(http.MethodGet, resolved.Path, nil)
	mixed.URL.Path = hopPath
	mixed.Header.Set("Authorization", "Bearer standing-token")
	recMixed := httptest.NewRecorder()
	b.ServeMediaFor("jellyfin", recMixed, mixed)
	if recMixed.Code != http.StatusNotFound {
		t.Fatalf("hop 2 with Authorization status = %d, want 404", recMixed.Code)
	}

	// Hop 2 with any query string (even non-credential or bare '?') must be refused (404).
	for _, suffix := range []string{"?extra=1", "?", "?api_key=standing-secret"} {
		withQuery := httptest.NewRequest(http.MethodGet, resolved.Path+suffix, nil)
		withQuery.URL.Path = hopPath
		recQuery := httptest.NewRecorder()
		b.ServeMediaFor("jellyfin", recQuery, withQuery)
		if recQuery.Code != http.StatusNotFound || recQuery.Header().Get("Location") != "" {
			t.Fatalf("hop 2 with query %q: status=%d location=%q, want 404", suffix, recQuery.Code, recQuery.Header().Get("Location"))
		}
	}

	// Clean Hop 2 consumes the single-use token and redirects to the source.
	req2 := httptest.NewRequest(http.MethodGet, resolved.Path, nil)
	req2.URL.Path = hopPath
	req2.Header.Set("Range", "bytes=0-1023")
	rec2 := httptest.NewRecorder()
	b.ServeMediaFor("jellyfin", rec2, req2)
	if rec2.Code != http.StatusTemporaryRedirect {
		t.Fatalf("hop 2 status = %d, want 307", rec2.Code)
	}
	if got := rec2.Header().Get("Location"); got != pb.link.URL {
		t.Fatalf("hop 2 Location = %q, want %q", got, pb.link.URL)
	}
	if pb.finalCalls != 1 || pb.lastRange != "bytes=0-1023" {
		t.Fatalf("hop 2 finalCalls=%d range=%q", pb.finalCalls, pb.lastRange)
	}

	// Replaying the spent hop token returns 404 (token was consumed before 307).
	replay := httptest.NewRequest(http.MethodGet, resolved.Path, nil)
	replay.URL.Path = hopPath
	recReplay := httptest.NewRecorder()
	b.ServeMediaFor("jellyfin", recReplay, replay)
	if recReplay.Code != http.StatusNotFound {
		t.Fatalf("replayed hop status = %d, want 404", recReplay.Code)
	}
}

func TestDirectDeliveryHopExpiryRelayFallbackAndGrantRefusal(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	pb := &redirectProbePlayback{
		fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{}},
		link:         core.DirectSourceLink{URL: "https://cdn.example/movie.mkv", Edge: "cdn.example"},
		allow:        true,
	}
	b, sessionID, grant := newDirectDeliveryBroker(t, &now, "vela", pb)

	// Mint a hop then advance past TTL: expired hop must return 404.
	req1 := httptest.NewRequest(http.MethodGet, "/sessions/media/"+sessionID+"/"+grant+"/file", nil)
	rec1 := httptest.NewRecorder()
	b.ServeMediaFor("vela", rec1, req1)
	if rec1.Code != http.StatusTemporaryRedirect {
		t.Fatalf("hop 1 status = %d, want 307", rec1.Code)
	}
	hopPath := "/sessions/media/" + sessionID + "/" + strings.TrimPrefix(rec1.Header().Get("Location"), "../")
	now = now.Add(directDeliveryHopTTL + time.Second)
	recExpired := httptest.NewRecorder()
	b.ServeMediaFor("vela", recExpired, httptest.NewRequest(http.MethodGet, hopPath, nil))
	if recExpired.Code != http.StatusNotFound {
		t.Fatalf("expired hop status = %d, want 404", recExpired.Code)
	}

	// If MediaRedirect declines on Hop 2 (e.g., second viewer joined), Hop 2
	// seamlessly falls back to relayed bytes instead of failing the player.
	recMint2 := httptest.NewRecorder()
	b.ServeMediaFor("vela", recMint2, httptest.NewRequest(http.MethodGet, "/sessions/media/"+sessionID+"/"+grant+"/file", nil))
	hopPath2 := "/sessions/media/" + sessionID + "/" + strings.TrimPrefix(recMint2.Header().Get("Location"), "../")
	pb.allow = false
	recFallback := httptest.NewRecorder()
	b.ServeMediaFor("vela", recFallback, httptest.NewRequest(http.MethodGet, hopPath2, nil))
	if recFallback.Code != http.StatusOK || recFallback.Body.String() != "relayed-bytes" || pb.rangeCalls != 1 {
		t.Fatalf("hop 2 fallback status=%d body=%q rangeCalls=%d", recFallback.Code, recFallback.Body.String(), pb.rangeCalls)
	}

	// An unexpected wire URL carrying the session grant (not ending in
	// /sessions/media/{id}/{grant}/file) must refuse redirect and relay.
	pb.allow = true
	weird := httptest.NewRequest(http.MethodGet, "/Videos/101/stream?g="+grant, nil)
	weird.URL.Path = "/sessions/media/" + sessionID + "/" + grant + "/file"
	recWeird := httptest.NewRecorder()
	b.ServeMediaFor("vela", recWeird, weird)
	if recWeird.Code != http.StatusOK || recWeird.Body.String() != "relayed-bytes" {
		t.Fatalf("unexpected grant-bearing URL status=%d body=%q, want 200 relay", recWeird.Code, recWeird.Body.String())
	}

	// An alias URL carrying a query credential must refuse redirect and relay.
	credAlias := httptest.NewRequest(http.MethodGet, "/Videos/101/stream?Static=true&api_key=standing-secret", nil)
	credAlias.URL.Path = "/sessions/media/" + sessionID + "/" + grant + "/file"
	recCred := httptest.NewRecorder()
	b.ServeMediaFor("vela", recCred, credAlias)
	if recCred.Code != http.StatusOK || recCred.Body.String() != "relayed-bytes" {
		t.Fatalf("query-credential alias status=%d body=%q, want 200 relay", recCred.Code, recCred.Body.String())
	}
}

func TestMediaBrowserOriginalAliasUsesCredentialFreeHop(t *testing.T) {
	for _, tc := range []struct {
		protocol frontend.Protocol
		path     string
	}{
		{"jellyfin", "/proxy/jellyfin/Videos/item/stream?Static=true&api_key=secret"},
		{"emby", "/proxy/emby/Videos/item/stream.mkv?static=true&api_key=secret"},
		{"emby", "/proxy/emby/sessions/lazy/lazy-secret/file"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
			pb := &redirectProbePlayback{
				fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{}},
				link:         core.DirectSourceLink{URL: "https://cdn.example/movie.mkv", Edge: "cdn.example"},
				allow:        true,
			}
			b, id, grant := newDirectDeliveryBroker(t, &now, tc.protocol, pb)
			request := func(mode string) (*httptest.ResponseRecorder, *http.Request) {
				r := httptest.NewRequest(http.MethodGet, tc.path, nil)
				r.URL.Path = "/sessions/media/" + id + "/" + grant + "/file"
				r.Header.Set("Range", "bytes=100-")
				r.Header.Set("Sec-Fetch-Mode", mode)
				out := httptest.NewRecorder()
				b.ServeMediaFor(tc.protocol, out, r)
				return out, r
			}
			browser, _ := request("cors")
			if browser.Code != http.StatusOK || pb.previewCalls != 0 {
				t.Fatalf("CORS read: status=%d preview calls=%d", browser.Code, pb.previewCalls)
			}
			first, r := request("")
			wire, _ := url.Parse(r.RequestURI)
			hop, err := wire.Parse(first.Header().Get("Location"))
			mount := "/proxy/" + string(tc.protocol)
			if first.Code != http.StatusTemporaryRedirect || err != nil ||
				!strings.HasPrefix(hop.Path, mount+"/sessions/media/"+id+"/direct/") ||
				hop.RawQuery != "" || strings.Contains(hop.Path, grant) || strings.Contains(hop.Path, "secret") {
				t.Fatalf("status=%d hop=%v err=%v", first.Code, hop, err)
			}
			next := httptest.NewRequest(http.MethodGet, hop.Path, nil)
			next.URL.Path = strings.TrimPrefix(hop.Path, mount)
			next.Header.Set("Range", r.Header.Get("Range"))
			out := httptest.NewRecorder()
			b.ServeMediaFor(tc.protocol, out, next)
			if out.Code != http.StatusTemporaryRedirect || out.Header().Get("Location") != pb.link.URL || pb.lastRange != "bytes=100-" {
				t.Fatalf("status=%d destination=%q range=%q", out.Code, out.Header().Get("Location"), pb.lastRange)
			}
		})
	}
}

func TestStaticReadRedirectSurvivesRangeIdleTimeout(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	db := store.OpenTest(t)
	users, err := auth.New(ctx, db, auth.Options{})
	if err != nil {
		t.Fatal(err)
	}
	local, err := identity.NewLocal(db)
	if err != nil {
		t.Fatal(err)
	}
	viewerID, err := local.CreateViewer(ctx, "static-redirect-viewer", "password-1234")
	if err != nil {
		t.Fatal(err)
	}
	if err := users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	active := users.ActiveUser
	grants, err := identity.NewGrants(db, users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	token, err := grants.Issue(ctx, viewerID, nil, "jellyfin", core.Device{ID: "infuse-1"})
	if err != nil {
		t.Fatal(err)
	}
	events := NewEventBus(nil, active)
	defer events.Close()
	pb := &redirectProbePlayback{
		fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 4},
		link:         core.DirectSourceLink{URL: "https://cdn.example/movie.mkv", Edge: "cdn.example"},
		allow:        true,
	}
	lookup := func(_ context.Context, _ *core.Viewer, _ core.Device, key core.RatingKey) (*core.Title, error) {
		return &core.Title{Key: key, Type: core.TypeMovie}, nil
	}
	var clock atomic.Int64
	clock.Store(time.Now().UnixNano())
	now := func() time.Time { return time.Unix(0, clock.Load()) }
	b, err := NewBroker(BrokerDeps{
		SurfacePolicy: testSessionPolicy,
		Events:        events,
		Playback:      pb,
		Transcoder:    fakeBrokerTranscoder{},
		Progress:      &fakeProgress{},
		ActiveViewer:  active,
		CanPlay:       func(*core.Viewer, bool, time.Time) bool { return true },
		BitrateLimit:  func(*core.Viewer) int { return 0 },
		OnTimeline:    func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
		Lookup:        lookup,
		MediaLookup:   lookup,
		Now:           now,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close(context.Background())
	lazy, err := NewLazyStreams(db, b, "jellyfin", grants, time.Hour, func(*http.Request) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	surface := mediabrowser.Jellyfin{MachineID: "test"}
	inst, err := surface.Mount(ctx, frontend.Host{
		Identity: frontendtest.Identity{ResolveFunc: func(ctx context.Context, tok string) (*core.Viewer, error) {
			return grants.Resolve(ctx, "jellyfin", tok)
		}},
		Sessions:     BindSurface(b, "jellyfin"),
		LazyStreams:  lazy,
		Capabilities: frontendtest.Capabilities{},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close(ctx)

	sessionCount := func() int {
		viewer, err := active(ctx, viewerID)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := b.Sessions(ctx, frontend.SessionAccess{Viewer: viewer, Device: core.Device{ID: "infuse-1"}, Protocol: "jellyfin"})
		if err != nil {
			t.Fatal(err)
		}
		return len(rows)
	}

	// Step 1: Hop 1 on /Videos/{id}/stream?Static=true&api_key=...
	streamURL := "/Videos/" + ids.RatingKeyGUID(1) + "/stream?Static=true&DeviceId=infuse-1&api_key=" + token
	req1 := httptest.NewRequest(http.MethodGet, streamURL, nil).WithContext(ctx)
	req1.Header.Set("Range", "bytes=0-1023")
	rec1 := httptest.NewRecorder()
	inst.Handler().ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusTemporaryRedirect {
		t.Fatalf("hop 1 status = %d, want 307 (body %q)", rec1.Code, rec1.Body.String())
	}
	base, _ := url.Parse("https://ether.example" + streamURL)
	hop2URL, err := base.Parse(rec1.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parse hop 1 Location: %v", err)
	}

	// Step 2: Hop 2 redirects to CDN.
	req2 := httptest.NewRequest(http.MethodGet, hop2URL.Path, nil).WithContext(ctx)
	req2.Header.Set("Range", "bytes=0-1023")
	rec2 := httptest.NewRecorder()
	inst.Handler().ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusTemporaryRedirect || rec2.Header().Get("Location") != pb.link.URL {
		t.Fatalf("hop 2 status=%d location=%q, want 307 %q", rec2.Code, rec2.Header().Get("Location"), pb.link.URL)
	}

	// Step 3: Advancing past rangeIdleTimeout must NOT reap the redirected session.
	clock.Add(int64(rangeIdleTimeout + time.Minute))
	b.expireRangeSessions()
	if got := sessionCount(); got != 1 {
		t.Fatalf("redirected StaticRead session count after idle timeout = %d, want 1", got)
	}

	// Step 4: Once playback expires the abandoned session, expireRangeSessions cleans up.
	pb.fakePlayback.mu.Lock()
	clear(pb.fakePlayback.sessions)
	pb.fakePlayback.mu.Unlock()
	b.expireRangeSessions()
	if got := sessionCount(); got != 0 {
		t.Fatalf("abandoned redirected session count after playback expiry = %d, want 0", got)
	}

	// Step 5: Falling back to relay on Hop 2 re-enables 10s rangeIdleTimeout.
	streamURL2 := "/Videos/" + ids.RatingKeyGUID(2) + "/stream?Static=true&DeviceId=infuse-1&api_key=" + token
	req3 := httptest.NewRequest(http.MethodGet, streamURL2, nil).WithContext(ctx)
	req3.Header.Set("Range", "bytes=0-1023")
	rec3 := httptest.NewRecorder()
	inst.Handler().ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusTemporaryRedirect {
		t.Fatalf("second hop 1 status = %d, want 307", rec3.Code)
	}
	base2, _ := url.Parse("https://ether.example" + streamURL2)
	hop2URL2, err := base2.Parse(rec3.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parse second hop 1 Location: %v", err)
	}
	pb.allow = false
	req4 := httptest.NewRequest(http.MethodGet, hop2URL2.Path, nil).WithContext(ctx)
	req4.Header.Set("Range", "bytes=0-1023")
	rec4 := httptest.NewRecorder()
	inst.Handler().ServeHTTP(rec4, req4)
	if rec4.Code != http.StatusOK || rec4.Body.String() != "relayed-bytes" {
		t.Fatalf("hop 2 fallback status=%d body=%q, want 200 relayed-bytes", rec4.Code, rec4.Body.String())
	}
	clock.Add(int64(rangeIdleTimeout))
	b.expireRangeSessions()
	if got := sessionCount(); got != 0 {
		t.Fatalf("relayed fallback StaticRead session count after rangeIdleTimeout = %d, want 0", got)
	}
}

func TestSourceErrorRecordsRedirectFailedAcrossStoppedPaths(t *testing.T) {
	t.Run("ReportItemProgress notifies RedirectFailed before stop", func(t *testing.T) {
		now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
		pb := &redirectProbePlayback{
			fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{}},
			link:         core.DirectSourceLink{URL: "https://cdn.example/movie.mkv", Edge: "cdn.example"},
			allow:        true,
		}
		b, sessionID, _ := newDirectDeliveryBroker(t, &now, "jellyfin", pb)
		b.mu.Lock()
		b.sessions[sessionID].public.Device = core.Device{ID: "infuse-1"}
		b.sessions[sessionID].clientID = clientKey("jellyfin", core.Device{ID: "infuse-1"})
		b.mu.Unlock()

		access := frontend.SessionAccess{
			Viewer:   &core.Viewer{ID: 7, Username: "alice"},
			Device:   core.Device{ID: "infuse-1"},
			Protocol: "jellyfin",
		}
		err := b.ReportItemProgress(context.Background(), access, 101, frontend.Timeline{
			State:       "stopped",
			SourceError: true,
		})
		if err != nil {
			t.Fatalf("ReportItemProgress: %v", err)
		}
		if len(pb.failedIDs) != 1 || pb.failedIDs[0] != "play-1" {
			t.Fatalf("RedirectFailed IDs = %v, want [play-1]", pb.failedIDs)
		}
		b.mu.Lock()
		_, stillLive := b.sessions[sessionID]
		b.mu.Unlock()
		if stillLive {
			t.Fatalf("session %q still live after stopped ReportItemProgress", sessionID)
		}
	})

	t.Run("Report notifies RedirectFailed when originalAwaitingProgress stops early", func(t *testing.T) {
		now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
		pb := &redirectProbePlayback{
			fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{}},
			link:         core.DirectSourceLink{URL: "https://cdn.example/movie.mkv", Edge: "cdn.example"},
			allow:        true,
		}
		b, sessionID, _ := newDirectDeliveryBroker(t, &now, "emby", pb)
		b.mu.Lock()
		b.sessions[sessionID].public.Device = core.Device{ID: "emby-tv"}
		b.sessions[sessionID].clientID = clientKey("emby", core.Device{ID: "emby-tv"})
		b.sessions[sessionID].originalAwaitingProgress = true
		b.mu.Unlock()

		access := frontend.SessionAccess{
			Viewer:   &core.Viewer{ID: 7, Username: "alice"},
			Device:   core.Device{ID: "emby-tv"},
			Protocol: "emby",
		}
		err := b.Report(context.Background(), access, sessionID, frontend.Timeline{
			State:       "stopped",
			SourceError: true,
		})
		if err != nil {
			t.Fatalf("Report: %v", err)
		}
		if len(pb.failedIDs) != 1 || pb.failedIDs[0] != "play-1" {
			t.Fatalf("RedirectFailed IDs = %v, want [play-1]", pb.failedIDs)
		}
	})
}

// Another server can't know that a hop was used, so it takes one only as long
// as the server that made it would have.
func TestForeignHopRunsOut(t *testing.T) {
	const grant = "the-play-grant"
	var maker, other directDeliveryHopStore
	minted := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	token := maker.mint(minted, "session", "vela", 7, "play", grant)
	good := func(s *directDeliveryHopStore, at time.Time, token string) bool {
		return s.foreign(at, token, grant, "session", "vela", 7)
	}
	if !good(&other, minted.Add(directDeliveryHopTTL-time.Second), token) {
		t.Fatal("another server refused a hop that still lives")
	}
	if good(&other, minted.Add(directDeliveryHopTTL), token) {
		t.Fatal("another server took a hop that has run out")
	}
	if good(&maker, minted, token) {
		t.Fatal("a server took its own hop as another's")
	}
	parts := strings.Split(token, ".")
	parts[1] = strconv.FormatInt(minted.Add(time.Hour).Unix(), 36)
	if good(&other, minted, strings.Join(parts, ".")) {
		t.Fatal("a later end was accepted")
	}
}
