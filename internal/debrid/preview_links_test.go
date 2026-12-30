package debrid

import (
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/safefetch"
	"github.com/braedonsaunders/ether/internal/segcache"
)

func linkPayload(link, target string) Payload {
	return Payload{Kind: KindHTTP, MediaLink: true, Link: link, URL: target, Size: previewFilmSize, Path: "film.mkv"}
}

// Every address of a service has the same name, also without an account. Whatever is
// no plain media link stays out.
func TestPreviewLinkService(t *testing.T) {
	const own = "http://nas.example:8080/film.mkv"
	addon := linkPayload(own, own)
	addon.MediaLink, addon.PlainAddonStream = false, true
	plugin, live, account := addon, addon, addon
	plugin.PluginStream = true
	live.StreamProvider = "provider"
	account.Kind, account.Provider, account.InfoHash = config.DebridAllDebrid, "ad", testHash
	for _, tc := range []struct {
		name string
		p    Payload
		want string
	}{
		{"server at home", linkPayload(own, own), "nas.example:8080"},
		{"usual port", linkPayload("https://Films.example/a.mkv", "https://films.example/a.mkv"), "films.example:443"},
		{"server that sends on", linkPayload(own, "https://cdn.example/x"), "nas.example:8080"},
		{"sent on to a service", linkPayload(own, "https://20.download.real-debrid.com/d/x/film.mkv"), config.DebridRealDebrid},
		{"service's own link", linkPayload("https://api.torbox.app/v1/x", "https://cdn.example/x"), config.DebridTorBox},
		{"service's other names", linkPayload("https://nexus-1.soce.tb-cdn.io/x", "https://nexus-1.soce.tb-cdn.io/x"), config.DebridTorBox},
		{"service without an account", linkPayload("https://a.premiumize.me/x", "https://a.premiumize.me/x"), config.DebridPremiumize},
		{"instance with an account", linkPayload("https://bridge.example/x", "https://bridge.example/x"), "debridge|bridge.example"},
		{"similar name", linkPayload("https://notreal-debrid.com/x", "https://notreal-debrid.com/x"), "notreal-debrid.com:443"},
		{"add-on", addon, ""},
		{"plugin", plugin, ""},
		{"video on demand", live, ""},
		{"account", account, config.DebridAllDebrid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := NewService(config.Debrid{Providers: []config.DebridProvider{
				{ID: "rd", Kind: config.DebridRealDebrid, Enabled: true, APIKey: "fixture"},
				{ID: "ad", Kind: config.DebridAllDebrid, Enabled: true, APIKey: "fixture"},
				{ID: "db", Kind: config.DebridDebridge, Enabled: true, APIKey: "fixture", BaseURL: "https://bridge.example"},
			}}, Options{})
			defer svc.Close()
			for _, on := range []bool{true, false} {
				e := NewEngine(svc, EngineOptions{PreviewLinks: on})
				defer e.Close()
				want := tc.want
				if !on && tc.p.MediaLink {
					want = ""
				}
				if got := (&httpSource{f: e.newFile("film", tc.p)}).PreviewService(); got != want {
					t.Errorf("links on %v: %q, want %q", on, got, want)
				}
			}
		})
	}
	for kind, host := range builtInAPIHosts {
		if got := debridHostKind(host); got != kind {
			t.Errorf("%s counts for %q, want %q", host, got, kind)
		}
	}
	svc := NewService(config.Debrid{}, Options{})
	defer svc.Close()
	if _, err := svc.MediaLinkPayload(t.Context(), core.Release{StreamURL: "http://ether.example/arr-download/one/stream/x/0"}); !errors.Is(err, core.ErrReleaseRejected) {
		t.Errorf("Ether's own link became a plain one: %v", err)
	}
}

// linkRig serves films behind the names link.example and other.example. Requests of
// previews and of plays go through the clients of the links alone.
type linkRig struct {
	e       *Engine
	disk    *segcache.Cache
	s       *httpSource
	data    []byte
	advance atomic.Int64
	mu      sync.Mutex
	seen    []*http.Request
	answer  func(w http.ResponseWriter, r *http.Request) bool // true: answered
	handler http.HandlerFunc
	dial    dialFunc // instead of the server's own port
}

func newLinkRig(t *testing.T, link string, start func(*httptest.Server)) *linkRig {
	t.Helper()
	r := &linkRig{data: make([]byte, previewFilmSize)}
	began := time.Now() // time goes on by advance alone
	for i := range r.data {
		r.data[i] = byte(i % 251)
	}
	r.handler = func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		r.seen = append(r.seen, req)
		r.mu.Unlock()
		if r.answer != nil && r.answer(w, req) {
			return
		}
		http.ServeContent(w, req, "film.mkv", time.Time{}, bytes.NewReader(r.data))
	}
	srv := httptest.NewUnstartedServer(r.handler)
	start(srv)
	t.Cleanup(srv.Close)
	previous, base := egress.Current(), http.DefaultTransport
	egress.Set(egress.Policy{Enabled: true})
	t.Cleanup(func() { egress.Set(previous) })
	if srv.TLS != nil && len(srv.TLS.Certificates) > 0 {
		tr := base.(*http.Transport).Clone()
		tr.TLSClientConfig.RootCAs = x509.NewCertPool()
		tr.TLSClientConfig.RootCAs.AddCert(srv.Certificate())
		http.DefaultTransport = tr
		defer func() { http.DefaultTransport = base }()
	}
	svc := NewService(config.Debrid{ReadAheadChunks: -1, Providers: []config.DebridProvider{{ID: "rd", Kind: config.DebridRealDebrid, Enabled: true, APIKey: "fixture"}}},
		Options{Logger: slog.New(slog.DiscardHandler), DirectGuard: &safefetch.Guard{
			LookupIP: func(_ context.Context, host string) ([]netip.Addr, error) {
				if host == "this-machine.example" {
					return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
				}
				return []netip.Addr{netip.MustParseAddr(publicIP)}, nil
			},
			Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
				if r.dial != nil {
					return r.dial(ctx, network, addr)
				}
				return new(net.Dialer).DialContext(ctx, network, srv.Listener.Addr().String())
			},
		}})
	t.Cleanup(svc.Close)
	disk, err := segcache.Open(t.TempDir(), 1<<30, svc.log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { disk.Close() })
	if err := disk.Account(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.disk = disk
	r.e = NewEngine(svc, EngineOptions{Cache: disk, HedgeDelay: -1, BlockSize: testBlock, PreviewLinks: true, Logger: svc.log,
		Now: func() time.Time { return began.Add(time.Duration(r.advance.Load())) }})
	t.Cleanup(func() { r.e.Close() })
	r.e.limit.now = r.e.now
	svc.direct.init()
	r.s = r.title(t, "film", linkPayload(link, link))
	return r
}

func plainServer(s *httptest.Server) { s.Start() }

func (r *linkRig) title(t *testing.T, id string, p Payload) *httpSource {
	t.Helper()
	f := r.e.newFile(id, p)
	t.Cleanup(f.cancel)
	// Previews are for what plays, and has loaded a piece.
	if err := errors.Join(r.disk.Pin(id, "playback:live"), r.disk.PutParts(id, f.segment(100), f.tag[:], make([]byte, testBlock))); err != nil {
		t.Fatal(err)
	}
	s := &httpSource{f: f, ctx: f.ctx, last: -2, addFrom: t.Context(), priority: func() bool { return true }, own: new(ownBlocks)}
	s.raCtx, s.raCancel = newSeekEpoch(s.ctx)
	return s
}

// forgetGaps ends the wait since the last request, but no pause.
func (r *linkRig) forgetGaps() {
	r.e.previewPace.next = time.Time{}
	r.e.previewPace.services.Range(func(_, hold any) bool { hold.(*previewHold).nextFetch = time.Time{}; return true })
}

func (r *linkRig) requests() []*http.Request {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.seen)
}

func (r *linkRig) play(s *httpSource, block int64) error {
	n, err := s.ReadAtContext(context.Background(), make([]byte, testBlock), block*testBlock)
	if err == nil && n != testBlock {
		return io.ErrUnexpectedEOF
	}
	return err
}

// A picture's request is the play's own, down to its headers and what it does with a
// redirect. An address that the play may not ask gets no picture either.
func TestPreviewLinkAsksAsThePlayDoes(t *testing.T) {
	for _, tc := range []struct {
		name, target string
		requests     int
		ok           bool
	}{
		{"direct", "", 1, true},
		{"same server", "/other", 2, true},
		{"another host", "http://other.example/film", 2, true},
		{"this machine", "http://this-machine.example/film", 1, false},
		{"login in the address", "http://user:word@other.example/film", 1, false},
		{"Ether's own link", "http://other.example/arr-download/one/stream/x/0", 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const link = "http://link.example/film?token=secret"
			r := newLinkRig(t, link, plainServer)
			if tc.target != "" {
				r.answer = func(w http.ResponseWriter, req *http.Request) bool {
					if req.URL.RawQuery == "" {
						return false
					}
					w.Header().Set("Location", tc.target)
					w.WriteHeader(302)
					return true
				}
			}
			shape := func(all []*http.Request) (out []string) {
				for _, req := range all {
					h := req.Header.Clone()
					h.Del("Range")
					h.Del("Connection") // one request, one connection
					out = append(out, fmt.Sprint(req.Method, req.Host, req.URL, h))
				}
				return out
			}
			cost, err := r.s.FillPreview(t.Context(), 40*testBlock, testBlock)
			picture := r.requests()
			if (err == nil) != tc.ok || cost.Requests != tc.requests || len(picture) != tc.requests {
				t.Fatalf("%+v, %d requests, %v", cost, len(picture), err)
			}
			if err != nil && strings.Contains(err.Error(), "secret") {
				t.Errorf("the error tells the link: %v", err)
			}
			if tc.ok != r.s.f.present(40) {
				t.Error("the piece is not what the answer said")
			}
			if p, _ := r.s.f.payload(); p.URL != link {
				t.Errorf("a picture moved the play to %s", p.URL)
			}
			if err := r.play(r.s, 1); (err == nil) != tc.ok {
				t.Fatalf("the play's read: %v", err)
			}
			play := r.requests()[len(picture):]
			if got, want := shape(picture), shape(play[:min(len(play), tc.requests)]); !slices.Equal(got, want) {
				t.Errorf("a picture asks\n%q\nthe play\n%q", got, want)
			}
		})
	}
}

// What an answer says about the file or the link ends the pictures of this link. What
// it says about the server's load ends them for a while, for every film from there.
func TestPreviewLinkAnswers(t *testing.T) {
	status := func(code int, header ...string) func(http.ResponseWriter, *http.Request) bool {
		return func(w http.ResponseWriter, _ *http.Request) bool {
			for i := 0; i < len(header); i += 2 {
				w.Header().Set(header[i], header[i+1])
			}
			w.WriteHeader(code)
			return true
		}
	}
	other := func(tag string, size int) func(http.ResponseWriter, *http.Request) bool {
		return func(w http.ResponseWriter, req *http.Request) bool {
			w.Header().Set("ETag", tag)
			http.ServeContent(w, req, "film.mkv", time.Time{}, bytes.NewReader(make([]byte, size)))
			return true
		}
	}
	const day = 24 * time.Hour
	for _, tc := range []struct {
		name        string
		answer      func(http.ResponseWriter, *http.Request) bool
		film, other time.Duration // until this film and another one from there are asked for again
	}{
		{"fine", nil, previewGap, previewGap},
		{"no ranges", func(w http.ResponseWriter, _ *http.Request) bool { w.Write(make([]byte, 100)); return true }, day, previewGap},
		{"gone", status(404), day, previewGap},
		{"broken", status(500), previewGap, previewGap},
		{"another size", other(`"one"`, previewFilmSize+1), day, previewGap},
		{"another version", other(`"two"`, previewFilmSize), day, previewGap},
		{"unknown size", func(w http.ResponseWriter, _ *http.Request) bool {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/*", testBlock-1))
			w.WriteHeader(206)
			w.Write(make([]byte, testBlock))
			return true
		}, day, previewGap},
		{"same version", other(`"one"`, previewFilmSize), previewGap, previewGap},
		{"too many requests", status(429, "Retry-After", "600"), 10 * time.Minute, 10 * time.Minute},
		{"too many, no time", status(429), previewPause, previewPause},
		{"overloaded", status(503, "Retry-After", "60"), time.Minute, time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const link = "http://link.example/film"
			r := newLinkRig(t, link, plainServer)
			p := linkPayload(link, link)
			p.LinkVersion = linkVersion(http.Header{"Etag": {`"one"`}})
			if tc.name == "fine" || tc.name == "unknown size" {
				p.LinkVersion = ""
			}
			first, second := r.title(t, "one", p), r.title(t, "two", linkPayload("http://link.example/two", "http://link.example/two"))
			r.answer = tc.answer
			if cost, err := first.FillPreview(t.Context(), 0, testBlock); cost.Requests != 1 {
				t.Fatalf("%+v, %v", cost, err)
			}
			r.answer = status(500)
			var asked [2]time.Duration
			for _, at := range []time.Duration{previewGap, time.Minute, previewPause, 10 * time.Minute, day} {
				for i, s := range []*httpSource{first, second} {
					r.advance.Store(int64(at) + int64(i)*int64(time.Second))
					if asked[i] == 0 {
						r.forgetGaps() // the films share them
						if cost, _ := s.FillPreview(t.Context(), 8*testBlock, testBlock); cost.Requests > 0 {
							asked[i] = at
						}
					}
				}
			}
			if tc.film == day {
				tc.film = 0 // never
			}
			if asked != [2]time.Duration{tc.film, tc.other} {
				t.Errorf("asked again after %v, want %v and %v", asked, tc.film, tc.other)
			}
		})
	}
}

// A refusal counts for the service, whoever was refused: the play of a link, or a film
// of an account at the service that the link leads to.
func TestPreviewLinkSharesPauses(t *testing.T) {
	const service = "http://1.download.real-debrid.com/d/film"
	for _, status := range []int{429, 503} {
		for _, tc := range []struct {
			name, link string
			account    bool // whether a film of the account pauses as well
		}{{"server", "http://link.example/film", false}, {"service", service, true}} {
			t.Run(fmt.Sprint(tc.name, status), func(t *testing.T) {
				r := newLinkRig(t, tc.link, plainServer)
				film := r.title(t, "account", Payload{Kind: config.DebridRealDebrid, Provider: "rd", InfoHash: testHash, Size: previewFilmSize, Path: "film.mkv", URL: "https://2.download.real-debrid.com/d/film"})
				asked := 0
				r.e.previewClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					asked++
					return previewAnswer(req, 500, ""), nil
				})}
				r.answer = func(w http.ResponseWriter, _ *http.Request) bool {
					w.Header().Set("Retry-After", "60")
					w.WriteHeader(status)
					return true
				}
				if err := r.play(r.s, 1); err == nil {
					t.Fatal("the play was not refused")
				}
				r.answer = nil
				next := r.title(t, "next", linkPayload(tc.link+"2", tc.link+"2"))
				check := func(link, account bool) {
					t.Helper()
					before := asked
					cost, _ := next.FillPreview(t.Context(), 0, testBlock)
					r.advance.Add(int64(previewGap))
					film.FillPreview(t.Context(), 0, testBlock)
					r.advance.Add(int64(previewGap))
					if got := asked > before; cost.Requests > 0 != link || got != account {
						t.Errorf("link asked: %v, account asked: %v, want %v and %v", cost.Requests > 0, got, link, account)
					}
				}
				check(false, !tc.account)
				r.advance.Store(int64(previewPause + time.Second)) // the least after 429
				r.forgetGaps()
				cost, err := next.FillPreview(t.Context(), 0, testBlock)
				if cost.Requests != 1 {
					t.Fatalf("after the pause: %+v, %v", cost, err)
				}
				// And the other way round.
				ctx := r.e.providerMediaContext(t.Context(), "rd", service)
				req, _ := http.NewRequestWithContext(ctx, http.MethodGet, service, nil)
				resp, err := r.e.doMediaRequest(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) { return previewAnswer(req, status, "60"), nil })}, req)
				if err != nil {
					t.Fatal(err)
				}
				resp.Body.Close()
				r.forgetGaps()
				if cost, _ := next.FillPreview(t.Context(), 4*testBlock, testBlock); (cost.Requests == 0) != tc.account {
					t.Errorf("after a refusal of the account's film: %+v", cost)
				}
			})
		}
	}
}

// The name of the service stays while the link is renewed and its server names one
// host after the other. A pause stays with it.
func TestPreviewLinkKeepsItsService(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		hosts      []string
	}{
		{"server", "link.example:80", []string{"http://a.example/x", "http://b.example/x"}},
		{"service", config.DebridRealDebrid, []string{"http://1.download.real-debrid.com/x", "http://2.download.real-debrid.com/x"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const link = "http://link.example/film"
			r := newLinkRig(t, link, plainServer)
			move := func(target string, unresolved bool) {
				r.s.f.mu.Lock()
				r.s.f.pl.URL, r.s.f.pl.directUnresolved = target, unresolved
				r.s.f.gen++
				r.s.f.mu.Unlock()
				if got := r.s.PreviewService(); got != tc.want {
					t.Errorf("at %s: %q, want %q", target, got, tc.want)
				}
			}
			move(tc.hosts[0], false)
			r.e.previewPace.refused(r.s.PreviewService(), &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {"60"}}}, r.e.now())
			move(link, true)
			if cost, err := r.s.FillPreview(t.Context(), 0, testBlock); cost.Requests != 0 || err == nil {
				t.Errorf("a picture asked before the play had renewed the link: %+v, %v", cost, err)
			}
			move(tc.hosts[1], false)
			r.advance.Store(int64(59 * time.Second))
			if cost, _ := r.s.FillPreview(t.Context(), 0, testBlock); cost.Requests != 0 {
				t.Error("the pause was lost with the old address")
			}
			r.advance.Store(int64(61 * time.Second))
			if cost, err := r.s.FillPreview(t.Context(), 0, testBlock); cost.Requests != 1 || err != nil {
				t.Errorf("after the pause: %+v, %v", cost, err)
			}
		})
	}
}

// A redirect to a debrid service counts there too: its pause, and its room.
func TestPreviewLinkRedirectToAService(t *testing.T) {
	const target = "http://1.download.real-debrid.com/film"
	for _, tc := range []struct {
		name    string
		trouble func(*linkRig)
		want    int
	}{
		{"fine", func(*linkRig) {}, 2},
		{"paused", func(r *linkRig) {
			r.e.previewPace.refused(config.DebridRealDebrid, &http.Response{StatusCode: 503, Header: http.Header{"Retry-After": {"60"}}}, r.e.now())
		}, 1},
		{"slow since a refusal", func(r *linkRig) {
			r.e.previewPace.refused(config.DebridRealDebrid, &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {"60"}}}, r.e.now().Add(-time.Hour))
			r.e.previewPace.start(r.e.now(), config.DebridRealDebrid)
			r.e.previewPace.next = time.Time{}
		}, 1},
		{"full", func(r *linkRig) { r.e.gate.busy[dialAddr(target)] = 2 }, 1},
		{"full of links", func(r *linkRig) { r.e.linkPlays.open = map[string]int{dialAddr(target): 2} }, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newLinkRig(t, "http://link.example/film", plainServer)
			r.answer = func(w http.ResponseWriter, req *http.Request) bool {
				if req.Host != "link.example" {
					return false
				}
				w.Header().Set("Location", target)
				w.WriteHeader(302)
				return true
			}
			tc.trouble(r)
			var charged []string
			ctx := core.WithBackgroundBudget(t.Context(), func(_ context.Context, resource, service string, n int64) error {
				if n > 0 {
					charged = append(charged, resource+" "+service)
				}
				return nil
			})
			cost, err := r.s.FillPreview(ctx, 0, testBlock)
			// Playback allows the service that the file names, whatever a hop leads to.
			for _, got := range charged {
				if got != "bytes link.example:80" {
					t.Errorf("charged %s", got)
				}
			}
			if len(charged) != tc.want {
				t.Errorf("%d charges for %d requests", len(charged), tc.want)
			}
			if cost.Requests != tc.want || len(r.requests()) != tc.want || (err == nil) != (tc.want == 2) || err != nil && !errors.Is(err, core.ErrNotAvailable) {
				t.Errorf("%+v, %d requests, %v", cost, len(r.requests()), err)
			}
			// Where the link leads is known once a request of the play has gone there.
			if tc.want == 2 {
				if err := r.play(r.s, 1); err != nil || r.s.PreviewService() != config.DebridRealDebrid {
					t.Errorf("after the play's read: %q, %v", r.s.PreviewService(), err)
				}
			}
		})
	}
}

// Pictures speak HTTP/2 where the plays of the link do, on a connection of their own.
func TestPreviewLinkTLS(t *testing.T) {
	for _, http2 := range []bool{true, false} {
		t.Run(fmt.Sprint("HTTP/2 ", http2), func(t *testing.T) {
			var open, opened atomic.Int64
			r := newLinkRig(t, "https://link.example/film", func(s *httptest.Server) {
				s.EnableHTTP2 = http2
				s.Config.ConnState = func(_ net.Conn, state http.ConnState) {
					switch state {
					case http.StateNew:
						open.Add(1)
						opened.Add(1)
					case http.StateClosed, http.StateHijacked:
						open.Add(-1)
					}
				}
				s.StartTLS()
			})
			for _, raw := range []*string{&r.s.f.pl.Link, &r.s.f.pl.URL} {
				*raw = "https://example.com/film" // the name of the test certificate
			}
			if err := r.play(r.s, 1); err != nil {
				t.Fatal(err)
			}
			for i := range int64(2) {
				for r.s.f.delivery.snapshot(r.e.now()).InFlight > 0 { // the play's request ends in its own time
					time.Sleep(time.Millisecond)
				}
				r.advance.Add(int64(2 * previewGap))
				if cost, err := r.s.FillPreview(t.Context(), (40+i)*testBlock, testBlock); err != nil || cost.Requests != 1 || cost.Received != testBlock {
					t.Fatalf("%+v, %v", cost, err)
				}
			}
			want := 1
			if http2 {
				want = 2
			}
			for i, req := range r.requests() {
				if req.ProtoMajor != want {
					t.Errorf("request %d used %s", i, req.Proto)
				}
			}
			if opened.Load() != 3 {
				t.Errorf("%d connections for a play and two pictures", opened.Load())
			}
			for end := time.Now().Add(10 * time.Second); open.Load() > 1; time.Sleep(time.Millisecond) {
				if time.Now().After(end) {
					t.Fatal("a picture's connection stays open")
				}
			}
		})
	}
}

// A play goes first at every stage of a picture's request, and the connection ends.
func TestPlayOfALinkDoesNotWaitForAPicture(t *testing.T) {
	for _, stage := range []string{"dial", "answer", "body"} {
		t.Run(stage, func(t *testing.T) {
			r := newLinkRig(t, "http://link.example/film", plainServer)
			waits, ended := make(chan struct{}), make(chan struct{})
			var once sync.Once
			hang := func(ctx context.Context) {
				once.Do(func() { close(waits) })
				<-ctx.Done()
				close(ended)
			}
			picture := func(req *http.Request) bool {
				return req.Header.Get("Range") == fmt.Sprintf("bytes=%d-%d", 40*testBlock, 41*testBlock-1)
			}
			if stage == "dial" {
				// The guard of the play dials as before, the picture's own never gets there.
				guard := *r.e.svc.direct.guard
				dial := guard.Dial
				guard.Dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
					if mode, _ := ctx.Value(fetchModeKey{}).(fetchMode); mode == fetchPreview {
						hang(ctx)
						return nil, ctx.Err()
					}
					return dial(ctx, network, addr)
				}
				r.e.svc.direct = directClients{guard: &guard}
			}
			r.answer = func(w http.ResponseWriter, req *http.Request) bool {
				if stage == "dial" || !picture(req) {
					return false
				}
				if stage == "body" {
					w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", 40*testBlock, 41*testBlock-1, previewFilmSize))
					w.WriteHeader(206)
					w.Write(r.data[:10])
					w.(http.Flusher).Flush()
				}
				hang(req.Context())
				return true
			}
			done := make(chan error, 1)
			go func() {
				_, err := r.s.FillPreview(t.Context(), 40*testBlock, testBlock)
				done <- err
			}()
			select {
			case <-waits:
			case err := <-done:
				t.Fatalf("the picture did not get that far: %v", err)
			}
			other := r.title(t, "other", linkPayload("http://link.example/other", "http://link.example/other"))
			if err := r.play(other, 1); err != nil {
				t.Fatal(err)
			}
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Errorf("the picture's request ended with %v", err)
			}
			select {
			case <-ended:
			case <-time.After(10 * time.Second):
				t.Fatal("the connection outlives the picture's request")
			}
			if r.s.f.present(40) {
				t.Error("half a piece was kept")
			}
			for end := time.Now().Add(10 * time.Second); r.e.linkPlays.running("link.example:80") != 0; time.Sleep(time.Millisecond) {
				if time.Now().After(end) {
					t.Fatal("a request of the play counts as open for good")
				}
			}
		})
	}
}

// Plays of links at TorBox count for its minute, for pictures alone.
func TestPreviewLinkTorBoxMinute(t *testing.T) {
	const link = "http://nexus-1.soce.tb-cdn.io/film"
	r := newLinkRig(t, link, plainServer)
	ctx := withDirect(t.Context(), linkPayload(link, link))
	for range previewTorBoxLimit {
		r.e.beginLinkRequest(ctx)()
	}
	if cost, _ := r.s.FillPreview(t.Context(), 0, testBlock); cost.Requests != 0 {
		t.Error("a picture went over the limit of the minute")
	}
	if len(r.e.torBoxMedia.hosts) != 0 {
		t.Error("the plays of links slow the account's plays")
	}
	r.advance.Store(int64(time.Minute))
	if cost, err := r.s.FillPreview(t.Context(), 0, testBlock); cost.Requests != 1 || err != nil {
		t.Errorf("a minute later: %+v, %v", cost, err)
	}
	if len(r.e.linkPlays.sent) != 0 {
		t.Error("old requests are kept")
	}
}

// HTTP/2 can send a request again on a new connection. Only one is paid for.
func TestPreviewSendsOnce(t *testing.T) {
	s := previewTestFile(t, config.DebridRealDebrid, EngineOptions{Cache: &previewTestCache{memCache: newMemCache()}})
	client, server := net.Pipe()
	defer server.Close()
	s.f.e.previewClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		trace := httptrace.ContextClientTrace(req.Context())
		trace.GotConn(httptrace.GotConnInfo{})
		trace.GotConn(httptrace.GotConnInfo{Conn: client})
		if _, err := client.Write([]byte("again")); err == nil {
			t.Error("the second connection is open")
		}
		return nil, io.ErrUnexpectedEOF
	})}
	if cost, err := s.FillPreview(t.Context(), 0, testBlock); cost.Requests != 1 || !errors.Is(err, core.ErrNotAvailable) || errors.Is(err, core.ErrSourceUnavailable) {
		t.Errorf("%+v, %v", cost, err)
	}
}

// Servers that refuse are remembered up to a number. A debrid service always is.
func TestPreviewLinkHoldsAreBounded(t *testing.T) {
	var p previewPace
	now := time.Now()
	refusal := &http.Response{StatusCode: 429, Header: http.Header{}}
	p.refused(config.DebridRealDebrid, refusal, now.Add(-time.Hour))
	p.refused("debridge|bridge.example:8080", refusal, now.Add(-time.Hour))
	for i := range maxLinkHolds + 10 {
		p.refused(fmt.Sprintf("host%d.example:443", i), refusal, now.Add(time.Duration(i)*time.Second))
	}
	n := 0
	p.services.Range(func(any, any) bool { n++; return true })
	for i := range 3 { // several at once
		hold := &previewHold{link: true}
		hold.until.Store(&now)
		p.services.Store(fmt.Sprintf("late%d.example:443", i), hold)
	}
	p.forgetLinks()
	late := 0
	p.services.Range(func(any, any) bool { late++; return true })
	if late != maxLinkHolds+2 {
		t.Errorf("%d kept after several at once", late)
	}
	_, first := p.services.Load("host9.example:443")
	_, kept := p.services.Load("host10.example:443")
	_, service := p.services.Load(config.DebridRealDebrid)
	if n != maxLinkHolds+2 || first || !kept || !service {
		t.Errorf("%d kept, oldest %v, next %v, service %v", n, first, kept, service)
	}
}

// A link's revision tells the files behind it apart, and is there without any help
// from its server.
func TestLinkRevision(t *testing.T) {
	const link = "http://link.example/film"
	r := newLinkRig(t, link, plainServer)
	with := func(change func(*Payload)) string {
		p := linkPayload(link, link)
		change(&p)
		return r.title(t, "film", p).LinkRevision()
	}
	same := with(func(*Payload) {})
	seen := map[string]bool{same: true}
	if same == "" || with(func(p *Payload) { p.URL = "http://other.example/new-target" }) != same {
		t.Errorf("revision %q does not outlast a redirect", same)
	}
	for name, change := range map[string]func(*Payload){
		"size":    func(p *Payload) { p.Size++ },
		"link":    func(p *Payload) { p.Link += "2" },
		"version": func(p *Payload) { p.LinkVersion = linkVersion(http.Header{"Etag": {`"one"`}}) },
		"date":    func(p *Payload) { p.LinkVersion = linkVersion(http.Header{"Last-Modified": {"yesterday"}}) },
		"account": func(p *Payload) { p.MediaLink, p.InfoHash = false, testHash },
	} {
		if got := with(change); got == "" || seen[got] {
			t.Errorf("%s: revision %q is not its own", name, got)
		} else {
			seen[got] = true
		}
	}
	// Values that say nothing about the bytes, or say it twice, change nothing. And
	// no play loads its pieces again for any of them.
	header := func(tag, date string) string {
		return linkVersion(http.Header{"Etag": {tag}, "Last-Modified": {date}})
	}
	if header(`"one"`, "today") != header(`"one"`, "yesterday") || header(`W/"one"`, "today") != header(`W/"two"`, "today") ||
		header(`W/"one"`, "") != "" || header(`"one"`, "") == header(`"two"`, "") || header("", "today") == header("", "yesterday") {
		t.Error("a strong tag counts, else the date, else nothing")
	}
	p := linkPayload(link, link)
	tag := p.fileTag()
	if p.LinkVersion = header(`"one"`, ""); p.fileTag() != tag {
		t.Error("the version changed the cached pieces' tag")
	}
	if got := with(func(p *Payload) { p.MediaLink = false }); got != "" {
		t.Errorf("an add-on's stream has revision %q", got)
	}
}

// A title opened again within minutes goes by what its link leads to now, without
// touching the play that is still open, or what is on the disk.
func TestReopenedLinkIsTheFileOfToday(t *testing.T) {
	const link = "http://link.example/film"
	version := func(tag string) string { return linkVersion(http.Header{"Etag": {tag}}) }
	for _, tc := range []struct {
		name   string
		change func(*Payload)
		same   bool
	}{
		{"nothing", func(*Payload) {}, true},
		{"another version", func(p *Payload) { p.LinkVersion = version(`"two"`) }, false},
		{"another link", func(p *Payload) { p.Link, p.URL = link+"2", link+"2" }, false},
		{"no plain link any more", func(p *Payload) { p.MediaLink, p.LinkVersion = false, "" }, false},
		{"a plain link now", func(p *Payload) { p.MediaLink = true }, false},
	} {
		for _, playing := range []bool{true, false} {
			t.Run(fmt.Sprint(tc.name, " while playing ", playing), func(t *testing.T) {
				r := newLinkRig(t, link, plainServer)
				p := linkPayload(link, link)
				p.LinkVersion = version(`"one"`)
				if tc.name == "a plain link now" {
					p.MediaLink, p.LinkVersion = false, ""
				}
				open := func(p Payload) *httpSource {
					t.Helper()
					src, err := r.e.Open(t.Context(), "reopened", p.Encode())
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { src.Close() })
					return src.(*httpSource)
				}
				first := open(p)
				if err := r.play(first, 1); err != nil {
					t.Fatal(err)
				}
				awaitDisk(t, first.f) // a read does not wait for its piece to be stored
				was := first.LinkRevision()
				if !playing {
					first.Close()
				}
				asked := len(r.requests())
				tc.change(&p)
				second := open(p)
				if got := second.LinkRevision(); (got == was) != tc.same || got != r.title(t, "other", p).LinkRevision() {
					t.Errorf("revision %q after %q", got, was)
				}
				if (second.f == first.f) != tc.same || playing && (first.LinkRevision() != was || first.f.ctx.Err() != nil) {
					t.Error("the first play lost its file")
				}
				if err := r.play(second, 1); err != nil || len(r.requests()) != asked {
					t.Errorf("a piece on the disk was loaded again: %v", err)
				}
				if playing {
					if err := r.play(first, 3); err != nil {
						t.Errorf("the first play: %v", err)
					}
				}
			})
		}
	}
}

// A fill ends in time, whatever its server sends, and lets go of the only place.
func TestPreviewFillHasATimeLimit(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer func(http.ResponseWriter, *http.Request) bool
		after  time.Duration
	}{
		{"no answer", func(_ http.ResponseWriter, r *http.Request) bool { <-r.Context().Done(); return true }, 15 * time.Second}, // as for a play
		{"redirect without an end", func(w http.ResponseWriter, r *http.Request) bool {
			w.Header().Set("Location", "/other")
			w.Header().Set("Content-Length", "100")
			w.WriteHeader(302)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return true
		}, previewFillLimit},
		{"a byte now and then", func(w http.ResponseWriter, r *http.Request) bool {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", testBlock-1, previewFilmSize))
			w.WriteHeader(206)
			for r.Context().Err() == nil {
				w.Write([]byte{0})
				w.(http.Flusher).Flush()
				time.Sleep(7 * time.Second)
			}
			return true
		}, previewFillLimit},
	} {
		for _, account := range []bool{false, true} {
			t.Run(fmt.Sprint(tc.name, " account ", account), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r := newLinkRig(t, "http://link.example/film", func(*httptest.Server) {}) // no real port, which would hold the clock
					r.dial = httptest.NewTestServer(t, r.handler).Client().Transport.(*http.Transport).DialContext
					r.answer = func(w http.ResponseWriter, req *http.Request) bool {
						return req.URL.Path != "/next" && tc.answer(w, req)
					}
					s := r.s
					if account {
						s = r.account(t)
					}
					began := time.Now()
					cost, err := s.FillPreview(t.Context(), 0, testBlock)
					if took := time.Since(began); cost.Requests != 1 || took != tc.after || !errors.Is(err, context.DeadlineExceeded) {
						t.Errorf("after %v: %+v, %v", took, cost, err)
					}
					r.advance.Store(int64(previewGap))
					next := r.title(t, "next", linkPayload("http://link.example/next", "http://link.example/next"))
					if cost, err := next.FillPreview(t.Context(), 0, testBlock); cost.Requests != 1 || err != nil {
						t.Errorf("the next title's: %+v, %v", cost, err)
					}
				})
			})
		}
	}
}

// account is a title of a debrid account whose requests come to the rig's server too.
func (r *linkRig) account(t *testing.T) *httpSource {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy, tr.DisableKeepAlives, tr.ResponseHeaderTimeout = nil, true, 15*time.Second // as configureStreamingTransport
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return r.e.svc.direct.guard.Dial(ctx, network, "")
	}
	r.e.previewClient = &http.Client{Transport: tr}
	return r.title(t, "account", Payload{Kind: config.DebridRealDebrid, Provider: "rd", InfoHash: testHash, Size: previewFilmSize, Path: "film.mkv", URL: "http://1.download.real-debrid.com/d/film?token=secret"})
}

// What goes wrong is told, and logged, without any address.
func TestPreviewErrorsTellNoAddress(t *testing.T) {
	for name, answer := range map[string]func(http.ResponseWriter, *http.Request) bool{
		"redirect to nowhere": func(w http.ResponseWriter, _ *http.Request) bool {
			w.Header().Set("Location", "http://other.example/%zz?token=secret")
			w.WriteHeader(302)
			return true
		},
		"cut off before the answer": func(w http.ResponseWriter, _ *http.Request) bool {
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close()
			return true
		},
		"cut off in the answer": func(w http.ResponseWriter, _ *http.Request) bool {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", testBlock-1, previewFilmSize))
			w.WriteHeader(206)
			w.Write([]byte("few"))
			return true
		},
		"refused": func(w http.ResponseWriter, _ *http.Request) bool { w.WriteHeader(429); return true },
	} {
		for _, account := range []bool{false, true} {
			t.Run(fmt.Sprint(name, " account ", account), func(t *testing.T) {
				const link = "http://link.example/film?token=secret"
				r := newLinkRig(t, link, plainServer)
				r.answer = answer
				s := r.s
				if account {
					s = r.account(t)
				}
				_, err := s.FillPreview(t.Context(), 0, testBlock)
				if !errors.Is(err, core.ErrSourceUnavailable) {
					t.Fatalf("class of %v", err)
				}
				for _, part := range []string{"secret", ".example", ".com", "http:", "127.0.0.1", "film"} {
					if strings.Contains(err.Error(), part) {
						t.Errorf("%q has %q", err, part)
					}
				}
			})
		}
	}
}

// The first look at a link can be refused as well. That pauses the thumbnails like a
// refusal in the play.
func TestPreviewPausesAfterARefusedFirstLook(t *testing.T) {
	const link = "http://link.example/film"
	for _, status := range []int{429, 503} {
		for _, after := range []string{"", "60"} {
			for _, target := range []string{"", "http://1.download.real-debrid.com/d/film"} {
				t.Run(fmt.Sprint(status, " after ", after, " at ", target), func(t *testing.T) {
					r := newLinkRig(t, link, plainServer)
					r.answer = func(w http.ResponseWriter, req *http.Request) bool {
						if target != "" && req.Host == "link.example" {
							w.Header().Set("Location", target)
							w.WriteHeader(302)
							return true
						}
						if after != "" {
							w.Header().Set("Retry-After", after)
						}
						w.WriteHeader(status)
						return true
					}
					if _, err := r.e.svc.MediaLinkPayload(t.Context(), core.Release{ID: "local:one", Name: "Film", StreamURL: link}); err == nil {
						t.Fatal("not refused")
					}
					r.answer = nil
					titles := []string{link + "2"}
					if target != "" {
						titles = append(titles, target+"2")
					}
					for i, raw := range titles {
						if cost, _ := r.title(t, fmt.Sprint(i), linkPayload(raw, raw)).FillPreview(t.Context(), 0, testBlock); cost.Requests != 0 {
							t.Errorf("a picture was asked for at %s", raw)
						}
					}
					r.advance.Store(int64(previewPause))
					if cost, err := r.title(t, "later", linkPayload(titles[0], titles[0])).FillPreview(t.Context(), 0, testBlock); cost.Requests != 1 || err != nil {
						t.Errorf("after the pause: %+v, %v", cost, err)
					}
				})
			}
		}
	}
}

// An account that is paused gets no request by way of a link either.
func TestPreviewLinkLeadsToAPausedAccount(t *testing.T) {
	r := newLinkRig(t, "http://link.example/film", plainServer)
	r.answer = func(w http.ResponseWriter, _ *http.Request) bool {
		w.Header().Set("Location", "http://1.download.real-debrid.com/d/film")
		w.WriteHeader(302)
		return true
	}
	account := r.e.svc.entryByID("rd")
	account.mu.Lock()
	account.until = r.e.now().Add(time.Hour)
	account.mu.Unlock()
	if cost, err := r.s.FillPreview(t.Context(), 0, testBlock); cost.Requests != 1 || !errors.Is(err, core.ErrNotAvailable) {
		t.Errorf("%+v, %v", cost, err)
	}
}
