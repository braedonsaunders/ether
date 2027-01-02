package debrid

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// holdServer takes n connections to a server, as other titles of the account
// would: on the server itself and of the budget they count against.
func holdServer(t *testing.T, e *Engine, f *remoteFile, addr string, n int) []func() {
	t.Helper()
	p, _ := f.payload()
	take := func(try func(string) (func(), bool), key string) (release func()) {
		if !waitUntil(5*time.Second, func() (ok bool) { // an answered read returns its connection soon
			release, ok = try(key)
			return ok
		}) {
			t.Fatal("no connection left to hold")
		}
		return release
	}
	var held []func()
	for range n {
		host, shared := take(e.gate.tryAcquire, addr), take(e.tryMediaSlot, e.budget(p, addr))
		release := func() { host(); shared() }
		t.Cleanup(release)
		held = append(held, release)
	}
	return held
}

// pressPlay opens the fixture's title again the way Play does.
func pressPlay(t *testing.T, e *Engine, title string, raw []byte) readAtContexter {
	t.Helper()
	src, err := e.Open(core.WithExplicitPlay(context.Background()), title, raw)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { src.Close() })
	return src.(readAtContexter)
}

func searchEnded(t *testing.T, f *remoteFile) {
	t.Helper()
	if !waitUntil(5*time.Second, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return !f.discovering
	}) {
		t.Fatal("the search never ended")
	}
}

func TestSpreadPlay(t *testing.T) {
	const wait = 400 * time.Millisecond // until the title's own server has a connection
	for _, tc := range []struct {
		name     string
		off      bool
		held     int
		pressed  bool
		refuses  bool // the other server does not serve the link
		bothFull bool
		moves    bool
	}{
		{name: "full server", held: defaultHostConnections, pressed: true, moves: true},
		{name: "option off", off: true, held: defaultHostConnections, pressed: true},
		{name: "one connection free", held: defaultHostConnections - 1, pressed: true},
		{name: "nobody pressed Play", held: defaultHostConnections},
		{name: "other server refuses", held: defaultHostConnections, pressed: true, refuses: true},
		{name: "other server is full too", held: defaultHostConnections, pressed: true, bothFull: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, f, raw, own, _, src := rerouteWaveFixture(t, "spread")
			cfg := e.svc.Config()
			cfg.Providers[0].SpreadPlays = !tc.off
			e.svc.UpdateConfig(cfg)
			quiet := newMediaServer(t, 4<<20)
			if !tc.refuses {
				quiet.issue(payloadToken(t, raw))
			}
			recordFreshestFirst(e, []*mediaServer{quiet})
			reader := src.(readAtContexter)
			if tc.pressed {
				reader = pressPlay(t, e, "spread", raw)
			}
			held := holdServer(t, e, f, dialAddr(own), tc.held)
			if tc.bothFull {
				holdServer(t, e, f, dialAddr(quiet.URL), defaultHostConnections)
			}
			if !tc.moves { // the read has to be served by its own server in the end
				free := time.AfterFunc(wait, held[0])
				defer free.Stop()
			}
			buf := make([]byte, testBlock)
			readBlock(t, reader, buf, 1<<20)
			if !bytes.Equal(buf, quiet.data[1<<20:1<<20+testBlock]) {
				t.Fatal("wrong bytes")
			}
			f.mu.Lock()
			s := f.spread
			f.mu.Unlock()
			searchEnded(t, f)
			want := own
			if tc.moves {
				want = quiet.URL
			}
			if p, _ := f.payload(); dialAddr(p.URL) != dialAddr(want) || p.OnReplayEdge != tc.moves {
				t.Fatalf("server = %s, replay %v, want %s", dialAddr(p.URL), p.OnReplayEdge, dialAddr(want))
			}
			if !tc.moves && !tc.refuses && quiet.requests.Load() != 0 {
				t.Fatal("tested another server without a reason")
			}
			f.mu.Lock()
			searching, stop := f.discovering, f.huntCancel
			f.mu.Unlock()
			if s != nil && (searching || stop != nil || len(f.rerouteSem) != 0) {
				t.Fatal("the search still blocks a recovery")
			}
		})
	}
}

// Only an account that spreads its plays counts connections for each server.
func TestSpreadPlayBudget(t *testing.T) {
	e, f, _, own, _, _ := rerouteWaveFixture(t, "spread-budget")
	p, _ := f.payload()
	if a, b := e.budget(p, dialAddr(own)), e.budget(p, "other:443"); a != mediaBudget || b != mediaBudget {
		t.Fatalf("option off: budgets %q and %q, want the common one", a, b)
	}
	cfg := e.svc.Config()
	cfg.Providers[0].SpreadPlays = true
	e.svc.UpdateConfig(cfg)
	if a, b := e.budget(p, dialAddr(own)), e.budget(p, "other:443"); a == b || a == mediaBudget || b == mediaBudget {
		t.Fatalf("option on: budgets %q and %q, want one for each server", a, b)
	}
	p.Kind = config.DebridRealDebrid
	if got := e.budget(p, dialAddr(own)); got != mediaBudget {
		t.Fatalf("another service: budget %q, want the common one", got)
	}
}

// All servers together get no more than the total.
func TestSpreadPlayTotal(t *testing.T) {
	e, f, _, _, _, _ := rerouteWaveFixture(t, "spread-total")
	cfg := e.svc.Config()
	cfg.Providers[0].SpreadPlays = true
	e.svc.UpdateConfig(cfg)
	p, _ := f.payload()
	var held []func()
	defer func() {
		for _, release := range held {
			release()
		}
	}()
	for i := range spreadTotalConnections {
		release, ok := e.tryMediaSlot(e.budget(p, fmt.Sprintf("s%d:443", i/defaultConnections)))
		if !ok {
			t.Fatalf("connection %d refused below the total", i+1)
		}
		held = append(held, release)
	}
	next := e.budget(p, "next:443")
	if _, ok := e.tryMediaSlot(next); ok {
		t.Fatal("a connection past the total was admitted")
	}
	// Other services and accounts keep their own budget.
	if release, ok := e.tryMediaSlot(mediaBudget); !ok {
		t.Fatal("the total held up the common budget")
	} else {
		release()
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := e.mediaSlot(ctx, next, func() bool { return true }, nil); err == nil {
		t.Fatal("a queued connection past the total was admitted")
	}
	held[0]()
	held = held[1:]
	// The refused requests must not have kept their server's connections.
	for i := range defaultConnections {
		release, ok := e.mediaGate.tryAcquire(next)
		if !ok {
			t.Fatalf("server connection %d was not returned", i+1)
		}
		held = append(held, release)
	}
	held[len(held)-1]()
	held = held[:len(held)-1]
	release, err := e.mediaSlot(t.Context(), next, func() bool { return true }, nil)
	if err != nil {
		t.Fatal(err)
	}
	release()
}

// A title its own server already serves stays there when that server fills up.
func TestSpreadPlayLeavesAServedTitle(t *testing.T) {
	e, f, raw, own, _, _ := rerouteWaveFixture(t, "spread-served")
	cfg := e.svc.Config()
	cfg.Providers[0].SpreadPlays = true
	e.svc.UpdateConfig(cfg)
	quiet := newMediaServer(t, 4<<20)
	quiet.issue(payloadToken(t, raw))
	recordFreshestFirst(e, []*mediaServer{quiet})
	reader, buf := pressPlay(t, e, "spread-served", raw), make([]byte, testBlock)
	readBlock(t, reader, buf, 1<<20)
	held := holdServer(t, e, f, dialAddr(own), defaultHostConnections)
	free := time.AfterFunc(400*time.Millisecond, held[0])
	defer free.Stop()
	readBlock(t, reader, buf, 3<<20)
	if p, _ := f.payload(); p.URL != own || quiet.requests.Load() != 0 {
		t.Fatalf("server = %s, %d tests of another one", dialAddr(p.URL), quiet.requests.Load())
	}
}

// Broken servers do not end the search: it goes on to the next one while the
// title still queues for its own.
func TestSpreadPlayTriesTheNextServers(t *testing.T) {
	e, f, raw, own, _, _ := rerouteWaveFixture(t, "spread-next")
	cfg := e.svc.Config()
	cfg.Providers[0].SpreadPlays = true
	e.svc.UpdateConfig(cfg)
	token, hold := payloadToken(t, raw), make(chan struct{})
	refuses, hangs, alsoRefuses, works := newMediaServer(t, 4<<20), newMediaServer(t, 4<<20), newMediaServer(t, 4<<20), newMediaServer(t, 4<<20)
	hangs.issue(token)
	hangs.gate[token+"|"+probeRangeAt(0)] = hold
	defer close(hold)
	works.issue(token)
	recordFreshestFirst(e, []*mediaServer{refuses, hangs, alsoRefuses, works})
	reader := pressPlay(t, e, "spread-next", raw)
	holdServer(t, e, f, dialAddr(own), defaultHostConnections)
	readBlock(t, reader, make([]byte, testBlock), 1<<20)
	if p, _ := f.payload(); dialAddr(p.URL) != dialAddr(works.URL) {
		t.Fatalf("server = %s, want the last one, %s", dialAddr(p.URL), dialAddr(works.URL))
	}
	for i, m := range []*mediaServer{refuses, hangs, alsoRefuses} {
		if m.requests.Load() == 0 {
			t.Errorf("server %d was not tested", i)
		}
	}
}

// The viewer gives up while the title queues: nothing keeps searching.
func TestSpreadPlayEndsWithItsReads(t *testing.T) {
	e, f, raw, own, _, _ := rerouteWaveFixture(t, "spread-left")
	cfg := e.svc.Config()
	cfg.Providers[0].SpreadPlays = true
	e.svc.UpdateConfig(cfg)
	quiet, token, hold := newMediaServer(t, 4<<20), payloadToken(t, raw), make(chan struct{})
	quiet.issue(token)
	quiet.gate[token+"|"+probeRangeAt(0)] = hold
	defer close(hold)
	recordFreshestFirst(e, []*mediaServer{quiet})
	reader := pressPlay(t, e, "spread-left", raw)
	holdServer(t, e, f, dialAddr(own), defaultHostConnections)
	ctx, leave := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer leave()
	if _, err := reader.ReadAtContext(ctx, make([]byte, testBlock), 1<<20); err == nil {
		t.Fatal("read from a full server")
	}
	searchEnded(t, f)
	if p, _ := f.payload(); p.URL != own {
		t.Fatalf("moved to %s with nobody waiting", dialAddr(p.URL))
	}
}

// Its own server has a connection before the quieter one passed its test: the
// title plays from there and stays.
func TestSpreadPlayStaysOnceItsServerIsFree(t *testing.T) {
	e, f, raw, own, _, _ := rerouteWaveFixture(t, "spread-freed")
	cfg := e.svc.Config()
	cfg.Providers[0].SpreadPlays = true
	e.svc.UpdateConfig(cfg)
	quiet, token, hold := newMediaServer(t, 4<<20), payloadToken(t, raw), make(chan struct{})
	quiet.issue(token)
	quiet.gate[token+"|"+probeRangeAt(0)] = hold
	defer close(hold)
	recordFreshestFirst(e, []*mediaServer{quiet})
	reader := pressPlay(t, e, "spread-freed", raw)
	held := holdServer(t, e, f, dialAddr(own), defaultHostConnections)
	tested := make(chan bool, 1)
	go func() {
		tested <- waitUntil(time.Second, func() bool { return quiet.requests.Load() > 0 })
		held[0]()
	}()
	readBlock(t, reader, make([]byte, testBlock), 1<<20)
	if !<-tested {
		t.Fatal("the quieter server was never tested")
	}
	searchEnded(t, f)
	if p, _ := f.payload(); p.URL != own || p.OnReplayEdge {
		t.Fatalf("moved to %s although its own server was free first", dialAddr(p.URL))
	}
}

// Every server is full: the play starts on whichever has a connection first,
// and opens none on a server that nobody uses.
func TestSpreadPlayTakesTheFirstFreeServer(t *testing.T) {
	e, f, raw, own, _, _ := rerouteWaveFixture(t, "spread-first")
	cfg := e.svc.Config()
	cfg.Providers[0].SpreadPlays = true
	e.svc.UpdateConfig(cfg)
	token := payloadToken(t, raw)
	var servers []*mediaServer
	for range 4 {
		m := newMediaServer(t, 4<<20)
		m.issue(token)
		servers = append(servers, m)
	}
	unused := servers[3]
	recordFreshestFirst(e, servers)
	reader := pressPlay(t, e, "spread-first", raw)
	holdServer(t, e, f, dialAddr(own), defaultHostConnections)
	var held [3][]func()
	for i := range held {
		held[i] = holdServer(t, e, f, dialAddr(servers[i].URL), defaultHostConnections)
	}
	if !e.mediaGate.full(spreadTotal) {
		t.Fatal("the fixture leaves connections over")
	}
	free := time.AfterFunc(300*time.Millisecond, held[1][0])
	defer free.Stop()
	readBlock(t, reader, make([]byte, testBlock), 1<<20)
	if p, _ := f.payload(); dialAddr(p.URL) != dialAddr(servers[1].URL) {
		t.Fatalf("server = %s, want the one that was free first, %s", dialAddr(p.URL), dialAddr(servers[1].URL))
	}
	for _, i := range []int{0, 2, 3} {
		if servers[i].requests.Load() != 0 {
			t.Errorf("server %d was asked", i)
		}
	}
	if unused.requests.Load() != 0 || e.gate.inUse(dialAddr(unused.URL)) {
		t.Error("opened a connection to a server nobody used")
	}
	searchEnded(t, f)
	// Nothing stays in the other lines, and the connection comes back.
	if !waitUntil(5*time.Second, func() bool {
		e.gate.mu.Lock()
		defer e.gate.mu.Unlock()
		return len(e.gate.waiters) == 0 && e.gate.busy[dialAddr(servers[1].URL)] == defaultHostConnections-1
	}) {
		t.Fatal("the play left a request or a connection behind")
	}
}

// The first server with a free connection does not serve the link: the play
// goes on waiting for the others.
func TestSpreadPlayWaitsOnAfterABrokenServer(t *testing.T) {
	e, f, raw, own, _, _ := rerouteWaveFixture(t, "spread-broken")
	cfg := e.svc.Config()
	cfg.Providers[0].SpreadPlays = true
	e.svc.UpdateConfig(cfg)
	broken, works := newMediaServer(t, 4<<20), newMediaServer(t, 4<<20)
	works.issue(payloadToken(t, raw))
	recordFreshestFirst(e, []*mediaServer{broken, works})
	reader := pressPlay(t, e, "spread-broken", raw)
	holdServer(t, e, f, dialAddr(own), defaultHostConnections)
	first := holdServer(t, e, f, dialAddr(broken.URL), defaultHostConnections)
	second := holdServer(t, e, f, dialAddr(works.URL), defaultHostConnections)
	tested := make(chan bool, 1)
	go func() {
		time.Sleep(100 * time.Millisecond)
		first[0]()
		tested <- waitUntil(5*time.Second, func() bool { return broken.requests.Load() > 0 })
		second[0]()
	}()
	readBlock(t, reader, make([]byte, testBlock), 1<<20)
	if !<-tested {
		t.Fatal("the first free server was never tested")
	}
	if p, _ := f.payload(); dialAddr(p.URL) != dialAddr(works.URL) {
		t.Fatalf("server = %s, want %s", dialAddr(p.URL), dialAddr(works.URL))
	}
}

// A connection that no read comes for goes back.
func TestSpreadPlayReturnsAnUnusedConnection(t *testing.T) {
	_, f, _, _, _, _ := rerouteWaveFixture(t, "spread-unused")
	returned := make(chan struct{})
	f.reserve(&reservedConn{addr: "other:443", release: func() { close(returned) }})
	select {
	case <-returned:
	case <-time.After(edgeProbeBudget + 5*time.Second):
		t.Fatal("the connection was never returned")
	}
}

// The raised limit holds for the servers of the account's provider only, and
// also while its plays may move.
func TestMoreConnections(t *testing.T) {
	e, f, _, _, _, _ := rerouteWaveFixture(t, "more")
	set := func(kind string, more, spread bool) {
		cfg := e.svc.Config()
		cfg.Providers[0].Kind, cfg.Providers[0].MoreConnections, cfg.Providers[0].SpreadPlays = kind, more, spread
		e.svc.UpdateConfig(cfg)
	}
	servers := map[string]string{
		config.DebridTorBox:     "nexus-001.ceur.tb-cdn.st:443",
		config.DebridRealDebrid: "42.download.real-debrid.com:443",
		config.DebridAllDebrid:  "l4m5n6.debrid.it:443",
		"":                      "cdn.example:443",
	}
	for kind, limit := range moreHostConnections {
		if limit > mostHostConnections {
			t.Errorf("%s: %d connections do not fit the pool", kind, limit)
		}
		for _, more := range []bool{false, true} {
			set(kind, more, false)
			p, _ := f.payload()
			p.Kind = kind
			for of, server := range servers {
				want, budget := defaultHostConnections, mediaBudget
				if more && of == kind {
					want, budget = limit, ""
				}
				if got, _ := e.limit.current(server); got != want {
					t.Errorf("%s, more %v: limit of %s = %d, want %d", kind, more, server, got, want)
				}
				if got := e.budget(p, server); got != budget {
					t.Errorf("%s, more %v: budget of %s = %q, want %q", kind, more, server, got, budget)
				}
			}
		}
	}

	// With both options, each server has the raised limit and nothing else counts.
	set(config.DebridTorBox, true, true)
	p, _ := f.payload()
	p.Kind = config.DebridTorBox
	var held []func()
	for _, server := range []string{"nexus-001.ceur.tb-cdn.st:443", "nexus-002.ceur.tb-cdn.st:443"} {
		for i := range moreHostConnections[config.DebridTorBox] {
			host, ok := e.gate.tryAcquire(server)
			shared, free := e.tryMediaSlot(e.budget(p, server))
			if !ok || !free {
				t.Fatalf("connection %d to %s refused below the limit", i+1, server)
			}
			held = append(held, host, shared)
		}
		if _, ok := e.gate.tryAcquire(server); ok {
			t.Error("a connection past the limit was admitted")
		}
	}
	for _, release := range held {
		release()
	}
	// A refusal still lowers it.
	e.limit.reduce(servers[config.DebridTorBox])
	if got, _ := e.limit.current(servers[config.DebridTorBox]); got != 1 {
		t.Errorf("limit after a refusal = %d, want 1", got)
	}
}

type namedPool struct {
	name string
	used *[]string
}

func (p namedPool) RoundTrip(*http.Request) (*http.Response, error) {
	*p.used = append(*p.used, p.name)
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
}

func (p namedPool) CloseIdleConnections() { *p.used = append(*p.used, "close "+p.name) }

func TestHostPools(t *testing.T) {
	var used []string
	pools := hostPools{namedPool{"usual", &used}, namedPool{"more", &used}, func(addr string) int {
		if addr == "raised.example:443" {
			return mostHostConnections
		}
		return 0
	}}
	for _, u := range []string{"https://raised.example/a", "https://other.example/a"} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, u, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := pools.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	pools.CloseIdleConnections()
	if want := []string{"more", "usual", "close usual", "close more"}; !slices.Equal(used, want) {
		t.Fatalf("pools used = %v, want %v", used, want)
	}
}
