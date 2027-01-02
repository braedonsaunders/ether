package livetv

import (
	"context"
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
	"github.com/braedonsaunders/ether/internal/events"
)

// refusingPanel is an Xtream provider with two sign-ins, "first" and "a".
type refusingPanel struct {
	*httptest.Server
	mu     sync.Mutex
	refuse func(login, channel string) bool
	panel  map[string]string // what it says of a sign-in; "" doesn't answer
	asked  []string          // login/channel, in order
	opened time.Time         // when sniff had its picture
}

func (p *refusingPanel) set(refuse func(login, channel string) bool, panel map[string]string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.refuse, p.panel, p.asked = refuse, panel, nil
}

const activePanel = `{"user_info":{"auth":1,"status":"Active","active_cons":"0","max_connections":"1"}}`

func newRefusingPanel(t *testing.T, ext string, logins int) (*refusingPanel, *Service, *events.Recorder) {
	return refusingPanelWithClock(t, ext, logins, time.Now)
}

func refusingPanelWithClock(t *testing.T, ext string, logins int, now func() time.Time) (*refusingPanel, *Service, *events.Recorder) {
	t.Helper()
	p := &refusingPanel{}
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		if r.URL.Path == "/player_api.php" {
			say := p.panel[r.URL.Query().Get("username")]
			p.mu.Unlock()
			if say == "" {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			_, _ = w.Write([]byte(say))
			return
		}
		part := strings.Split(r.URL.Path, "/")
		login, channel := part[2], strings.TrimSuffix(part[4], ext)
		p.asked = append(p.asked, login+"/"+channel)
		no := p.refuse(login, channel)
		p.mu.Unlock()
		if no {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if ext == ".m3u8" {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\n1.ts\n"))
			return
		}
		w.Header().Set("Content-Type", "video/mp2t")
		for r.Context().Err() == nil {
			if _, err := w.Write(make([]byte, 188*50)); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			time.Sleep(time.Millisecond)
		}
	}))
	t.Cleanup(p.Close)
	bus, rec := events.NewTestBus(t)
	s := testService(t, Options{Transcoder: &fakeTranscoder{}, HTTPClient: p.Client(), Events: bus, Now: now})
	one := &ProviderAccount{Status: "Active", MaxConnections: 1, CheckedAt: s.o.Now().Add(-time.Hour)}
	src := Source{ID: "pool", Name: "Provider", LoginPool: true, Auth: &SourceAuth{Type: "xtream", Server: p.URL, Username: "first", Password: "secret"}, Account: one}
	for i := range logins - 1 {
		id := string(rune('a' + i))
		src.Logins = append(src.Logins, ProviderLogin{ID: id, Username: id, Password: "other", Account: one})
	}
	storePool(t, s, src)
	for _, n := range []string{"1", "2", "3"} {
		if _, err := s.SaveChannel(t.Context(), Channel{ID: "c" + n, Name: "C" + n, Number: n, Kind: "iptv", Enabled: true, SourceID: src.ID, StreamURL: p.URL + "/live/first/secret/" + n + ext}); err != nil {
			t.Fatal(err)
		}
	}
	return p, s, rec
}

func storePool(t *testing.T, s *Service, src Source) {
	t.Helper()
	data, err := s.encodeSource(src)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.o.DB.ExecContext(t.Context(), `INSERT INTO livetv_sources(id,data) VALUES(?,?) ON CONFLICT(id) DO UPDATE SET data=excluded.data`, src.ID, data); err != nil {
		t.Fatal(err)
	}
	s.forgetSourceAuth(src.ID)
}

// sniff opens a channel the way a tune does and lets it go again.
func (p *refusingPanel) sniff(t *testing.T, s *Service, channel string) (login string, err error) {
	t.Helper()
	return p.sniffIn(t.Context(), t, s, channel)
}

func (p *refusingPanel) sniffIn(start context.Context, t *testing.T, s *Service, channel string) (login string, err error) {
	t.Helper()
	c, err := s.Channel(t.Context(), channel)
	if err != nil {
		t.Fatal(err)
	}
	src := StreamSource{ID: stableID(c.ID, "playlist"), URL: c.StreamURL, Enabled: true}
	ss := &session{ctx: s.serviceContext(), info: SessionInfo{Channel: c}, inputSource: src, inputURL: src.URL, inputHeaders: http.Header{}}
	if err := s.grantInputForContext(start, ss, src, http.Header{}, false, 0); err != nil {
		return "", err
	}
	defer s.revokeInput(ss)
	ctx, cancel := context.WithTimeout(start, 10*time.Second)
	defer cancel()
	if _, _, err := s.sniffInput(ctx, ss, 8); err != nil {
		return "", err
	}
	p.opened = time.Now()
	return s.sessionGrant(ss).provider.provider.LoginID, nil
}

// quiet forgets that a stream ran here a moment ago.
func quiet(s *Service) {
	s.inputRelay.taps.mu.Lock()
	clear(s.inputRelay.taps.pace)
	s.inputRelay.taps.mu.Unlock()
	s.loginPool.mu.Lock()
	clear(s.loginPool.ended)
	s.loginPool.mu.Unlock()
}

func rejectedSignIns(rec *events.Recorder) (n int) {
	for _, e := range rec.Events() {
		if e.Type == events.EventLiveTVProviderAuthFailed {
			n++
		}
	}
	return n
}

func storedPool(t *testing.T, s *Service) Source {
	t.Helper()
	src, err := s.storedSourceByID(t.Context(), "pool")
	if err != nil {
		t.Fatal(err)
	}
	return src
}

// Whatever refuses a stream, the sign-ins stay in use: the channel isn't in the
// package, somebody else watches on the line, or the panel has a bad minute. That
// holds for a stream and for a playlist, and after a restart.
func TestRefusedStreamWritesNoSignInOff(t *testing.T) {
	for _, ext := range []string{".ts", ".m3u8"} {
		for name, panel := range map[string]map[string]string{
			"the panel says active":     {"first": activePanel, "a": activePanel},
			"the panel doesn't answer":  {},
			"the panel says {}":         {"first": `{}`, "a": `{}`},
			"the panel says []":         {"first": `[]`, "a": `[]`},
			"the panel says no auth":    {"first": `{"user_info":{}}`, "a": `{"user_info":null}`},
			"the panel says it is used": {"first": strings.Replace(activePanel, `_cons":"0"`, `_cons":"1"`, 1), "a": activePanel},
		} {
			t.Run(ext+" "+name, func(t *testing.T) {
				p, s, rec := newRefusingPanel(t, ext, 2)
				p.set(func(_, channel string) bool { return channel == "1" }, panel)
				if _, err := p.sniff(t, s, "c1"); err == nil {
					t.Fatal("a refused stream played")
				} else if errors.Is(err, ErrProviderAccountInactive) {
					t.Fatalf("a refused channel: %v", err)
				}
				if len(p.asked) != 2 {
					t.Errorf("asked %v", p.asked)
				}
				if src := storedPool(t, s); !accountUsableAt(src.Account, s.o.Now()) || !accountUsableAt(src.Logins[0].Account, s.o.Now()) || src.Logins[0].Error != "" {
					t.Errorf("a sign-in was written off: %+v %+v", src.Account, src.Logins[0])
				}
				if n := rejectedSignIns(rec); n != 0 {
					t.Errorf("the owner heard of %d rejected sign-ins", n)
				}
				if _, err := p.sniff(t, s, "c2"); err != nil {
					t.Errorf("another channel: %v", err)
				}
				restarted := testService(t, Options{DB: s.o.DB, Transcoder: &fakeTranscoder{}, HTTPClient: p.Client()})
				if login, err := p.sniff(t, restarted, "c2"); err != nil || login != "primary" {
					t.Errorf("after a restart: %q %v", login, err)
				}
			})
		}
	}
}

// Only the panel can say that an account has ended. It is skipped then, the viewer
// and the owner hear so once, and it is back when the account is renewed.
func TestEndedAccountIsSkippedUntilRenewed(t *testing.T) {
	for name, say := range map[string]string{
		"unknown": `{"user_info":{"auth":0}}`,
		"banned":  `{"user_info":{"auth":1,"status":"Banned"}}`,
		"expired": fmt.Sprintf(`{"user_info":{"auth":1,"status":"Expired","exp_date":"%d"}}`, time.Now().Add(-time.Hour).Unix()),
	} {
		t.Run(name, func(t *testing.T) {
			p, s, rec := newRefusingPanel(t, ".ts", 2)
			p.set(func(login, _ string) bool { return login == "first" }, map[string]string{"first": say, "a": activePanel})
			if login, err := p.sniff(t, s, "c1"); err != nil || login != "a" {
				t.Fatalf("the other sign-in: %q %v", login, err)
			}
			rec.WaitFor(t, events.EventLiveTVProviderAuthFailed, 5*time.Second)
			if accountUsableAt(storedPool(t, s).Account, s.o.Now()) {
				t.Fatal("the source doesn't show it")
			}
			quiet(s)
			p.set(func(login, _ string) bool { return true }, map[string]string{"first": say, "a": say})
			if _, err := p.sniff(t, s, "c2"); !errors.Is(err, ErrProviderAccountInactive) {
				t.Fatalf("both ended: %v", err)
			}
			if len(p.asked) != 1 {
				t.Errorf("asked %v", p.asked)
			}
			p.set(func(string, string) bool { return false }, map[string]string{"first": activePanel, "a": activePanel})
			s.loginPool.mu.Lock()
			clear(s.loginPool.asked) // some seconds later
			s.loginPool.mu.Unlock()
			if _, err := p.sniff(t, s, "c2"); err != nil {
				t.Fatalf("renewed, first press: %v", err)
			}
			if n := rejectedSignIns(rec); n != 2 {
				t.Errorf("the owner heard %d times of two ended accounts", n)
			}
		})
	}
}

// A sign-in that carries a stream and refuses one more channel is asked for the next
// one. When it refuses that too it is full, and gets no new stream for a while.
func TestRefusalBesideAStreamKeepsOnlyThatChannelOut(t *testing.T) {
	p, s, _ := newRefusingPanel(t, ".ts", 1)
	src := storedPool(t, s)
	src.Account.MaxConnections = 5
	storePool(t, s, src)
	p.set(func(_, channel string) bool { return channel != "1" && channel != "3" }, map[string]string{})
	watch := func(n string) error {
		_, err := s.Tune(t.Context(), &core.User{ID: int64(n[0])}, "c"+n, core.ClientCaps{ClientID: "tv" + n, HLSContainers: []string{"mpegts"}})
		return err
	}
	if err := watch("1"); err != nil {
		t.Fatal(err)
	}
	if err := watch("2"); err == nil || errors.Is(err, ErrProviderBusy) {
		t.Fatalf("a channel that never played, refused although lines should be free: %v", err)
	}
	if err := watch("3"); err != nil {
		t.Fatalf("another channel: %v", err)
	}
}

// A sign-in that 0.4.2 or 0.4.3-beta.1 wrote off by itself is back after the update.
// One the provider has ended isn't.
func TestGuessedSignInsComeBack(t *testing.T) {
	p, s, _ := newRefusingPanel(t, ".ts", 3)
	p.set(func(string, string) bool { return false }, map[string]string{})
	src := storedPool(t, s)
	guessed := func() *ProviderAccount {
		return &ProviderAccount{Status: "Disabled", MaxConnections: 1, Inferred: true, CheckedAt: s.o.Now()}
	}
	src.Account = guessed()
	src.Logins[0].Account, src.Logins[0].Error = guessed(), "login refused"
	src.Logins[1].Account = &ProviderAccount{Status: "Banned", CheckedAt: s.o.Now()}
	storePool(t, s, src)
	if login, err := p.sniff(t, s, "c1"); err != nil || login != "primary" {
		t.Fatalf("%q %v", login, err)
	}
	got := storedPool(t, s)
	if got.Account.Status != "" || got.Logins[0].Account.Status != "" || got.Logins[0].Error != "" || got.Logins[1].Account.Status != "Banned" {
		t.Fatalf("%+v %+v", got.Account, got.Logins)
	}
}

// One sign-in carries a stream and somebody uses the line of the other outside Ether.
// It is refused once, and has a picture for the next press after that line is free.
func TestLineUsedElsewhereIsBackWhenItIsFree(t *testing.T) {
	for _, ext := range []string{".ts", ".m3u8"} {
		for name, panels := range map[string][2]string{
			"the panel counts":         {strings.Replace(activePanel, `_cons":"0"`, `_cons":"1"`, 1), activePanel},
			"the panel doesn't answer": {"", ""},
		} {
			t.Run(ext+" "+name, func(t *testing.T) {
				p, s, _ := newRefusingPanel(t, ext, 2)
				p.set(func(login, _ string) bool { return login == "a" }, map[string]string{"first": activePanel, "a": panels[0]})
				c, err := s.Channel(t.Context(), "c1")
				if err != nil {
					t.Fatal(err)
				}
				watched, err := s.leaseLogin(t.Context(), "pool", c.StreamURL, http.Header{})
				if err != nil || watched.accountID != "primary" {
					t.Fatalf("the first sign-in: %+v %v", watched, err)
				}
				defer s.releaseLogin(watched)
				if _, err := p.sniff(t, s, "c2"); err == nil {
					t.Fatal("a line in use played")
				}
				s.loginPool.mu.Lock()
				asked := s.loginPool.asked["pool\x00a"]
				s.loginPool.mu.Unlock()
				<-asked.done
				p.set(func(string, string) bool { return false }, map[string]string{"first": activePanel, "a": panels[1]})
				s.loginPool.mu.Lock()
				if a := s.loginPool.accounts["pool\x00a"]; a != nil {
					a.CheckedAt = a.CheckedAt.Add(-loginRecheckAfter)
				}
				s.loginPool.mu.Unlock()
				if login, err := p.sniff(t, s, "c2"); err != nil || login != "a" {
					t.Fatalf("the line is free: %q %v", login, err)
				}
			})
		}
	}
}

// One of two sign-ins has ended and is renewed while the other is in use. The next
// press has a picture, not at the next import.
func TestRenewedAccountIsAskedWhileTheOtherIsInUse(t *testing.T) {
	p, s, _ := newRefusingPanel(t, ".ts", 2)
	p.set(func(string, string) bool { return false }, map[string]string{"first": activePanel, "a": activePanel})
	src := storedPool(t, s)
	src.Logins[0].Account = &ProviderAccount{Status: "Expired", MaxConnections: 1, CheckedAt: s.o.Now().Add(-time.Hour)}
	storePool(t, s, src)
	c, err := s.Channel(t.Context(), "c1")
	if err != nil {
		t.Fatal(err)
	}
	watched, err := s.leaseLogin(t.Context(), "pool", c.StreamURL, http.Header{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.releaseLogin(watched)
	if login, err := p.sniff(t, s, "c2"); err != nil || login != "a" {
		t.Fatalf("%q %v", login, err)
	}
}

// The panel calls a sign-in unknown once, and it plays after that. Its channels are
// offered for a match again, also when it is the source's only one.
func TestPlayingStreamTakesTheEndedMarkAway(t *testing.T) {
	for _, pool := range []bool{false, true} {
		t.Run(fmt.Sprint("pool ", pool), func(t *testing.T) {
			// Two successive panel answers can share a clock tick.
			tick := time.Now().UTC()
			p, s, _ := refusingPanelWithClock(t, ".ts", 1, func() time.Time { return tick })
			src := storedPool(t, s)
			src.LoginPool = pool
			storePool(t, s, src)
			healthy := func() bool {
				entry, err := s.sourceEntry(t.Context(), "pool")
				if err != nil {
					t.Fatal(err)
				}
				return s.sourceAccountHealthy("pool", entry, s.o.Now())
			}
			p.set(func(string, string) bool { return true }, map[string]string{"first": `{"user_info":{"auth":0}}`})
			if _, err := p.sniff(t, s, "c1"); !errors.Is(err, ErrProviderAccountInactive) {
				t.Fatal(err)
			}
			if healthy() {
				t.Fatal("an unknown sign-in is offered")
			}
			quiet(s)
			p.set(func(string, string) bool { return false }, map[string]string{"first": activePanel})
			if pool {
				s.loginPool.mu.Lock()
				clear(s.loginPool.asked) // some seconds later
				s.loginPool.mu.Unlock()
			}
			if _, err := p.sniff(t, s, "c1"); err != nil {
				t.Fatal(err)
			}
			for try := 0; !healthy(); try++ {
				if try == 500 {
					t.Fatal("the source stays ended although it plays")
				}
				time.Sleep(10 * time.Millisecond)
			}
		})
	}
}

// The panel's count is from before this refusal, so it doesn't tell why.
func TestOldCountIsNoReasonForARefusal(t *testing.T) {
	// The second refusal is later than the count also where the clock stands
	// still between two reads.
	var reads atomic.Int64
	start := time.Now()
	p, s, _ := refusingPanelWithClock(t, ".ts", 1, func() time.Time { return start.Add(time.Duration(reads.Add(1)) * time.Millisecond) })
	src := storedPool(t, s)
	src.LoginPool = false
	storePool(t, s, src)
	p.set(func(string, string) bool { return true }, map[string]string{"first": strings.Replace(activePanel, `_cons":"0"`, `_cons":"1"`, 1)})
	if _, err := p.sniff(t, s, "c1"); !errors.Is(err, ErrProviderBusy) {
		t.Fatalf("the panel counts a stream elsewhere: %v", err)
	}
	if _, err := p.sniff(t, s, "c2"); err == nil || errors.Is(err, ErrProviderBusy) {
		t.Fatalf("an old count: %v", err)
	}
}

// The panel didn't know a sign-in. The owner types the right password while the panel
// is silent. What it said was of the old one, on every node.
func TestNewPasswordForgetsWhatThePanelSaid(t *testing.T) {
	p, s, _ := newRefusingPanel(t, ".ts", 2)
	other := testService(t, Options{DB: s.o.DB, Transcoder: &fakeTranscoder{}, HTTPClient: p.Client()})
	unknown := `{"user_info":{"auth":0}}`
	p.set(func(string, string) bool { return true }, map[string]string{"first": unknown, "a": unknown})
	for _, node := range []*Service{s, other} {
		if _, err := p.sniff(t, node, "c1"); !errors.Is(err, ErrProviderAccountInactive) {
			t.Fatal(err)
		}
		if a := node.loginPool.newest("pool\x00a", nil); accountUsableAt(a, node.o.Now()) {
			t.Fatal("a node doesn't remember what the panel said")
		}
	}
	p.set(func(string, string) bool { return false }, nil)
	src := storedPool(t, s)
	src.Logins[0].Password, src.Logins[0].Account, src.Logins[0].Error = "right", nil, "login unavailable"
	storePool(t, s, src)
	other.dropSourceCache([]string{"pool"}, false) // what the bus does
	for _, node := range []*Service{s, other} {
		quiet(node)
		if login, err := p.sniff(t, node, "c1"); err != nil || login != "a" {
			t.Fatalf("%q %v", login, err)
		}
	}
}

// The database goes silent while the provider answers, and nothing of the source is
// remembered. The stream that is open then is handed on at once.
func TestSilentDatabaseHoldsUpNoOpenStream(t *testing.T) {
	p, s, _ := newRefusingPanel(t, ".ts", 1)
	s.o.DB.SetMaxOpenConns(1)
	var once sync.Once
	p.set(func(string, string) bool {
		once.Do(func() {
			held, err := s.o.DB.Conn(context.Background())
			if err != nil {
				t.Error(err)
				return
			}
			time.AfterFunc(loginRecheckWait, func() { held.Close() })
			s.dropSourceCache(nil, true)
		})
		return false
	}, map[string]string{"first": activePanel})
	began := time.Now()
	if _, err := p.sniff(t, s, "c1"); err != nil {
		t.Fatal(err)
	}
	// Not the end of the stream: that writes to the database.
	if took := p.opened.Sub(began); took >= loginRecheckWait/2 {
		t.Fatalf("the open stream waited %v for the database", took)
	}
}

// A start asks again when a line of the provider closes. It needn't ask the sign-ins again
// that refused it and had no line. The next press asks them all.
func TestStartAsksARefusingLoginOnce(t *testing.T) {
	p, s, _ := newRefusingPanel(t, ".ts", 2)
	p.set(func(string, string) bool { return true }, map[string]string{"first": activePanel, "a": activePanel})
	streams := func() int {
		p.mu.Lock()
		defer p.mu.Unlock()
		return len(p.asked)
	}
	start := withStartRefusals(t.Context())
	if _, err := p.sniffIn(start, t, s, "c1"); err == nil {
		t.Fatal("played")
	}
	if n := streams(); n != 2 {
		t.Fatalf("%d sign-ins asked, want both", n)
	}
	if _, err := p.sniffIn(start, t, s, "c1"); !errors.Is(err, ErrProviderBusy) || streams() != 2 {
		t.Fatalf("asked again in the same start: %v, %d", err, streams())
	}
	if _, _ = p.sniff(t, s, "c1"); streams() != 4 {
		t.Fatalf("%d asked after the next press, want both again", streams())
	}
	s.loginPool.mu.Lock()
	s.loginPool.ended = map[string]time.Time{"pool\x00a": time.Now()}
	s.loginPool.mu.Unlock()
	if _, _ = p.sniffIn(start, t, s, "c1"); streams() != 5 {
		t.Fatalf("%d asked after a stream on one of them ended, want that one again", streams())
	}
}

func TestRenewalAfterAnEndedLoginWasRemoved(t *testing.T) {
	p, s, _ := newRefusingPanel(t, ".ts", 3)
	p.set(func(string, string) bool { return false }, map[string]string{"b": activePanel})
	src := storedPool(t, s)
	for i := range src.Logins {
		src.Logins[i].Account = &ProviderAccount{Status: "Expired", CheckedAt: s.o.Now().Add(-time.Hour)}
	}
	// The tune saw both expired logins before the owner removed the first.
	entry := authEntryFromSource(src, s.o.Now())
	src.Logins = src.Logins[1:]
	storePool(t, s, src)
	first, err := s.leaseLogin(t.Context(), src.ID, p.URL+"/live/first/secret/1.ts", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.releaseLogin(first)
	raw := p.URL + "/live/first/secret/2.ts"
	second, err := s.leaseLoginFor(t.Context(), entry, src.ID, raw, nil, providerInputKey(raw, nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	defer s.releaseLogin(second)
	if second.accountID != "b" {
		t.Fatalf("got login %q, want b", second.accountID)
	}
}
