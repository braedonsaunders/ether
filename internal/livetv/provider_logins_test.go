package livetv

import (
	"bytes"
	"context"
	"encoding/json"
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
	"github.com/braedonsaunders/ether/internal/store"
)

// Two nodes compete for provider slots. Viewers on the same local channel
// share one lease; other channels never exceed the panel's per-login maximum.
func TestProviderLoginLeaseInvariant(t *testing.T) {
	s := testService(t, Options{})
	other := testService(t, Options{DB: s.o.DB})
	src := Source{ID: "pool", Auth: &SourceAuth{Type: "xtream", Server: "https://panel.example", Username: "first", Password: "secret"}, Account: &ProviderAccount{Status: "Active", MaxConnections: 1}, Logins: []ProviderLogin{{ID: "second", Username: "second", Password: "another", Account: &ProviderAccount{Status: "Active", MaxConnections: 1}}}}
	for _, node := range []*Service{s, other} {
		node.setSourceEntry(src.ID, authEntry{pool: &src, at: time.Now()})
	}
	ctx := context.Background()
	raw := "https://panel.example/live/first/secret/1.ts"
	l, err := s.leaseLogin(ctx, src.ID, raw, http.Header{})
	if err != nil {
		t.Fatal(err)
	}
	shared, err := s.leaseLogin(ctx, src.ID, raw, http.Header{})
	if err != nil || shared != l {
		t.Fatalf("channel did not share: %v", err)
	}
	s.releaseLogin(shared)
	if release, err := s.reserveVODProvider(ctx, src.ID, 1, false); !errors.Is(err, ErrProviderBusy) {
		if release != nil {
			release()
		}
		t.Fatalf("VOD bypassed primary login capacity: %v", err)
	}
	var mu sync.Mutex
	var leases []*loginLease
	var owners []*Service
	var unexpected []error
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			node := s
			if i%2 == 1 {
				node = other
			}
			lease, err := node.leaseLogin(ctx, src.ID, fmt.Sprintf("https://panel.example/live/first/secret/%d.ts", i+2), http.Header{})
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				leases = append(leases, lease)
				owners = append(owners, node)
			} else if !errors.Is(err, ErrProviderBusy) {
				unexpected = append(unexpected, err)
			}
		}(i)
	}
	wg.Wait()
	if len(unexpected) > 0 || len(leases) != 1 {
		t.Fatalf("slot cap: %d leases, errors %v", len(leases), unexpected)
	}
	if leases[0].login == l.login || leases[0].raw == raw {
		t.Fatal("did not substitute the other login")
	}
	for i, lease := range leases {
		owners[i].releaseLogin(lease)
	}
	s.loginRefused(l, "", http.StatusForbidden, 0)
	s.releaseLogin(l)
	fallback, err := s.leaseLogin(ctx, src.ID, raw, http.Header{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.releaseLogin(fallback)
	if fallback.login == l.login {
		t.Fatal("failed login reused")
	}
	var count int
	if err := s.o.DB.QueryRow(`SELECT COUNT(*) FROM livetv_login_slots WHERE until_ms>?`, time.Now().UnixMilli()).Scan(&count); err != nil || count != 1 {
		t.Fatalf("slots: %d %v", count, err)
	}
	t.Run("HTTP failover", exerciseProviderLoginHTTPFailover)
	t.Run("playlist matching", func(t *testing.T) {
		primary := []Channel{{ID: "a", Name: "News", GuideID: "news", StreamURL: "https://a.example/1.ts"}}
		mapped, err := matchLoginLineup(primary, []Channel{{ID: "b", GuideID: "news", StreamURL: "https://b.example/2.ts"}})
		if err != nil || mapped[tapKey(primary[0].StreamURL, nil)] != "https://b.example/2.ts" {
			t.Fatalf("mapping: %v %v", mapped, err)
		}
		if _, err = matchLoginLineup(primary, nil); err == nil {
			t.Fatal("mismatch accepted")
		}
	})
}

func exerciseProviderLoginHTTPFailover(t *testing.T) {
	t.Helper()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/first/") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if strings.HasSuffix(r.URL.Path, ".m3u8") {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\n1.ts\n"))
			return
		}
		w.Header().Set("Content-Type", "video/mp2t")
		for {
			if _, err := w.Write([]byte("shared\x00provider-media")); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(time.Millisecond):
			}
		}
	}))
	defer up.Close()
	s := testService(t, Options{HTTPClient: up.Client()})
	src := Source{ID: "http-pool", Name: "Provider", Auth: &SourceAuth{Type: "xtream", Server: up.URL, Username: "first", Password: "secret"}, Account: &ProviderAccount{Status: "Active", MaxConnections: 1}, Logins: []ProviderLogin{{ID: "second", Username: "second", Password: "other", Account: &ProviderAccount{Status: "Active", MaxConnections: 1}}}}
	b, err := s.encodeSource(src)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.o.DB.Exec(`INSERT INTO livetv_sources(id,data) VALUES(?,?)`, src.ID, b); err != nil {
		t.Fatal(err)
	}
	c := Channel{ID: "news", SourceID: src.ID, Kind: "iptv"}
	input := StreamSource{ID: stableID(c.ID, "playlist"), URL: up.URL + "/live/first/secret/1.ts", Enabled: true}
	ss := &session{ctx: s.serviceContext(), info: SessionInfo{Channel: c}, inputSource: input, inputURL: input.URL, inputHeaders: http.Header{}}
	if err = s.grantInput(ss, input, http.Header{}); err != nil {
		t.Fatal(err)
	}
	defer s.revokeInput(ss)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	body, _, err := s.sniffInput(ctx, ss, 8)
	if err != nil || string(body) != "shared\x00p" {
		t.Fatalf("HTTP login failover: %q %v", body, err)
	}
	if g := s.sessionGrant(ss); g == nil || g.provider.provider.LoginID != "second" {
		t.Fatal("probe grant still attributes the failed primary login")
	}
	s.revokeInput(ss)

	// HLS passthrough fetches from the upstream directly. It must hold the
	// selected login itself and open that login's URL, just like the relay.
	input.URL = up.URL + "/live/first/secret/1.m3u8"
	p := &passthroughProducer{s: s, c: c, log: s.logger(), tl: newOwnedTimeline(c.ID, s.logger(), nil, 0, nil)}
	if err = p.open(ctx, input, input.URL, nil, false); err != nil {
		t.Fatal("HLS passthrough failed to open the serving login")
	}
	defer s.releaseLogin(p.login)
	active := p.servingProvider().active
	if active.provider.LoginID != "second" || active.provider.LoginLabel != "se***" || active.provider.LoginSlot != 1 {
		t.Fatal("HLS passthrough did not attribute the selected login")
	}
}

// Provider attribution crosses two JSON APIs and must survive an input
// switch without serializing the credentials used to obtain either lease.
func TestLiveProviderActivityShapeAndMasking(t *testing.T) {
	xtream := &Source{Auth: &SourceAuth{Type: "xtream", Username: "jordan", Password: "xtream-password"},
		Logins: []ProviderLogin{{ID: "other", Username: "ø", Password: "other-password"}}}
	m3u := &Source{PlaylistURL: "https://playlist-user:playlist-password@m3u.example/live/token.m3u?token=query-secret",
		Logins: []ProviderLogin{{ID: "other", PlaylistURL: "https://other.example/list?token=other-secret"}}}

	for _, tc := range []struct {
		src   *Source
		login ProviderLogin
		want  string
	}{
		{xtream, ProviderLogin{ID: "primary"}, "jo***"},
		{xtream, xtream.Logins[0], "***"},
		{xtream, ProviderLogin{ID: "other", Username: "jordy", Label: "Sports"}, "Sports"},
		{m3u, ProviderLogin{ID: "primary"}, "m3u.example"},
		{m3u, ProviderLogin{ID: "other", Label: m3u.Logins[0].PlaylistURL, PlaylistURL: m3u.Logins[0].PlaylistURL}, "other.example"},
		{m3u, ProviderLogin{ID: "other", Label: "other-secret", PlaylistURL: m3u.Logins[0].PlaylistURL}, "other.example"},
		{&Source{Auth: xtream.Auth}, ProviderLogin{ID: "primary"}, ""},
	} {
		if got := providerLoginLabel(tc.src, tc.login); got != tc.want {
			t.Errorf("provider login label = %q, want %q", got, tc.want)
		}
	}

	var tracker providerTracker
	tracker.set(providerForInput(authEntry{name: "Sports playlist"}, StreamSource{ID: "m3u"}, nil))
	lease := &loginLease{source: "xtream", login: "internal-key", accountID: "primary", slot: 1, limit: 3, raw: "https://panel.example/live/jordan/xtream-password/1.ts", label: providerLoginLabel(xtream, ProviderLogin{ID: "primary"})}
	active := providerForInput(authEntry{name: "Sports provider"}, StreamSource{ID: "xtream"}, lease)
	tracker.set(active)
	tracker.set(active) // a reopen using the same source and login preserves the last switch

	usage := map[providerLoginKey]int{active.loginKey: 2}
	var owner, viewer SessionInfo
	tracker.current.Load().attachSession(&owner, true, usage)
	tracker.current.Load().attachSession(&viewer, false, usage)
	if viewer.ActiveSourceID != "xtream" || viewer.Provider != nil || viewer.PreviousProvider != nil {
		t.Fatal("provider details must be limited to the owner")
	}
	for _, value := range []any{
		owner,
		core.PlaySession{LiveChannel: &core.LiveChannel{Provider: owner.Provider, PreviousProvider: owner.PreviousProvider}},
	} {
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		var payload struct {
			Provider         *core.LiveProvider
			PreviousProvider *core.LiveProviderIdentity
			LiveChannel      *core.LiveChannel
		}
		if err := json.Unmarshal(data, &payload); err != nil {
			t.Fatal(err)
		}
		if payload.LiveChannel != nil {
			payload.Provider, payload.PreviousProvider = payload.LiveChannel.Provider, payload.LiveChannel.PreviousProvider
		}
		p := payload.Provider
		if p == nil || p.SourceName != "Sports provider" || p.LoginID != "primary" || p.LoginLabel != "jo***" ||
			p.LoginSlot != 2 || p.LoginLimit != 3 || p.LocalInUse == nil || *p.LocalInUse != 2 ||
			payload.PreviousProvider == nil || payload.PreviousProvider.SourceName != "Sports playlist" {
			t.Fatal("provider JSON fields did not round-trip")
		}
		for _, secret := range []string{"jordan", "xtream-password", "panel.example", "internal-key"} {
			if bytes.Contains(data, []byte(secret)) {
				t.Fatal("provider JSON contained private input data")
			}
		}
	}
}

// The tune blames the account only when the provider reports every login
// disabled or expired; a login that could not be read at the last import says
// nothing about the account, so it is tried.
func TestProviderLoginInactiveOnlyWhenProviderSaysSo(t *testing.T) {
	ctx := context.Background()
	raw := "https://panel.example/live/first/secret/1.ts"
	expired := time.Now().Add(-time.Hour)
	cases := []struct {
		name     string
		src      Source
		inactive bool
	}{
		{"all disabled or expired", Source{ID: "a", Auth: &SourceAuth{Type: "xtream", Server: "https://panel.example", Username: "first", Password: "secret"},
			Account: &ProviderAccount{Status: "Disabled"},
			Logins:  []ProviderLogin{{ID: "second", Username: "second", Password: "x", Account: &ProviderAccount{Status: "Active", ExpiresAt: &expired}}}}, true},
		{"playlist unreachable", Source{ID: "b", Auth: &SourceAuth{Type: "xtream", Server: "https://panel.example", Username: "first", Password: "secret"},
			Account: &ProviderAccount{Status: "Disabled"},
			Logins:  []ProviderLogin{{ID: "second", Username: "second", Password: "x", Error: "could not fetch this login's playlist"}}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := testService(t, Options{})
			src := tc.src
			s.setSourceEntry(src.ID, authEntry{pool: &src, at: time.Now()})
			_, err := s.leaseLogin(ctx, src.ID, raw, http.Header{})
			if got := errors.Is(err, ErrProviderAccountInactive); got != tc.inactive {
				t.Fatalf("lease error %v: inactive=%v, want %v", err, got, tc.inactive)
			}
			if !tc.inactive && err != nil {
				t.Fatalf("lease error %v, want the other login", err)
			}
			if code := Diagnose("tune", err).Code; tc.inactive && code != "provider_account_inactive" {
				t.Fatalf("diagnosis %q", code)
			}
		})
	}
}

// A real Xtream refresh must carry explicit panel-reported inactive statuses
// through to the login pool without misclassifying them as fetch failures,
// while a panel that couldn't be reached keeps nobody out.
func TestProviderLoginInactiveThroughXtreamRefresh(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name          string
		primaryStatus string // empty => HTTP 500
		secondStatus  string // empty => HTTP 500
		wantInactive  bool
		wantSecondErr bool
	}{
		{"all explicitly disabled", "Disabled", "Disabled", true, false},
		{"primary disabled secondary expired", "Disabled", "Expired", true, false},
		{"secondary unreachable is tried", "Disabled", "", false, true},
		{"primary unreachable is tried", "", "Disabled", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			statuses := map[string]string{"first": "Active", "second": "Active"}
			panel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/xmltv.php" {
					_, _ = w.Write([]byte(`<?xml version="1.0"?><tv></tv>`))
					return
				}
				if r.URL.Path != "/player_api.php" {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				q := r.URL.Query()
				switch q.Get("action") {
				case "get_live_categories":
					_, _ = w.Write([]byte(`[{"category_id":"1","category_name":"News"}]`))
				case "get_live_streams":
					_, _ = w.Write([]byte(`[{"num":1,"name":"News One","stream_type":"live","stream_id":101,"category_id":"1"}]`))
				case "":
					mu.Lock()
					st := statuses[q.Get("username")]
					mu.Unlock()
					if st == "" {
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					_, _ = fmt.Fprintf(w, `{"user_info":{"auth":1,"status":%q,"max_connections":"1","allowed_output_formats":["ts"]}}`, st)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer panel.Close()

			s := testService(t, Options{HTTPClient: panel.Client()})
			src := Source{
				ID:   "xtream-pool",
				Name: "Panel",
				Auth: &SourceAuth{Type: "xtream", Server: panel.URL, Username: "first", Password: "secret"},
				Logins: []ProviderLogin{
					{ID: "second", Username: "second", Password: "other"},
				},
			}
			if _, err := s.ImportSource(ctx, src); err != nil {
				t.Fatalf("initial import: %v", err)
			}

			mu.Lock()
			statuses["first"] = tc.primaryStatus
			statuses["second"] = tc.secondStatus
			mu.Unlock()

			refreshed, err := s.RefreshSource(ctx, src.ID)
			if err != nil {
				t.Fatalf("refresh: %v", err)
			}
			if len(refreshed.Logins) != 1 {
				t.Fatalf("refreshed logins: %+v", refreshed.Logins)
			}
			if gotErr := refreshed.Logins[0].Error != ""; gotErr != tc.wantSecondErr {
				t.Fatalf("secondary login Error=%q, wantErr=%v", refreshed.Logins[0].Error, tc.wantSecondErr)
			}
			if tc.secondStatus != "" && (refreshed.Logins[0].Account == nil || refreshed.Logins[0].Account.Status != tc.secondStatus) {
				t.Fatalf("secondary account after refresh: %+v, want status %q", refreshed.Logins[0].Account, tc.secondStatus)
			}

			raw := panel.URL + "/live/first/secret/101.ts"
			_, err = s.leaseLogin(ctx, src.ID, raw, http.Header{})
			if got := errors.Is(err, ErrProviderAccountInactive); got != tc.wantInactive {
				t.Fatalf("lease error %v: inactive=%v, want %v", err, got, tc.wantInactive)
			}
			if !tc.wantInactive && err != nil {
				t.Fatalf("lease error %v, want the login the panel said nothing of", err)
			}
			if tc.wantInactive && Diagnose("tune", err).Code != "provider_account_inactive" {
				t.Fatalf("diagnosis %q, want provider_account_inactive", Diagnose("tune", err).Code)
			}
		})
	}
}

// Provider account refusal (ErrProviderAccountInactive) must not count against
// an input's health or put it into cooldown in any playback mode.
func TestProviderAccountInactiveLeavesSourceHealthAlone(t *testing.T) {
	ctx := context.Background()
	setup := func(t *testing.T, opts Options, chMod func(*Channel)) (*Service, Channel, StreamSource) {
		t.Helper()
		s := testService(t, opts)
		src := Source{
			ID:        "inactive-pool",
			Name:      "Inactive Provider",
			LoginPool: true,
			Auth:      &SourceAuth{Type: "xtream", Server: "https://panel.example", Username: "first", Password: "secret"},
			Account:   &ProviderAccount{Status: "Disabled"},
			Logins:    []ProviderLogin{{ID: "second", Username: "second", Password: "x", Account: &ProviderAccount{Status: "Expired"}}},
		}
		b, err := s.encodeSource(src)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.o.DB.Exec(`INSERT INTO livetv_sources(id,data) VALUES(?,?)`, src.ID, b); err != nil {
			t.Fatal(err)
		}
		input := StreamSource{ID: "in1", URL: "https://panel.example/live/first/secret/1.ts", Enabled: true}
		ch := Channel{
			ID:            "ch-inactive",
			Name:          "News",
			Number:        "1",
			Kind:          "iptv",
			SourceID:      src.ID,
			Enabled:       true,
			StreamSources: []StreamSource{input},
		}
		if chMod != nil {
			chMod(&ch)
		}
		saved, err := s.SaveChannel(ctx, ch)
		if err != nil {
			t.Fatal(err)
		}
		return s, saved, saved.StreamSources[0]
	}

	assertUntouched := func(t *testing.T, s *Service, ch Channel, input StreamSource) {
		t.Helper()
		if st := s.sourceStatus(ch.ID, input); st.Failures != 0 || !st.RetryAfter.IsZero() || st.LastError != "" {
			t.Fatalf("source health dirtied: %+v", st)
		}
		if sh, ok := s.sourceHistory(ch.ID, input); ok && (sh.Failures != 0 || sh.OpenFailures != 0 || !sh.RetryAfter.IsZero() || sh.LastError != "") {
			t.Fatalf("source history dirtied: %+v", sh)
		}
	}

	t.Run("direct tune", func(t *testing.T) {
		s, ch, input := setup(t, Options{}, nil)
		for attempt := 1; attempt <= 2; attempt++ {
			_, err := s.Tune(ctx, &core.User{ID: 1}, ch.ID, core.ClientCaps{})
			if !errors.Is(err, ErrProviderAccountInactive) {
				t.Fatalf("attempt %d: got %v (code %q), want ErrProviderAccountInactive", attempt, err, Diagnose("tune", err).Code)
			}
			if code := Diagnose("tune", err).Code; code != "provider_account_inactive" {
				t.Fatalf("attempt %d: diagnosis %q, want provider_account_inactive", attempt, code)
			}
			assertUntouched(t, s, ch, input)
		}
	})

	t.Run("passthrough failover", func(t *testing.T) {
		s, ch, input := setup(t, Options{}, nil)
		p := &passthroughProducer{
			s:   s,
			c:   ch,
			src: input,
			log: s.logger(),
			tl:  newOwnedTimeline(ch.ID, s.logger(), nil, 0, nil),
		}
		if p.failover(ctx) {
			t.Fatal("failover unexpectedly succeeded on inactive account")
		}
		assertUntouched(t, s, ch, input)
	})

	t.Run("relay recover", func(t *testing.T) {
		s, ch, input := setup(t, Options{}, nil)
		ss := &session{
			ctx:          s.serviceContext(),
			info:         SessionInfo{Channel: ch},
			inputSource:  input,
			inputURL:     input.URL,
			inputHeaders: http.Header{},
		}
		p := &relayProducer{s: s, log: s.logger()}
		p.sess.Store(ss)
		p.recover(ctx, "source failed")
		assertUntouched(t, s, ch, input)
	})

	t.Run("broadcast admission", func(t *testing.T) {
		s, ch, input := setup(t, Options{Transcoder: admissionTranscoder{}}, func(c *Channel) {
			c.Stability = stabilityRockSolid
			c.Screens = &ChannelScreens{NoSignal: "card"}
		})
		if !s.coldFallbackAllowed(ch) {
			t.Fatal("test setup expected coldFallbackAllowed")
		}
		admitted, code, _, err := s.admitSteady(ctx, ch)
		if admitted != nil || code != "" {
			if admitted != nil && admitted.link != nil {
				admitted.link.close(s)
			}
			t.Fatalf("expected account refusal instead of admission/slate: admitted=%v code=%q err=%v", admitted != nil, code, err)
		}
		if !errors.Is(err, ErrProviderAccountInactive) {
			t.Fatalf("got %v (code %q), want ErrProviderAccountInactive", err, Diagnose("tune", err).Code)
		}
		assertUntouched(t, s, ch, input)
	})

	t.Run("broadcast planner", func(t *testing.T) {
		s, ch, input := setup(t, Options{Transcoder: admissionTranscoder{}}, nil)
		planner := &providerBroadcastPlanner{
			s:       s,
			channel: ch,
			format:  steadyShapeFor(nil).format,
			ladder:  newSteadyLadder(),
		}
		dec, rel, err := planner.open(ctx)
		if dec != nil {
			_ = dec.Close()
		}
		if rel != nil {
			rel()
		}
		if !errors.Is(err, ErrProviderAccountInactive) {
			t.Fatalf("planner open got %v, want ErrProviderAccountInactive", err)
		}
		if st := planner.ladder.state(input.ID); !st.parked.IsZero() {
			t.Fatalf("planner ladder penalized inactive account: %+v", st)
		}
		assertUntouched(t, s, ch, input)
	})
}

func TestProviderLoginCountsUnmanagedUse(t *testing.T) {
	s := testService(t, Options{})
	src := Source{ID: "pool", LoginPool: true,
		Auth:    &SourceAuth{Type: "xtream", Server: "https://panel.example", Username: "first", Password: "secret"},
		Account: &ProviderAccount{Status: "Active", MaxConnections: 2},
		Logins:  []ProviderLogin{{ID: "second", Username: "second", Password: "another", Account: &ProviderAccount{Status: "Active", MaxConnections: 1}}}}
	s.setSourceEntry(src.ID, authEntry{pool: &src, limit: 3, at: time.Now()})
	ctx := context.Background()
	l1, err := s.leaseLogin(ctx, src.ID, "https://panel.example/live/first/secret/1.ts", http.Header{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.releaseLogin(l1)
	rel, err := s.inputRelay.taps.reserve(src.ID, 3, false)
	if err != nil {
		t.Fatal(err)
	}
	defer rel()
	l2, err := s.leaseLogin(ctx, src.ID, "https://panel.example/live/first/secret/2.ts", http.Header{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.releaseLogin(l2)
	if l2.accountID == "primary" {
		t.Fatal("primary leased a third connection against its limit of two")
	}
}

// A panel counts what is open when it is asked, and that is at an import. A stream that
// ran then must not keep a sign-in full after its end: before Ether refuses somebody for
// that count alone, it asks again. Somebody who really is on it still has it.
func TestAnOldCountOfAProviderKeepsNobodyOut(t *testing.T) {
	ctx := t.Context()
	var mu sync.Mutex
	active, asked, down := 1, 0, false
	panel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/player_api.php" || r.URL.Query().Get("action") != "" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if asked++; down {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = fmt.Fprintf(w, `{"user_info":{"auth":1,"status":"Active","max_connections":"1","active_cons":"%d"}}`, active)
	}))
	defer panel.Close()
	now := time.Now()
	s := testService(t, Options{HTTPClient: panel.Client(), Now: func() time.Time { mu.Lock(); defer mu.Unlock(); return now }})
	src := Source{ID: "one-stream", Name: "Panel", LoginPool: true,
		Auth:    &SourceAuth{Type: "xtream", Server: panel.URL, Username: "first", Password: "secret"},
		Account: &ProviderAccount{Status: "Active", MaxConnections: 1, ActiveConnections: 1, CheckedAt: now.Add(-time.Hour)}}
	b, err := s.encodeSource(src)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.o.DB.ExecContext(ctx, `INSERT INTO livetv_sources(id,data) VALUES(?,?)`, src.ID, b); err != nil {
		t.Fatal(err)
	}
	lease := func(step string, wantBusy bool, wantAsked int) *loginLease {
		t.Helper()
		l, err := s.leaseLogin(ctx, src.ID, panel.URL+"/live/first/secret/101.ts", http.Header{})
		if wantBusy != errors.Is(err, ErrProviderBusy) || !wantBusy && err != nil {
			t.Fatalf("%s: %v, want busy %t", step, err, wantBusy)
		}
		mu.Lock()
		defer mu.Unlock()
		if asked != wantAsked {
			t.Fatalf("%s: the panel was asked %d times, want %d", step, asked, wantAsked)
		}
		return l
	}
	later := func(d time.Duration, open int) {
		mu.Lock()
		defer mu.Unlock()
		now, active = now.Add(d), open
	}
	lease("somebody else watches on it", true, 1)
	lease("asked again at once", true, 1)
	later(loginRecheckAfter, 0)
	l := lease("they have stopped", false, 2)
	later(time.Hour, 1)
	if other, err := s.leaseLogin(ctx, src.ID, panel.URL+"/live/first/secret/102.ts", http.Header{}); !errors.Is(err, ErrProviderBusy) {
		t.Fatalf("a second channel beside Ether's own stream: %v, %v", other, err)
	}
	s.releaseLogin(l)
	s.releaseLogin(lease("Ether's own stream has ended", false, 2))
	mu.Lock()
	s.loginPool.accounts, down = nil, true
	mu.Unlock()
	s.releaseLogin(lease("the panel doesn't answer", false, 3))
	// Its other sign-ins aren't asked after that: one is silent for all.
	later(time.Hour, 1)
	checked := *src.Account
	for _, id := range []string{"second", "third", "fourth", "fifth"} {
		src.Logins = append(src.Logins, ProviderLogin{ID: id, Username: id, Password: "secret", Account: &checked})
	}
	if b, err = s.encodeSource(src); err != nil {
		t.Fatal(err)
	}
	if _, err := s.o.DB.ExecContext(ctx, `UPDATE livetv_sources SET data=? WHERE id=?`, b, src.ID); err != nil {
		t.Fatal(err)
	}
	s.setSourceEntry(src.ID, authEntry{pool: &src, limit: 5, at: time.Now()})
	mu.Lock()
	s.loginPool.accounts = nil
	mu.Unlock()
	for i := range 5 {
		if _, err := s.leaseLogin(ctx, src.ID, fmt.Sprintf("%s/live/first/secret/%d.ts", panel.URL, 201+i), http.Header{}); err != nil {
			t.Fatalf("sign-in %d of a silent panel: %v", i+1, err)
		}
	}
	if asked != 4 {
		t.Fatalf("a silent panel was asked %d times for five sign-ins", asked-3)
	}
	// A tune that has used its time up on another provider goes on without an answer
	// from this one, and leaves nothing behind that nobody said.
	s.loginPool.mu.Lock()
	s.loginPool.accounts, s.loginPool.silent = nil, nil
	s.loginPool.mu.Unlock()
	tx := &deviceSwitch{s: s}
	tx.asked.Store(int64(loginRecheckWait - 100*time.Millisecond))
	late := context.WithValue(ctx, deviceSwitchKey{}, tx)
	if a := s.recheckLogin(late, &src, src.ID, ProviderLogin{ID: "primary"}, &checked); a == nil || a.ActiveConnections != 0 {
		t.Fatalf("a tune without time left: %+v", a)
	}
	if asked != 4 || len(s.loginPool.accounts) != 0 || len(s.loginPool.silent) != 0 {
		t.Fatalf("asked %d times, kept %v and %v", asked, s.loginPool.accounts, s.loginPool.silent)
	}
	if s.recheckLogin(ctx, &src, src.ID, ProviderLogin{ID: "primary"}, &checked); asked != 5 || len(s.loginPool.silent) != 1 {
		t.Fatalf("the next tune asked %d times, silent %v", asked-4, s.loginPool.silent)
	}
}

func TestM3ULoginKeepsStreamsUntilRead(t *testing.T) {
	const news = "#EXTM3U\n#EXTINF:-1 tvg-id=\"news\",News\nhttps://tv.example/news"
	const sport = "\n#EXTINF:-1 tvg-id=\"sport\",Sport\nhttps://tv.example/sport"
	var reply atomic.Value
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := reply.Load().(string)
		if body == "" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		fmt.Fprint(w, body)
	}))
	defer up.Close()
	ctx := t.Context()
	s := testService(t, Options{HTTPClient: up.Client()})
	src := Source{ID: "pool", Name: "Pool", Playlist: news + sport,
		Logins: []ProviderLogin{{ID: "second", PlaylistURL: up.URL}}}
	refresh := func(body string, rows int) {
		t.Helper()
		reply.Store(body)
		if _, err := s.ImportSource(ctx, src); err != nil {
			t.Fatal(err)
		}
		var n int
		if err := s.o.DB.QueryRow("SELECT COUNT(*) FROM livetv_login_streams WHERE login_id='second'").Scan(&n); err != nil || n != rows {
			t.Errorf("saved %d addresses, want %d, err %v", n, rows, err)
		}
	}
	refresh(news+"2"+sport+"2", 2)
	refresh("", 2)
	first, err := s.leaseLogin(ctx, src.ID, "https://tv.example/news", nil)
	if err != nil || first == nil || first.accountID != "primary" {
		t.Fatalf("primary login: %v", err)
	}
	defer s.releaseLogin(first)
	second, err := s.leaseLogin(ctx, src.ID, "https://tv.example/sport", nil)
	if err != nil || second == nil || second.accountID != "second" || second.raw != "https://tv.example/sport2" {
		t.Fatalf("second login after 503: %v", err)
	}
	s.releaseLogin(second)
	src.Playlist = news
	refresh("unreadable", 2)
	refresh(news+"3", 1)
	src.Logins = nil
	refresh("", 0)
}

// A server on its own has nobody to hold a place against.
func TestAStandaloneServerClaimsNoPlaceForItsOnlySignIn(t *testing.T) {
	db := store.OpenTest(t)
	s := testService(t, Options{DB: db})
	l, err := s.leaseLoginFor(t.Context(), authEntry{exists: true, limit: 1}, "one", "http://example.invalid/live.ts", nil, "live")
	if err != nil || l != nil {
		t.Fatal(l, err)
	}
	var places int
	if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM livetv_login_slots").Scan(&places); err != nil || places != 0 {
		t.Fatalf("%d places: %v", places, err)
	}
}
