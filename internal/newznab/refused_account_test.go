package newznab

import (
	"context"
	"database/sql"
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

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/store"
)

// refusingSite answers every request that needs a key with an error document
// while refuse is set. Like many indexers it tells its capabilities to anyone.
type refusingSite struct {
	srv           *httptest.Server
	refuse        atomic.Pointer[string]
	refuseOnly    map[string]bool // the functions it refuses, nil for all
	functions     sync.Map        // how often each was asked, *atomic.Int32
	asked, grabs  atomic.Int32
	hold, arrived chan struct{}
}

func newRefusingSite(t *testing.T) *refusingSite {
	s := &refusingSite{}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("t") == "caps" {
			fmt.Fprint(w, `<caps><searching><search available="yes"/><movie-search available="yes" supportedParams="q,imdbid"/></searching></caps>`)
			return
		}
		s.asked.Add(1)
		n, _ := s.functions.LoadOrStore(q.Get("t"), new(atomic.Int32))
		n.(*atomic.Int32).Add(1)
		if s.arrived != nil {
			s.arrived <- struct{}{}
			<-s.hold
		}
		if doc := s.refuse.Load(); doc != nil && (s.refuseOnly == nil || s.refuseOnly[q.Get("t")]) {
			fmt.Fprint(w, *doc)
			return
		}
		if q.Get("t") == "get" {
			s.grabs.Add(1)
			fmt.Fprint(w, testNZB)
			return
		}
		fmt.Fprint(w, `<rss xmlns:newznab="http://www.newznab.com/DTD/2010/feeds/attributes/"><channel></channel></rss>`)
	}))
	t.Cleanup(s.srv.Close)
	return s
}

const testNZB = `<?xml version="1.0"?><nzb xmlns="http://www.newzbin.com/DTD/2003/nzb"><file poster="p" date="1" subject="&quot;a.mkv&quot; (1/1)"><groups><group>a.b.c</group></groups><segments><segment bytes="100" number="1">x@y</segment></segments></file></nzb>`

func (s *refusingSite) refuseWith(code int, words string) {
	doc := fmt.Sprintf(`<?xml version="1.0"?><error code="%d" description="%s"/>`, code, words)
	s.refuse.Store(&doc)
}

func (s *refusingSite) indexer(id string) config.Indexer {
	return config.Indexer{ID: id, Name: "Site " + id, URL: s.srv.URL, APIKey: "0123456789abcdef", Enabled: true}
}

type refusedRig struct {
	t     *testing.T
	db    *sql.DB
	clock atomic.Int64
	film  atomic.Int32
	opts  Options
}

func newRefusedRig(t *testing.T) *refusedRig {
	r := &refusedRig{t: t, db: store.OpenTest(t)}
	r.clock.Store(time.Now().UnixNano())
	r.opts = Options{Now: func() time.Time { return time.Unix(0, r.clock.Load()) }}
	return r
}

func (r *refusedRig) pass(d time.Duration) { r.clock.Add(int64(d)) }

func (r *refusedRig) manager(cfgs ...config.Indexer) *Manager {
	m := NewManager(r.db, cfgs, r.opts)
	r.t.Cleanup(m.Close)
	return m
}

func refusedPlay(t *testing.T) context.Context {
	return core.WithExplicitPlay(core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback))
}

// search looks for another film each time, so that no stored answer serves.
func (r *refusedRig) search(ctx context.Context, m *Manager) error {
	i := r.film.Add(1)
	_, err := m.Search(ctx, core.SearchRequest{Type: core.TypeMovie, IDs: core.IDs{IMDB: fmt.Sprintf("tt%07d", i)}, Title: fmt.Sprintf("Film %d", i), Year: 1999})
	return err
}

func (r *refusedRig) fetch(ctx context.Context, m *Manager, s *refusingSite, id string) error {
	i := r.film.Add(1)
	_, err := m.FetchNZB(ctx, core.Release{ID: fmt.Sprint(i), IndexerID: id, Protocol: core.ProtocolUsenet, Name: fmt.Sprint(i), GUID: fmt.Sprint(i), NZBURL: fmt.Sprintf("%s/api?t=get&id=%d", s.srv.URL, i)})
	return err
}

func (s *refusingSite) wantAsked(t *testing.T, want int32, what string) {
	t.Helper()
	if got := s.asked.Swap(0); got != want {
		t.Errorf("%s: asked %d times, want %d", what, got, want)
	}
}

func TestRefusedAccountIsLeftAlone(t *testing.T) {
	for _, code := range []int{100, 101, 102} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			r, bad, good := newRefusedRig(t), newRefusingSite(t), newRefusingSite(t)
			bad.refuseWith(code, "no")
			m := r.manager(bad.indexer("a"), good.indexer("b"))
			play := refusedPlay(t)
			for range 10 {
				_ = r.search(play, m)
			}
			first := int32(1)
			if code == 102 {
				first = 2 // it may speak of one kind of search only
			}
			bad.wantAsked(t, first, "ten Plays")
			if n := good.asked.Load(); n < 10 {
				t.Errorf("the other indexer was asked %d times for ten Plays", n)
			}
			for range 5 {
				if err := r.fetch(play, m, bad, "a"); !errors.Is(err, core.ErrSourceAuth) {
					t.Errorf("NZB from the refusing indexer: %v", err)
				}
				if err := r.fetch(play, m, good, "b"); err != nil {
					t.Errorf("NZB from the other indexer: %v", err)
				}
			}
			for _, ctx := range []context.Context{
				core.WithUnattendedSearch(core.WithIndexerPurpose(t.Context(), core.IndexerPurposeAvailability)),
				core.WithIndexerPurpose(core.WithKeptBackground(t.Context()), "keep"),
			} {
				_ = r.search(ctx, m)
			}
			if _, err := m.Recent(core.WithIndexerPurpose(t.Context(), core.IndexerPurposeFeed), "a", 0, 100); !errors.Is(err, core.ErrSourceAuth) {
				t.Errorf("feed: %v", err)
			}
			bad.wantAsked(t, 0, "downloads, background and feed during the rest")
			if h := m.clients[0].Health(t.Context()); h != "auth_failed" {
				t.Errorf("health is %q", h)
			}
		})
	}
}

func TestRefusedAccountGetsOneProbeAfterAGrowingPause(t *testing.T) {
	r, s := newRefusedRig(t), newRefusingSite(t)
	s.refuseWith(101, "suspended")
	m := r.manager(s.indexer("a"))
	other := r.manager(s.indexer("a")) // another node on the same database
	_ = r.search(refusedPlay(t), m)
	s.wantAsked(t, 1, "the first Play")
	waitUsageWrites(t, m.clients[0])
	// The other node finds out once by itself, and then joins this rest.
	_ = r.search(refusedPlay(t), other)
	s.wantAsked(t, 1, "the first Play on the other node")

	burst := func(what string) {
		var wg sync.WaitGroup
		s.arrived, s.hold = make(chan struct{}, 64), make(chan struct{})
		for i := range 12 {
			wg.Go(func() { _ = r.search(refusedPlay(t), []*Manager{m, other}[i%2]) })
		}
		select {
		case <-s.arrived:
		case <-time.After(20 * time.Second):
			t.Fatalf("%s: nobody asked", what)
		}
		time.AfterFunc(50*time.Millisecond, func() { close(s.hold) })
		wg.Wait()
		s.wantAsked(t, 1, what)
		waitUsageWrites(t, m.clients[0])
		waitUsageWrites(t, other.clients[0])
	}
	for i, pause := range []time.Duration{5 * time.Minute, 10 * time.Minute, 20 * time.Minute} {
		r.pass(pause - time.Second)
		_ = r.search(refusedPlay(t), m)
		_ = r.search(refusedPlay(t), other)
		s.wantAsked(t, 0, fmt.Sprintf("just before the end of pause %d", i+1))
		r.pass(2 * time.Second)
		// Keep is never the probe: nobody waits for what it would find.
		_ = r.search(core.WithIndexerPurpose(core.WithKeptBackground(t.Context()), "keep"), m)
		s.wantAsked(t, 0, "Keep after the pause")
		burst(fmt.Sprintf("twelve Plays on two nodes after pause %d", i+1))
	}
	s.arrived = nil
	if p := refusedPause(50); p != refusedPauseMax {
		t.Errorf("the pause grows to %v", p)
	}
	s.refuse.Store(nil)
	r.pass(41 * time.Minute)
	if err := r.search(refusedPlay(t), m); err != nil {
		t.Error(err)
	}
	s.asked.Store(0)
	waitUsageWrites(t, m.clients[0])
	r.pass(2 * time.Minute)
	for _, node := range []*Manager{m, other} {
		_ = r.search(refusedPlay(t), node)
		if s.asked.Swap(0) == 0 {
			t.Error("an accepted account still rests")
		}
	}
}

func TestRefusedAccountRestEndsWithTheOwnersChange(t *testing.T) {
	r, s := newRefusedRig(t), newRefusingSite(t)
	s.refuseWith(100, "wrong key")
	cfg := s.indexer("a")
	m := r.manager(cfg)
	refused := func() {
		t.Helper()
		_ = r.search(refusedPlay(t), m)
		s.wantAsked(t, 1, "a refused account")
		_ = r.search(refusedPlay(t), m)
		s.wantAsked(t, 0, "a resting account")
	}
	refused()
	cfg.APIKey = "fedcba9876543210"
	m.Reload([]config.Indexer{cfg})
	refused()
	cfg.URL = strings.Replace(cfg.URL, "127.0.0.1", "localhost", 1)
	m.Reload([]config.Indexer{cfg})
	refused()
	cfg.Enabled = false
	m.Reload([]config.Indexer{cfg})
	cfg.Enabled = true
	m.Reload([]config.Indexer{cfg})
	refused()

	// The rest survives a restart, and a key changed meanwhile ends it.
	m.Close()
	m = r.manager(cfg)
	_ = r.search(refusedPlay(t), m)
	s.wantAsked(t, 0, "after a restart")
	m.Close()
	cfg.APIKey = "00000000aaaaaaaa"
	m = r.manager(cfg)
	refused()
}

func TestOwnersTestAlwaysAsksARefusingIndexer(t *testing.T) {
	r, s := newRefusedRig(t), newRefusingSite(t)
	s.refuseWith(102, "not verified")
	cfg := s.indexer("a")
	m := r.manager(cfg)
	_ = r.search(refusedPlay(t), m)
	s.asked.Store(0)
	for range 3 {
		if err := m.TestIndexer(t.Context(), cfg, config.ClientIdentity{}); err == nil {
			t.Error("Test passed at a refusing indexer")
		}
	}
	s.wantAsked(t, 3, "three Tests")
	if times := m.clients[0].refused.rests[wholeAccount].times; times != 1 {
		t.Errorf("Test counted as a refusal: %d", times)
	}
	s.refuse.Store(nil)
	if err := m.TestIndexer(t.Context(), cfg, config.ClientIdentity{}); err != nil {
		t.Fatal(err)
	}
	s.asked.Store(0)
	if err := r.search(refusedPlay(t), m); err != nil || s.asked.Load() == 0 {
		t.Errorf("the rest outlived a passed Test: asked %d, %v", s.asked.Load(), err)
	}
}

// A refusal of one file, or an answer that says nothing of the account, is
// no reason to leave the indexer alone.
func TestOtherRefusalsDoNotRestTheAccount(t *testing.T) {
	r, s := newRefusedRig(t), newRefusingSite(t)
	m := r.manager(s.indexer("a"))
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) }))
	defer elsewhere.Close()
	if err := r.fetch(refusedPlay(t), m, &refusingSite{srv: elsewhere}, "a"); err == nil {
		t.Error("a 401 delivered an NZB")
	}
	s.refuseWith(300, "no such item")
	_ = r.fetch(refusedPlay(t), m, s, "a")
	s.refuse.Store(nil)
	s.asked.Store(0)
	if err := r.search(refusedPlay(t), m); err != nil || s.asked.Load() == 0 {
		t.Errorf("asked %d times, %v", s.asked.Load(), err)
	}
}

func TestOwnerHearsWhatARefusingIndexerSaid(t *testing.T) {
	r, s := newRefusedRig(t), newRefusingSite(t)
	bus, rec := events.NewTestBus(t)
	r.opts.Events = bus
	host := strings.TrimPrefix(s.srv.URL, "http://")
	s.refuseWith(101, "Account of me@example.org suspended, key 0123456789ABCDEF, see https://site.example/help or "+host)
	cfg := s.indexer("a")
	m := r.manager(cfg)
	_ = r.search(refusedPlay(t), m)
	var p events.IndexerAccountRefusedPayload
	if err := json.Unmarshal(rec.WaitFor(t, events.EventIndexerAccountRefused, 5*time.Second).Payload, &p); err != nil {
		t.Fatal(err)
	}
	if want := "Account of [e-mail] suspended, key [key], see [link] or [address]"; p.Message != want {
		t.Errorf("words %q, want %q", p.Message, want)
	}
	if p.Code != 101 || p.IndexerName != "Site a" || p.Since.IsZero() {
		t.Errorf("payload %+v", p)
	}
	if n := len(rec.OfType(events.EventIndexerServiceOutage)); n != 0 {
		t.Errorf("%d outages published for a refusal", n)
	}
	cfg.APIKey = "fedcba9876543210"
	m.Reload([]config.Indexer{cfg})
	rec.WaitFor(t, events.EventIndexerAccountAccepted, 5*time.Second)
}

func (s *refusingSite) count(function string) int32 {
	n, ok := s.functions.Load(function)
	if !ok {
		return 0
	}
	return n.(*atomic.Int32).Swap(0)
}

// An account may lack one kind of search. The other kind still finds the film.
func TestRefusedKindOfSearchLeavesTheOthers(t *testing.T) {
	r, s := newRefusedRig(t), newRefusingSite(t)
	bus, rec := events.NewTestBus(t)
	r.opts.Events = bus
	s.refuseWith(102, "insufficient privileges")
	s.refuseOnly = map[string]bool{"movie": true}
	m := r.manager(s.indexer("a"))
	for i := range 5 {
		_ = r.search(refusedPlay(t), m)
		if n := s.count("search"); n == 0 {
			t.Fatalf("Play %d: the plain search wasn't asked", i)
		}
		want := int32(0)
		if i == 0 {
			want = 1
		}
		if n := s.count("movie"); n != want {
			t.Errorf("Play %d: the refused search was asked %d times, want %d", i, n, want)
		}
	}
	if err := r.fetch(refusedPlay(t), m, s, "a"); err != nil {
		t.Errorf("a download: %v", err)
	}
	if n := len(rec.OfType(events.EventIndexerAccountRefused)); n != 0 {
		t.Errorf("the owner heard %d times of an indexer that finds and delivers", n)
	}
}

// An account that may search and not download rests for downloads, longer each
// time, however many searches it answers between.
func TestRefusedDownloadsRestAlone(t *testing.T) {
	for _, searchedBefore := range []bool{true, false} {
		t.Run(fmt.Sprint("searched before ", searchedBefore), func(t *testing.T) {
			r, s := newRefusedRig(t), newRefusingSite(t)
			s.refuseWith(101, "suspended")
			s.refuseOnly = map[string]bool{"get": true}
			m := r.manager(s.indexer("a"))
			if searchedBefore {
				_ = r.search(refusedPlay(t), m)
			}
			_ = r.fetch(refusedPlay(t), m, s, "a")
			if s.count("get") != 1 {
				t.Fatal("the first download wasn't asked")
			}
			for i, pause := range []time.Duration{5 * time.Minute, 10 * time.Minute, 20 * time.Minute} {
				if i > 0 || searchedBefore {
					s.asked.Store(0)
					if err := r.search(refusedPlay(t), m); err != nil || s.asked.Load() == 0 {
						t.Errorf("pause %d: the searches rest too: %v", i+1, err)
					}
				}
				r.pass(pause - time.Second)
				_ = r.fetch(refusedPlay(t), m, s, "a")
				if n := s.count("get"); n != 0 {
					t.Errorf("pause %d: asked %d times before its end", i+1, n)
				}
				r.pass(2 * time.Second)
				for range 3 {
					if !searchedBefore && i == 0 {
						_ = r.search(refusedPlay(t), m)
					}
					_ = r.fetch(refusedPlay(t), m, s, "a")
				}
				if n := s.count("get"); n != 1 {
					t.Errorf("after pause %d: asked %d times, want 1", i+1, n)
				}
			}
			waitUsageWrites(t, m.clients[0])
			restarted := r.manager(s.indexer("a"))
			s.asked.Store(0)
			_ = r.fetch(refusedPlay(t), restarted, s, "a")
			s.wantAsked(t, 0, "a download after a restart")
			if err := r.search(refusedPlay(t), restarted); err != nil || s.asked.Load() == 0 {
				t.Errorf("a search after a restart: %v", err)
			}
		})
	}
}

// A database that doesn't answer holds up no search of a healthy indexer.
func TestSilentDatabaseHoldsUpNoSearch(t *testing.T) {
	r, s := newRefusedRig(t), newRefusingSite(t)
	m := r.manager(s.indexer("a"))
	c := m.clients[0]
	c.refused.mu.Lock()
	c.refused.loadedAt = time.Time{}
	c.refused.mu.Unlock()
	silent, looks := c.db, 0
	defer func() { c.db = silent }()
	if err := silent.Close(); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		before := c.refused.loadedAt
		if err := c.accountRest(refusedPlay(t), true); err != nil {
			t.Fatal(err)
		}
		if c.refused.loadedAt != before {
			looks++
		}
	}
	if looks != 1 {
		t.Errorf("five searches looked %d times", looks)
	}
	r.pass(2 * refusedReread)
	_ = c.accountRest(refusedPlay(t), true)
	if !c.refused.loadedAt.Equal(c.now()) {
		t.Error("the database isn't asked again")
	}
}
