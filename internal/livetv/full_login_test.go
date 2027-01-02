package livetv

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// saysForbidden reports the provider's own 403, and not that every line is in use.
func saysForbidden(err error) bool {
	var tune *TuneError
	return errors.As(err, &tune) && tune.UpstreamStatus == http.StatusForbidden && !errors.Is(err, ErrProviderBusy)
}

// errProviderAnswer stands for the provider's own refusal, not for a full line.
var errProviderAnswer = errors.New("what the provider answered")

// The panel promises two streams for a sign-in and the provider gives one. A
// second viewer gets the next sign-in, or hears that the provider is full when
// their channel has played before: a channel that never did may not be in the
// package. A refused sign-in is asked once, never again and again.
func TestFullSignInGivesWayToTheNext(t *testing.T) {
	for name, tc := range map[string]struct {
		logins, refusing int // further sign-ins, and how many of those refuse everybody
		played           bool
		want             error
	}{
		"the only one":               {0, 0, true, ErrProviderBusy},
		"the only one, never played": {0, 0, false, errProviderAnswer},
		"a free one":                 {1, 0, false, nil},
		"all others refuse":          {3, 3, true, ErrProviderBusy},
	} {
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			busy, ended, asked := false, false, map[string]int{}
			passwords := map[string]string{"first": "secret"}
			for i := range tc.logins {
				passwords[string(rune('a'+i))] = "other"
			}
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// Ether asks the panel about a sign-in whose stream was refused.
				if q := r.URL.Query(); r.URL.Path == "/player_api.php" && !q.Has("action") && passwords[q.Get("username")] == q.Get("password") && q.Has("password") {
					fmt.Fprint(w, `{"user_info":{"auth":1,"status":"Active","active_cons":"0","max_connections":"2"}}`)
					return
				}
				var login, file string
				if parts := strings.Split(r.URL.Path, "/"); len(parts) == 5 && parts[1] == "live" && parts[3] != "" && passwords[parts[2]] == parts[3] {
					login, file = parts[2], parts[4]
				}
				if file != "1.ts" && file != "2.ts" {
					t.Errorf("asked for something else: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				mu.Lock()
				asked[login]++
				refuse := login == "first" && busy || login != "first" && int(login[0]-'a') < tc.refusing
				if login == "first" && !refuse {
					busy = true
				}
				mu.Unlock()
				if refuse {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				defer func() { mu.Lock(); ended = ended || login == "first"; mu.Unlock() }()
				w.Header().Set("Content-Type", "video/mp2t")
				for r.Context().Err() == nil {
					if _, err := w.Write(make([]byte, 188*50)); err != nil {
						return
					}
					w.(http.Flusher).Flush()
				}
			}))
			defer up.Close()
			s := testService(t, Options{Transcoder: &fakeTranscoder{}, HTTPClient: up.Client()})
			two := &ProviderAccount{Status: "Active", MaxConnections: 2}
			src := Source{ID: "pool", Name: "Provider", LoginPool: true, Auth: &SourceAuth{Type: "xtream", Server: up.URL, Username: "first", Password: "secret"}, Account: two}
			for i := range tc.logins {
				id := string(rune('a' + i))
				src.Logins = append(src.Logins, ProviderLogin{ID: id, Username: id, Password: passwords[id], Account: two})
			}
			data, err := s.encodeSource(src)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.o.DB.ExecContext(t.Context(), `INSERT INTO livetv_sources(id,data) VALUES(?,?)`, src.ID, data); err != nil {
				t.Fatal(err)
			}
			for _, n := range []string{"1", "2"} {
				if _, err := s.SaveChannel(t.Context(), Channel{ID: "c" + n, Name: "C" + n, Number: n, Kind: "iptv", Enabled: true, SourceID: src.ID, StreamURL: up.URL + "/live/first/secret/" + n + ".ts"}); err != nil {
					t.Fatal(err)
				}
			}
			caps := core.ClientCaps{ClientID: "tv", HLSContainers: []string{"mpegts"}}
			first, err := s.Tune(t.Context(), &core.User{ID: 1}, "c1", caps)
			if err != nil {
				t.Fatal(err)
			}
			watching, stop := context.WithCancel(t.Context())
			defer stop()
			out := newContinuousNotifyWriter()
			go s.ServeContinuous(out, httptest.NewRequest(http.MethodGet, "/stream.ts", nil).WithContext(watching), first.ID, &core.User{ID: 1})
			<-out.written
			mu.Lock()
			clear(asked)
			mu.Unlock()
			// Nothing has ended on the account for a while: it is simply full.
			s.inputRelay.taps.mu.Lock()
			for _, p := range s.inputRelay.taps.pace {
				p.closedAt = time.Time{}
			}
			s.inputRelay.taps.mu.Unlock()
			if tc.played {
				c, err := s.Channel(t.Context(), "c2")
				if err == nil {
					err = normalizeStreamSources(&c)
				}
				if err != nil {
					t.Fatal(err)
				}
				s.recordSourceHealth(c.ID, c.StreamSources[0], nil, true)
			}
			_, err = s.Tune(t.Context(), &core.User{ID: 2}, "c2", caps)
			if tc.want == errProviderAnswer && !saysForbidden(err) || tc.want != errProviderAnswer && !errors.Is(err, tc.want) {
				t.Errorf("second viewer: %v, want %v", err, tc.want)
			}
			mu.Lock()
			defer mu.Unlock()
			for login, n := range asked {
				most := 1
				if login == "first" && ended {
					// Its converter here stops reading, so that the first viewer's stream
					// ends. After a real end a full sign-in is asked again, as any line is.
					most += len(askAfterClose)
				}
				if plays := login == "a" && tc.want == nil; n > most && !plays {
					t.Errorf("sign-in %s was asked %d times, at most %d", login, n, most)
				}
			}
			t.Logf("asked %v", asked)
		})
	}
}

// The provider gives one stream where the panel promises two. Somebody who
// changes the channel, and changes it again, gets the place of their own old
// stream, also when the provider needs a while
// to notice that it has ended. A recording on another sign-in isn't stopped for it.
func TestFullSignInIsFreeWhenItsStreamEnds(t *testing.T) {
	for _, lag := range []time.Duration{0, 1500 * time.Millisecond, 3 * time.Second} {
		t.Run(lag.String(), func(t *testing.T) { testFullSignInIsFree(t, lag) })
	}
}

// testFullSignInIsFree has a provider that notices the end of a stream after lag.
func testFullSignInIsFree(t *testing.T, lag time.Duration) {
	var mu sync.Mutex
	busy, asked, presses := map[string]bool{}, 0, 0
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		login := strings.Split(r.URL.Path, "/")[2]
		mu.Lock()
		asked++
		if busy[login] {
			mu.Unlock()
			w.WriteHeader(http.StatusForbidden)
			return
		}
		busy[login] = true
		mu.Unlock()
		defer time.AfterFunc(lag, func() { mu.Lock(); busy[login] = false; mu.Unlock() })
		w.Header().Set("Content-Type", "video/mp2t")
		for r.Context().Err() == nil {
			if _, err := w.Write(make([]byte, 188*50)); err != nil {
				return
			}
			w.(http.Flusher).Flush()
		}
	}))
	defer up.Close()
	s := testService(t, Options{Transcoder: &fakeTranscoder{}, HTTPClient: up.Client()})
	account := func(streams int) *ProviderAccount {
		return &ProviderAccount{Status: "Active", MaxConnections: streams}
	}
	src := Source{ID: "pool", Name: "Provider", LoginPool: true, Auth: &SourceAuth{Type: "xtream", Server: up.URL, Username: "first", Password: "secret"}, Account: account(2),
		Logins: []ProviderLogin{{ID: "a", Username: "a", Password: "other", Account: account(1)}}}
	data, err := s.encodeSource(src)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.o.DB.ExecContext(t.Context(), `INSERT INTO livetv_sources(id,data) VALUES(?,?)`, src.ID, data); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"1", "2", "3", "4"} {
		if _, err := s.SaveChannel(t.Context(), Channel{ID: "c" + n, Name: "C" + n, Number: n, Kind: "iptv", Enabled: true, SourceID: src.ID, StreamURL: up.URL + "/live/first/secret/" + n + ".ts"}); err != nil {
			t.Fatal(err)
		}
	}
	watch := func(user int64, client, channel string) string {
		t.Helper()
		u := &core.User{ID: user}
		caps := core.ClientCaps{ClientID: client, HLSContainers: []string{"mpegts"}}
		info, err := s.Tune(t.Context(), u, channel, caps)
		for presses++; errors.Is(err, ErrProviderBusy) && presses < 20; presses++ {
			time.Sleep(time.Second)
			info, err = s.Tune(t.Context(), u, channel, caps)
		}
		if err != nil {
			t.Fatalf("%s on %s: %v", client, channel, err)
		}
		out := newContinuousNotifyWriter()
		ctx, stop := context.WithCancel(t.Context())
		t.Cleanup(stop)
		go s.ServeContinuous(out, httptest.NewRequest(http.MethodGet, "/stream.ts", nil).WithContext(ctx), info.ID, u)
		<-out.written
		return info.ID
	}
	watch(1, "tv", "c1")
	recording := watch(2, "recorder", "c2") // the first sign-in is full now
	active := &dvrRecorder{userID: 2}
	active.session.Store(&recording)
	s.recorder = &dvrRuntime{s: s, active: map[string]*dvrRecorder{"job": active}}
	defer func() { s.recorder = nil }()
	watch(1, "tv", "c3")
	watch(1, "tv", "c4")
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessions[recording] == nil {
		t.Error("the recording was stopped")
	}
	mu.Lock()
	defer mu.Unlock()
	t.Logf("%d presses, %d requests", presses, asked)
	// Behind a stream that has just ended a press asks up to three times (askAfterClose), so
	// that nobody has to press again.
	if asked > (1+len(askAfterClose))*presses {
		t.Errorf("%d requests for %d presses", asked, presses)
	}
}

// A panel can need seconds to see that a stream has ended, and refuses until then.
// The sign-in stays a working one, and the picture comes at one of the next presses.
func TestFullSignInWhileThePanelLags(t *testing.T) {
	var mu sync.Mutex
	busy, asked := false, 0
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asked++
		if busy {
			mu.Unlock()
			w.WriteHeader(http.StatusForbidden)
			return
		}
		busy = true
		mu.Unlock()
		defer time.AfterFunc(3*time.Second, func() { mu.Lock(); busy = false; mu.Unlock() })
		w.Header().Set("Content-Type", "video/mp2t")
		for r.Context().Err() == nil {
			if _, err := w.Write(make([]byte, 188*50)); err != nil {
				return
			}
			w.(http.Flusher).Flush()
		}
	}))
	defer up.Close()
	s := testService(t, Options{Transcoder: &fakeTranscoder{}, HTTPClient: up.Client()})
	src := Source{ID: "pool", Name: "Provider", LoginPool: true, Auth: &SourceAuth{Type: "xtream", Server: up.URL, Username: "first", Password: "secret"}, Account: &ProviderAccount{Status: "Active", MaxConnections: 2}}
	data, err := s.encodeSource(src)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.o.DB.ExecContext(t.Context(), `INSERT INTO livetv_sources(id,data) VALUES(?,?)`, src.ID, data); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"1", "2", "3"} {
		if _, err := s.SaveChannel(t.Context(), Channel{ID: "c" + n, Name: "C" + n, Number: n, Kind: "iptv", Enabled: true, SourceID: src.ID, StreamURL: up.URL + "/live/first/secret/" + n + ".ts"}); err != nil {
			t.Fatal(err)
		}
	}
	u := &core.User{ID: 1}
	caps := core.ClientCaps{ClientID: "tv", HLSContainers: []string{"mpegts"}}
	info, err := s.Tune(t.Context(), u, "c1", caps)
	if err != nil {
		t.Fatal(err)
	}
	out := newContinuousNotifyWriter()
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	go s.ServeContinuous(out, httptest.NewRequest(http.MethodGet, "/stream.ts", nil).WithContext(ctx), info.ID, u)
	<-out.written
	status := func() string {
		var b []byte
		if err := s.o.DB.QueryRowContext(t.Context(), `SELECT data FROM livetv_sources WHERE id='pool'`).Scan(&b); err != nil {
			t.Fatal(err)
		}
		src, _, err := s.decodeSource(b)
		if err != nil {
			t.Fatal(err)
		}
		return src.Account.Status
	}
	for press := 1; ; press++ {
		_, err := s.Tune(t.Context(), u, []string{"c2", "c3"}[press%2], caps)
		if got := status(); got != "Active" {
			t.Fatalf("press %d: the sign-in is %q", press, got)
		}
		if err == nil {
			break
		}
		if press == 10 {
			t.Fatalf("no picture after %d presses: %v", press, err)
		}
		time.Sleep(time.Second)
	}
	mu.Lock()
	defer mu.Unlock()
	if asked > 8 {
		t.Errorf("the provider was asked %d times", asked)
	}
	t.Logf("asked %d times", asked)
}
