package debrid

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

var lifecycleKinds = []string{"realdebrid", "alldebrid", "torbox", "debridlink", "offcloud", "premiumize", "torrin", "debridge", "plugin"}

// An account can acknowledge an add before it appears in a hash search.
// Count only provisioning calls, not availability, status or link requests.
type lifecycleAccount struct {
	t             *testing.T
	kind          string
	url           string
	clock         *testClock
	state         atomic.Value
	listed        atomic.Bool
	adds, removes atomic.Int32
}

func newLifecycle(t *testing.T, kind, state string) *lifecycleAccount {
	t.Helper()
	f := &lifecycleAccount{t: t, kind: kind, clock: newClock()}
	f.state.Store(state)
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	f.url = srv.URL
	return f
}

func (f *lifecycleAccount) service(db *sql.DB, node clusterbus.Node) *Service {
	opts := fastOpts(f.url)
	opts.Now = f.clock.now
	opts.ReadyPolls = 1
	cfg := config.Debrid{RemoveUncached: f.state.Load() == "cleanup", Providers: []config.DebridProvider{{ID: "account", Kind: f.kind, Enabled: true, APIKey: testKey}}}
	if f.kind == "debridge" {
		cfg.Providers[0].BaseURL = f.url
	}
	if f.kind == "plugin" {
		cfg.Providers = nil
	}
	s := NewService(cfg, Options{DB: db, UncachedTTL: time.Second, Now: f.clock.now, ProviderOptions: opts, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if f.kind == "plugin" {
		s.RegisterPluginProvider("fixture", "fixture", &lifecyclePlugin{f: f})
	}
	if node != nil {
		s.SetCluster(node)
	}
	f.t.Cleanup(func() { s.SetCluster(nil); s.Close() })
	return s
}

func (f *lifecycleAccount) run(ctx context.Context, s *Service) error {
	_, err := s.acquireOn(ctx, s.active()[0], Payload{InfoHash: testHash, Magnet: bareMagnet(testHash), Private: f.state.Load() == "private"}, acquireReq(false).Choose, f.state.Load() != "cleanup", false)
	return err
}

func (f *lifecycleAccount) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	state := f.state.Load().(string)
	ready := state == "ready"
	q := r.URL.Query()
	path := r.URL.Path
	send := func(v string, args ...any) { fmt.Fprintf(w, v, args...) }
	class := endpointClass(apiRequest{method: r.Method, path: path, query: q})
	if class == "add" || path == "/v1/streams" {
		f.adds.Add(1)
		switch state {
		case "reject":
			w.WriteHeader(401)
			if f.kind == "debridge" {
				send(`{"error":"unauthenticated"}`)
				return
			}
			send(`{"success":false,"error":"NOAUTH","status":"error","message":"Not logged in."}`)
			return
		case "server-error":
			w.WriteHeader(503)
			send(`{"success":false,"error":"NOT_CACHED"}`)
			return
		case "503":
			w.Header().Set("Retry-After", "1")
			http.Error(w, "unknown", http.StatusServiceUnavailable)
			return
		}
	}
	if class == "delete" {
		f.removes.Add(1)
		send(`{"status":"success","success":true,"data":{},"value":{}}`)
		return
	}
	if class == "info" && state == "throttle" {
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(429)
		return
	}
	if class == "info" && state == "failure" {
		http.Error(w, "unknown", http.StatusBadGateway)
		return
	}
	switch path {
	case "/torrents/addMagnet":
		w.WriteHeader(201)
		send(`{"id":"77"}`)
	case "/torrents":
		if f.listed.Load() {
			send(`[{"id":"77","hash":"%s","status":"downloaded"}]`, testHash)
		} else {
			send("[]")
		}
	case "/torrents/info/77":
		if state == "invisible" {
			http.NotFound(w, r)
			return
		}
		status := "downloading"
		if ready {
			status = "downloaded"
		} else if state == "terminal" {
			status = "dead"
		}
		send(`{"id":"77","hash":"%s","status":"%s","files":[{"id":1,"path":"/Film.mkv","bytes":2000000000,"selected":1}],"links":["https://rd.example/film"]}`, testHash, status)
	case "/unrestrict/link":
		send(`{"download":"https://cdn.example/film","filesize":2000000000}`)
	case "/v4/magnet/upload":
		send(`{"status":"success","data":{"magnets":[{"id":77,"ready":false}]}}`)
	case "/v4.1/magnet/status":
		code := 1
		if ready {
			code = 4
		} else if state == "terminal" {
			code = 11
		}
		if q.Get("id") == "" && !f.listed.Load() || state == "invisible" {
			send(`{"status":"success","data":{"magnets":[]}}`)
			return
		}
		send(`{"status":"success","data":{"magnets":[{"id":77,"hash":"%s","statusCode":%d}]}}`, testHash, code)
	case "/v4/magnet/files":
		send(`{"status":"success","data":{"magnets":[{"id":"77","files":[{"n":"Film.mkv","s":2000000000,"l":"https://alldebrid.com/f/film"}]}]}}`)
	case "/v4/link/unlock":
		send(`{"status":"success","data":{"link":"https://cdn.example/film","filesize":2000000000}}`)
	case "/torrents/createtorrent":
		w.Header().Set("Date", f.clock.now().UTC().Format(http.TimeFormat))
		tbOK(w, `{"torrent_id":77}`)
	case "/torrents/mylist":
		if q.Get("id") == "" {
			if f.listed.Load() {
				tbOK(w, fmt.Sprintf(`[{"id":77,"hash":"%s","download_present":true}]`, testHash))
			} else {
				tbOK(w, "[]")
			}
			return
		}
		if state == "invisible" {
			tbOK(w, "[]")
			return
		}
		status := "downloading"
		if state == "terminal" {
			status = "removed"
		}
		tbOK(w, fmt.Sprintf(`{"id":77,"hash":"%s","created_at":"%s","download_state":"%s","download_present":%t,"files":[{"id":1,"name":"Film.mkv","size":2000000000}]}`, testHash, f.clock.now().UTC().Format(time.RFC3339), status, ready))
	case "/torrents/requestdl":
		tbOK(w, `"https://cdn.example/film"`)
	case "/seedbox/add":
		send(`{"success":true,"value":{"id":"77"}}`)
	case "/seedbox/list":
		if q.Get("ids") == "" && !f.listed.Load() || state == "invisible" {
			send(`{"success":true,"value":[]}`)
			return
		}
		pct := 10
		if ready || state == "terminal" {
			pct = 100
		}
		send(`{"success":true,"value":[{"id":"77","hashString":"%s","downloadPercent":%d,"isZip":%t,"files":[{"id":"1","name":"Film.mkv","size":2000000000,"downloadPercent":%d,"downloadUrl":"https://cdn.example/film"}]}]}`, testHash, pct, state == "terminal", pct)
	case "/cloud":
		send(`{"requestId":"77"}`)
	case "/cloud/status":
		status := "downloading"
		if ready {
			status = "downloaded"
		} else if state == "terminal" {
			status = "error"
		}
		if state == "invisible" {
			send("{}")
			return
		}
		send(`{"status":"%s"}`, status)
	case "/cloud/history":
		if f.listed.Load() {
			send(`[{"requestId":"77","status":"downloaded","originalLink":"%s"}]`, bareMagnet(testHash))
		} else {
			send("[]")
		}
	case "/cloud/explore/77":
		send(`[{"id":"1","path":"Film.mkv","size":2000000000,"url":"https://cdn.example/film"}]`)
	case "/cache/info":
		send(`[{"cached":true}]`)
	case "/cache/check":
		send(`{"status":"success","response":[%t]}`, ready)
	case "/transfer/create":
		if state == "terminal" {
			send(`{"status":"error","message":"not cached"}`)
			return
		}
		if state == "invisible" {
			send(`{"status":"success"}`)
			return
		}
		send(`{"status":"success","id":"77"}`)
	case "/transfer/directdl":
		send(`{"status":"success","content":[{"path":"Film.mkv","size":2000000000,"link":"https://cdn.example/film"}]}`)
	case "/api/availability":
		send(`{"%s":{"available":true}}`, testHash)
	case "/api/jobs", "/api/jobs/77":
		if class == "list" {
			if f.listed.Load() {
				send(`[{"id":"77","info_hash":"%s","status":"complete"}]`, testHash)
			} else {
				send("[]")
			}
			return
		}
		if r.Method == "POST" {
			w.WriteHeader(202)
		} else if state == "invisible" {
			http.NotFound(w, r)
			return
		}
		if ready {
			send(`{"id":"77","status":"complete","stream_urls":[{"file_name":"Film.mkv","size":2000000000,"signed_url":"https://cdn.example/film"}]}`)
			return
		}
		status := "queued"
		if state == "terminal" {
			status = "evicted"
		} else if state == "failed" {
			status = "failed"
		} else if state == "invisible" || state == "failure" {
			status = "complete"
		}
		send(`{"id":"77","status":"%s"}`, status)
	case "/v1/streams":
		if ready {
			send(`{"files":[{"path":"Film.mkv","size":2000000000,"link":"https://cdn.example/film"}],"ttl_seconds":3600}`)
			return
		}
		if state == "invisible" {
			send(`{"files":[]}`)
			return
		}
		reason := "verify_timeout"
		if state == "terminal" {
			reason = "not_cached_slate"
		}
		send(`{"transient":true,"transient_reason":"%s"}`, reason)
	default:
		f.t.Errorf("unexpected request %s %s", r.Method, path)
		http.NotFound(w, r)
	}
}

type lifecyclePlugin struct {
	Provider
	f       *lifecycleAccount
	entered chan string
	gate    chan struct{}
}

func (p *lifecyclePlugin) Find(context.Context, string) (string, error) {
	if p.f.listed.Load() {
		return "77", nil
	}
	return "", nil
}
func (p *lifecyclePlugin) Acquire(ctx context.Context, r AcquireRequest) (*Acquired, error) {
	if p.entered != nil {
		p.entered <- r.TorrentID
		<-p.gate
	}
	state := p.f.state.Load().(string)
	added := r.TorrentID == ""
	if added {
		p.f.adds.Add(1)
		claim := r.ClaimAdd(ctx)
		if state == "reject" {
			r.ClaimAnswered(ctx, claim, "", false, nil)
			return nil, core.ErrNotCached
		}
		if state == "503" {
			r.ClaimAnswered(ctx, claim, "", false, ErrTransport)
			return nil, ErrTransport
		}
		claim = r.ClaimAnswered(ctx, claim, "77", true, nil)
		if state == "cleanup" {
			r.RemoveAdded(ctx, claim, "77", func(context.Context, string) error { p.f.removes.Add(1); return nil })
			return nil, core.ErrNotCached
		}
	}
	switch state {
	case "pending":
		return nil, pending("77", core.ErrNotCached)
	case "terminal":
		return nil, ErrGone
	case "ready":
		return &Acquired{TorrentID: "77", Added: added, File: File{ID: "1", Path: "Film.mkv", Size: 2000000000}, direct: &DirectLink{URL: "https://cdn.example/film", Size: 2000000000}}, nil
	}
	return nil, ErrTransient
}

func lifecycleAnswer(s *Service) string {
	p := s.active()[0].api
	a := p.answer(context.Background(), answerKey{hash: testHash}, p.clock())
	if a.verdict == "" {
		return "-"
	}
	return a.verdict + "/" + a.torrentID
}

// Two successive foreground acquisitions against the same account.
// Captured on beta with this fixture. Each cell gives the answer after
// either call and the total number of provisioning calls after both.
type replayResult struct {
	answer string
	adds   int32
}

var replayStates = []string{"pending", "invisible", "terminal", "failure", "ready"}
var replayResults = map[string][]replayResult{
	"realdebrid": {{"pending/77", 1}, {"pending/77", 2}, {"cold/", 2}, {"pending/77", 1}, {"cached/77", 1}},
	"alldebrid":  {{"pending/77", 1}, {"-", 2}, {"-", 2}, {"-", 2}, {"cached/77", 1}},
	"torbox":     {{"pending/77", 1}, {"pending/77", 2}, {"pending/77", 1}, {"-", 2}, {"cached/77", 1}},
	"debridlink": {{"pending/77", 1}, {"pending/77", 2}, {"-", 2}, {"-", 2}, {"cached/77", 1}},
	"offcloud":   {{"pending/77", 1}, {"-", 2}, {"cold/", 2}, {"-", 2}, {"cached/77", 1}},
	"premiumize": {{"-", 2}, {"-", 2}, {"cold/", 2}, {"-", 2}, {"cached/", 0}},
	"torrin":     {{"-", 2}, {"-", 2}, {"-", 2}, {"-", 2}, {"-", 2}},
	"debridge":   {{"-", 2}, {"-", 2}, {"-", 2}, {"-", 2}, {"-", 2}},
	"plugin":     {{"pending/77", 1}, {"-", 2}, {"-", 2}, {"-", 2}, {"cached/77", 1}},
}

func TestPlayAdapterLifecycle(t *testing.T) {
	for _, kind := range lifecycleKinds {
		for i, state := range replayStates {
			t.Run(kind+"/"+state, func(t *testing.T) {
				f := newLifecycle(t, kind, state)
				s := f.service(nil, nil)
				play := core.WithExplicitPlay(t.Context())
				want := replayResults[kind][i]
				for attempt := 1; attempt <= 2; attempt++ {
					err := f.run(play, s)
					if (err == nil) != (state == "ready") || errors.Is(err, core.ErrPreparing) || lifecycleAnswer(s) != want.answer {
						t.Errorf("call %d: answer %q, want %q, error %v", attempt, lifecycleAnswer(s), want.answer, err)
					}
				}
				if got := f.adds.Load(); got != want.adds {
					t.Errorf("provisioning calls %d, want %d", got, want.adds)
				}
			})
		}
	}
}
