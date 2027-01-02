package usenet

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// Somebody who waits is not sent to a provider whose articles come much later
// than another one's right now, although it has a free connection. Nothing of
// that outlasts the articles, and one bad connection is no slow provider.
func TestAWaitingViewerIsSentWhereArticlesArrive(t *testing.T) {
	const s = time.Second
	for _, tc := range []struct {
		name    string
		first   []time.Duration // how long the first provider has had its articles
		backup  time.Duration   // what the second took for one; 0: none came
		here    time.Duration   // what the first took for another
		metered bool
		prio    core.Priority
		want    string
	}{
		{"nothing is known", nil, s / 5, 0, false, core.PriorityLive, "first"},
		{"it creeps", []time.Duration{8 * s, 8 * s, 8 * s}, s / 5, 0, false, core.PriorityLive, "second"},
		{"it creeps, some were just ordered", []time.Duration{8 * s, s / 10, s / 10, s / 10}, s / 5, 0, false, core.PriorityLive, "second"},
		{"most came in time", []time.Duration{8 * s, s, s, s}, s, 0, false, core.PriorityLive, "first"},
		{"nothing comes from the second", []time.Duration{8 * s, 8 * s}, 0, 0, false, core.PriorityLive, "first"},
		{"one bad connection", []time.Duration{8 * s}, s / 5, s / 5, false, core.PriorityLive, "first"},
		{"the second is paid by the gigabyte", []time.Duration{8 * s, 8 * s}, s / 5, 0, true, core.PriorityLive, "first"},
		{"somebody soon waits for it", []time.Duration{8 * s, 8 * s}, s / 5, 0, false, core.PriorityReadahead, "second"},
		{"nobody waits for it", []time.Duration{8 * s, 8 * s}, s / 5, 0, false, core.PriorityPrefetch, "first"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := New([]config.UsenetProvider{
					{ID: "first", Enabled: true, Host: "first.test", Port: 119, Connections: 10},
					{ID: "second", Enabled: true, Host: "second.test", Port: 119, Connections: 10, Priority: 1, Metered: tc.metered},
				}, Options{MinIdle: -1})
				defer f.Close()
				pools, balanced := f.orderSnapshot()
				first, second := pools[0], pools[1]
				first.bodyMu.Lock()
				for i, age := range tc.first {
					first.bodyFlights[bodyKey{id: string(rune('a' + i))}] = &bodyFlight{started: true, startedAt: time.Now().Add(-age)}
				}
				first.bodyMu.Unlock()
				if tc.backup > 0 {
					f.noteArrived(second, 750_000, tc.backup)
				}
				if tc.here > 0 {
					f.noteArrived(first, 750_000, tc.here)
				}
				order, _ := routePools(context.Background(), routeReq{prio: tc.prio}, nil, pools, balanced)
				if got := order[0].cfg.ID; got != tc.want {
					t.Errorf("asked %s first, want %s", got, tc.want)
				}
				if len(order) != 2 {
					t.Errorf("%d providers left to ask, want 2", len(order))
				}
				first.bodyMu.Lock()
				clear(first.bodyFlights)
				first.bodyMu.Unlock()
				if order, _ := routePools(context.Background(), routeReq{prio: tc.prio}, nil, pools, balanced); order[0] != first {
					t.Error("the first provider is still passed over after its articles are gone")
				}
			})
		})
	}
}

// Second copies for the near read-ahead of a film that runs take nothing from
// what somebody waits for, and none is sent while another title opens.
func TestSecondCopiesOfAFilmGoBehindAWaitingViewer(t *testing.T) {
	h := newLiveHedger()
	film, other := new(int), new(int)
	if !h.admit("a", 2, true, film) || !h.admit("b", 2, true, film) || h.admit("c", 2, true, film) {
		t.Fatal("the near read-ahead has two at a time")
	}
	if !h.admit("d", 2, false, other) || !h.admit("e", 2, false, other) || h.admit("f", 2, false, other) {
		t.Fatal("what somebody waits for has its own two")
	}
	for _, id := range []string{"a", "b"} {
		h.release(id, true)
	}
	for _, id := range []string{"d", "e"} {
		h.release(id, false)
	}
	opening := h.begin(other, true)
	if h.admit("g", 2, true, film) {
		t.Error("a second copy went out while another title opens")
	}
	if !h.admit("h", 2, true, other) {
		t.Error("the title that opens gets none for itself")
	}
	h.release("h", true)
	h.end(opening, true)
	if !h.admit("g", 2, true, film) {
		t.Error("none goes out after the other title has opened")
	}
	h.release("g", true)
	if h.active != 0 || h.late != 0 {
		t.Errorf("%d and %d still counted", h.active, h.late)
	}
}

// The read-ahead's second copy may have gone to a slow provider as well. Who
// then waits for that article gets a copy of their own beside it.
func TestAWaitingViewerGetsACopyBesideTheReadAheads(t *testing.T) {
	h := newLiveHedger()
	film := new(int)
	if !h.admit("a", 2, true, film) || h.admit("a", 2, true, film) {
		t.Fatal("the near read-ahead has one copy of an article")
	}
	if !h.admit("a", 2, false, film) {
		t.Fatal("who waits for the article stands behind the read-ahead's copy")
	}
	if h.admit("a", 2, false, film) {
		t.Error("two copies for one who waits")
	}
	h.release("a", true)
	if h.admit("a", 2, true, film) {
		t.Error("the read-ahead asks again for what somebody already gets a copy of")
	}
	h.release("a", false)
	if h.active != 0 || h.late != 0 || len(h.hedging) != 0 {
		t.Errorf("%d and %d still counted, %d kept", h.active, h.late, len(h.hedging))
	}
}

// While the quick provider has no place free, a second copy waits for one. Sent to
// the slow provider it would be the only copy, and as slow as the first.
func TestASecondCopyDoesNotGoToTheSlowProvider(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := New([]config.UsenetProvider{
			{ID: "first", Enabled: true, Host: "first.test", Port: 119, Connections: 10},
			{ID: "second", Enabled: true, Host: "second.test", Port: 119, Connections: 10, Priority: 1},
		}, Options{MinIdle: -1})
		defer f.Close()
		pools, _ := f.orderSnapshot()
		first, second := pools[0], pools[1]
		target := func() *pool {
			p := f.hedgeTarget("a", first, nil, false, false, false)
			if p != nil { // give back what it reserved
				p.mu.Lock()
				p.limit.hedgeReserved--
				p.limit.activeHedges--
				p.mu.Unlock()
				p.sem.Release(core.PriorityLive)
				p.bodyWG.Done()
			}
			return p
		}
		for range 10 {
			if err := second.sem.Acquire(t.Context(), core.PriorityLive); err != nil {
				t.Fatal(err)
			}
		}
		if got := target(); got != first {
			t.Error("a first provider that is not slow gets the copy when the other one is full")
		}
		first.bodyMu.Lock()
		first.bodyFlights[bodyKey{id: "a"}] = &bodyFlight{started: true, startedAt: time.Now().Add(-8 * time.Second)}
		first.bodyMu.Unlock()
		f.noteArrived(second, 750_000, 200*time.Millisecond)
		if got := target(); got != nil {
			t.Errorf("the copy goes to %s while the quick provider is full", got.cfg.ID)
		}
		for range 10 {
			second.sem.Release(core.PriorityLive)
		}
		if got := target(); got != second {
			t.Error("the copy does not go to the quick provider that has places again")
		}
		first.bodyMu.Lock()
		clear(first.bodyFlights)
		first.bodyMu.Unlock()
	})
}

// A small article comes quickly from any provider. It says nothing about large
// ones that already have more than it was, neither against their provider nor for it.
func TestASmallArticleSaysNothingAboutLargeOnes(t *testing.T) {
	const s = time.Second
	type arrival struct {
		second bool
		size   int64
		took   time.Duration
	}
	small, large := int64(100_000), int64(750_000)
	for _, tc := range []struct {
		name     string
		age      time.Duration // how long the first provider has had its articles
		received int64         // what it has of each
		arrived  []arrival
		want     string
	}{
		{"a healthy one, a small article elsewhere", s, 375_000, []arrival{{true, small, s / 10}}, "first"},
		{"it sent nothing, a small article elsewhere", 2 * s, 0, []arrival{{true, small, s / 10}}, "second"},
		{"it creeps, a large article elsewhere", 8 * s, 130_000, []arrival{{true, large, s / 5}}, "second"},
		{"it creeps and sends a small one", 8 * s, 130_000, []arrival{{false, small, s / 10}, {true, large, s / 5}}, "second"},
		{"it sends a large one as quickly", 8 * s, 130_000, []arrival{{true, large, s / 5}, {false, large, s / 5}}, "first"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := New([]config.UsenetProvider{
					{ID: "first", Enabled: true, Host: "first.test", Port: 119, Connections: 10},
					{ID: "second", Enabled: true, Host: "second.test", Port: 119, Connections: 10, Priority: 1},
				}, Options{MinIdle: -1})
				defer f.Close()
				pools, balanced := f.orderSnapshot()
				first := pools[0]
				first.bodyMu.Lock()
				for _, id := range []string{"a", "b", "c"} {
					b := &bodyFlight{started: true, startedAt: time.Now().Add(-tc.age)}
					b.receive(int(tc.received))
					first.bodyFlights[bodyKey{id: id}] = b
				}
				first.bodyMu.Unlock()
				for _, a := range tc.arrived {
					from := first
					if a.second {
						from = pools[1]
					}
					f.noteArrived(from, a.size, a.took)
				}
				if order, _ := routePools(context.Background(), routeReq{prio: core.PriorityLive}, nil, pools, balanced); order[0].cfg.ID != tc.want {
					t.Errorf("asked %s first, want %s", order[0].cfg.ID, tc.want)
				}
				first.bodyMu.Lock()
				clear(first.bodyFlights)
				first.bodyMu.Unlock()
			})
		})
	}
}
