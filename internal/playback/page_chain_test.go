package playback

import (
	"fmt"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// The page's preparation over the same chain as the next episode's. The hold
// that tells a visit from browsing is shortened, not left out.
func newPageChain(t *testing.T, ix config.Indexer) *nextEpisodeChain {
	t.Helper()
	c := newNextEpisodeChain(t, 1, ix, false)
	c.h.m.pageHold = time.Millisecond
	for ep := 3; ep <= 12; ep++ {
		key := core.EpisodeKey(1396, 4, ep)
		c.h.catalog.titles[key] = &core.Title{Key: key, Type: core.TypeEpisode, ShowKey: core.ShowKey(1396), ShowTitle: "Boundary Bay",
			Season: 4, Episode: ep, Title: fmt.Sprint("Part ", ep), Runtime: 50 * time.Minute, Released: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)}
	}
	return c
}

func (c *nextEpisodeChain) open(t *testing.T, viewer *core.User, ep int) {
	t.Helper()
	c.h.m.Prewarm(t.Context(), viewer, core.EpisodeKey(1396, 4, ep), c.caps, core.PrewarmOptions{Reason: core.PrewarmDetail, PlayIntent: true})
}

// settled waits for every page preparation to end and returns what they asked.
func (c *nextEpisodeChain) settled(t *testing.T) []string {
	t.Helper()
	for {
		c.h.m.mu.Lock()
		var running chan struct{}
		for _, e := range c.h.m.warm {
			select {
			case <-e.finished:
			default:
				running = e.finished
			}
		}
		c.h.m.mu.Unlock()
		if running == nil {
			return c.take()
		}
		<-running
	}
}

// waits returns when the page's preparation waits to see whether the viewer
// stays, or has ended without waiting.
func (c *nextEpisodeChain) waits(viewer *core.User, ep int) {
	for {
		c.h.m.mu.Lock()
		var entry *warmEntry
		for id, e := range c.h.m.warm {
			if id.userID == viewer.ID && id.key == core.EpisodeKey(1396, 4, ep) {
				entry = e
			}
		}
		waiting := entry != nil && entry.holding
		c.h.m.mu.Unlock()
		if waiting || entry == nil {
			return
		}
		select {
		case <-entry.finished:
			return
		default:
			runtime.Gosched()
		}
	}
}

func (c *nextEpisodeChain) shows(viewer *core.User, ep int) bool {
	info, ok := c.h.m.WarmProbeInfo(viewer, c.caps, core.EpisodeKey(1396, 4, ep))
	return ok && !info.Estimated && len(info.Streams) > 0
}

func TestPagePreparesATitleNobodyLookedFor(t *testing.T) {
	c := newPageChain(t, config.Indexer{})
	c.open(t, owner, 2)
	ready := c.h.m.ObserveDetailProbe(owner, c.caps, c.e2)
	if got := c.settled(t); !slices.Equal(got, []string{"search 2", "nzb e2-0"}) || !c.shows(owner, 2) {
		t.Fatalf("asked %v, measured %v; want one search, one NZB and measured tracks", got, c.shows(owner, 2))
	}
	if ready == nil || !ready(t.Context()) {
		t.Fatal("the open page is not told that its tracks are known")
	}
	// Other viewers and later visits share what the title may cost.
	for _, viewer := range []*core.User{friend, owner} {
		c.forget()
		c.open(t, viewer, 2)
		if got := c.settled(t); len(got) != 0 {
			t.Fatalf("%s asked again: %v", viewer.Username, got)
		}
	}
}

func TestPageUsesKnownReleasesWithoutSearching(t *testing.T) {
	c := newPageChain(t, config.Indexer{})
	c.know(t)
	c.open(t, owner, 2)
	if got := c.settled(t); !slices.Equal(got, []string{"nzb e2-0"}) || !c.shows(owner, 2) {
		t.Fatalf("asked %v, measured %v", got, c.shows(owner, 2))
	}
}

func TestBrowsingPagesAsksNothing(t *testing.T) {
	c := newPageChain(t, config.Indexer{})
	c.h.m.pageHold = 10 * time.Second
	for ep := 2; ep <= 12; ep++ {
		c.open(t, owner, ep)
	}
	if got := c.settled(t); len(got) != 0 {
		t.Fatalf("browsing past eleven titles asked %v", got)
	}
}

func TestOnlyThePageSomebodyStaysOnIsPrepared(t *testing.T) {
	c := newPageChain(t, config.Indexer{})
	c.h.m.pageHold = time.Hour
	for ep := 2; ep <= 4; ep++ {
		c.open(t, owner, ep)
		c.waits(owner, ep)
	}
	c.h.m.pageHold = time.Millisecond
	c.open(t, owner, 5)
	if got := c.settled(t); !slices.Equal(got, []string{"search 5", "nzb e5-0"}) || !c.shows(owner, 5) {
		t.Fatalf("asked %v, last page measured %v", got, c.shows(owner, 5))
	}
}

// A page is left by any other page, also by one that needs no preparation, by
// going back from an episode to its season and by playing something.
func TestLeavingAPageEndsItsWait(t *testing.T) {
	// opened sets how long ago the pages were opened.
	opened := func(c *nextEpisodeChain, ago time.Duration) {
		c.h.m.mu.Lock()
		defer c.h.m.mu.Unlock()
		for _, e := range c.h.m.warm {
			e.started = c.h.m.now().Add(-ago)
		}
	}
	for name, leave := range map[string]func(c *nextEpisodeChain){
		"back to a prepared page": func(c *nextEpisodeChain) { c.open(t, owner, 2) },
		"back to its season": func(c *nextEpisodeChain) {
			opened(c, pageReads)
			c.h.m.OpenPage(owner.ID, c.caps.ClientID, core.SeasonKey(1396, 4))
		},
		"back to its show": func(c *nextEpisodeChain) {
			opened(c, pageReads)
			c.h.m.OpenPage(owner.ID, c.caps.ClientID, core.ShowKey(1396))
		},
		"another show": func(c *nextEpisodeChain) {
			c.h.m.OpenPage(owner.ID, c.caps.ClientID, core.ShowKey(1399))
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newPageChain(t, config.Indexer{})
			c.open(t, owner, 2)
			c.settled(t)
			c.h.m.pageHold = time.Hour
			c.open(t, owner, 3)
			c.waits(owner, 3)
			leave(c)
			if got := c.settled(t); len(got) != 0 {
				t.Fatalf("the page that was left asked %v", got)
			}
		})
	}
	t.Run("its season shown on the page", func(t *testing.T) {
		c := newPageChain(t, config.Indexer{})
		c.h.m.pageHold = time.Hour
		c.open(t, owner, 3)
		c.waits(owner, 3)
		opened(c, -time.Hour)
		c.h.m.OpenPage(owner.ID, c.caps.ClientID, core.SeasonKey(1396, 4))
		if id, _ := c.waiting(3); id.key == 0 {
			t.Fatal("a season read with the page ended its wait")
		}
	})
	t.Run("playing something", func(t *testing.T) {
		c := newPageChain(t, config.Indexer{})
		c.h.m.pageHold = time.Hour
		c.open(t, owner, 3)
		c.waits(owner, 3)
		id, e := c.waiting(3)
		held := func() bool {
			release, ok := c.h.m.pageHeld(t.Context(), id, e, time.Now().Add(-time.Hour))
			if ok {
				release()
			}
			return ok
		}
		if !held() {
			t.Fatal("the viewer stayed")
		}
		c.h.m.mu.Lock()
		c.h.m.pending[owner.ID]++ // a Play that starts on any device
		c.h.m.mu.Unlock()
		if held() {
			t.Fatal("a page may ask beside a playback")
		}
		c.h.m.mu.Lock()
		_, missed := c.h.m.warmMisses[id]
		c.h.m.pending[owner.ID]--
		c.h.m.mu.Unlock()
		if missed {
			t.Fatal("the page counts as one without a source")
		}
	})
	t.Run("waiting for its turn", func(t *testing.T) {
		c := newPageChain(t, config.Indexer{})
		for range cap(c.h.m.pageSlots) {
			c.h.m.pageSlots <- struct{}{} // others are asking
		}
		c.open(t, owner, 3)
		c.waits(owner, 3)
		c.h.m.OpenPage(owner.ID, c.caps.ClientID, core.ShowKey(1399))
		if got := c.settled(t); len(got) != 0 {
			t.Fatalf("the page that was left asked %v", got)
		}
	})
	t.Run("played while waiting for its turn", func(t *testing.T) {
		c := newPageChain(t, config.Indexer{})
		for range cap(c.h.m.pageSlots) {
			c.h.m.pageSlots <- struct{}{} // others keep asking
		}
		c.open(t, owner, 3)
		c.waits(owner, 3)
		_, e := c.waiting(3)
		c.h.m.mu.Lock()
		e.markPlay(t.Context())
		e.markPromoted()
		c.h.m.mu.Unlock()
		c.settled(t) // ends although no slot is free
	})
}

// waiting is the preparation of a page that waits to see whether its viewer
// stays.
func (c *nextEpisodeChain) waiting(ep int) (identity, *warmEntry) {
	c.h.m.mu.Lock()
	defer c.h.m.mu.Unlock()
	for id, e := range c.h.m.warm {
		if id.key == core.EpisodeKey(1396, 4, ep) && e.holding {
			return id, e
		}
	}
	return identity{}, nil
}

// The episode before it and its own page share what a title may cost.
func TestPageAndNextEpisodeShareOneAllowance(t *testing.T) {
	c := newPageChain(t, config.Indexer{})
	next := c.h.m.preparationAllowance(c.e2, core.IndexerPurposeWarmup)
	ctx := core.WithSpeculativeGrabs(core.WithPreparationAllowance(t.Context(), next))
	if _, ok := core.WithPreparationSearch(ctx); !ok || !next.TakeDownload() {
		t.Fatal("the next episode could not use the allowance")
	}
	c.open(t, owner, 2)
	if got := c.settled(t); len(got) != 0 {
		t.Fatalf("the page asked again: %v", got)
	}
}

// Without a daily limit at the indexer the hour still has one: an app that
// reads titles steadily must not search for its whole library.
func TestPagesAnHourAreLimited(t *testing.T) {
	c := newPageChain(t, config.Indexer{UnlimitedDailyLimit: true})
	for i := range maxPagesAnHour {
		if _, ok := c.h.m.pageAllowance(owner.ID, core.MovieKey(int64(i+1))); !ok {
			t.Fatalf("page %d refused", i+1)
		}
	}
	c.open(t, owner, 2)
	if got := c.settled(t); len(got) != 0 {
		t.Fatalf("asked %v beyond the hour's limit", got)
	}
	c.know(t)
	c.forget()
	c.open(t, owner, 2)
	if got := c.settled(t); len(got) != 0 {
		t.Fatalf("known releases asked %v beyond the hour's limit", got)
	}
	c.forget()
	c.open(t, friend, 2)
	if got := c.settled(t); !slices.Equal(got, []string{"nzb e2-0"}) {
		t.Fatalf("another viewer's page asked %v", got)
	}
}

// Pages that may ask an indexer do not hold back other viewers' pages.
func TestSlowPagesLeaveRoomForOthers(t *testing.T) {
	c := newPageChain(t, config.Indexer{})
	c.h.m.mu.Lock()
	for ep := 8; ep <= 9; ep++ {
		c.h.m.warm[identity{userID: int64(900 + ep), clientID: "tv", key: core.EpisodeKey(1396, 4, ep)}] = &warmEntry{
			detailPreparation: true, stayed: true, done: make(chan struct{}), finished: make(chan struct{}), expires: c.h.m.now().Add(time.Hour)}
	}
	c.h.m.mu.Unlock()
	if !c.h.m.Prewarm(t.Context(), owner, c.e2, c.caps, core.PrewarmOptions{Reason: core.PrewarmDetail, PlayIntent: true}) {
		t.Fatal("refused while two other pages search")
	}
}

// A read of the page doesn't wait for tracks that can't come before the viewer
// has stayed.
func TestNobodyWaitsForThePageThatHolds(t *testing.T) {
	c := newPageChain(t, config.Indexer{})
	c.h.m.pageHold = time.Hour
	c.open(t, owner, 2)
	for range 2 { // while it begins to hold, and after that
		if info, ok := c.h.m.WaitWarmProbe(t.Context(), owner, c.caps, c.e2, time.Hour); ok {
			t.Fatalf("tracks of a page that holds: %+v", info)
		}
	}
	if _, e := c.waiting(2); e == nil {
		t.Fatal("the read ended the page's wait")
	}
	c.h.m.OpenPage(owner.ID, c.caps.ClientID, core.ShowKey(1399))
	c.settled(t)
}

// Once a page asks an indexer its title has spent its one search, so it goes on
// when its viewer opens the next page.
func TestPageThatAsksOutlivesTheNextPage(t *testing.T) {
	w := &preparedWorld{indexers: map[string][]string{"one": {"1080p"}}, hold: make(chan struct{})}
	w.start(t, true)
	film, done := w.c.e2, make(chan struct{})
	go func() { defer close(done); w.prepare(t, true) }()
	<-w.held
	w.c.h.m.mu.Lock()
	for _, e := range w.c.h.m.warm {
		e.started = e.started.Add(-time.Hour) // somebody read the page for a while
	}
	w.c.h.m.mu.Unlock()
	w.c.h.m.pageHold = time.Hour
	w.c.h.m.Prewarm(t.Context(), owner, core.EpisodeKey(1396, 4, 1), w.c.caps, core.PrewarmOptions{Reason: core.PrewarmDetail})
	close(w.hold)
	<-done
	if _, _, ok := w.c.h.m.WarmProbeRelease(owner, w.c.caps, film); !ok {
		t.Fatal("the next page took the film's one search away")
	}
	if n := len(w.c.h.m.pageSlots); n != 0 {
		t.Fatalf("%d turns stay taken", n)
	}
}

func TestPageKeepsToItsShareOfTheDay(t *testing.T) {
	c := newPageChain(t, config.Indexer{DailyLimit: 10}) // 15 % is one request
	c.open(t, owner, 2)
	if got := c.settled(t); !slices.Equal(got, []string{"search 2", "nzb e2-0"}) {
		t.Fatalf("first page asked %v", got)
	}
	for ep := 3; ep <= 5; ep++ {
		c.open(t, owner, ep)
		if got := c.settled(t); len(got) != 0 {
			t.Fatalf("page %d asked %v with the share used", ep, got)
		}
	}
}

func TestPagePreparationOffAsksNothing(t *testing.T) {
	c := newPageChain(t, config.Indexer{})
	cfg := c.h.m.config()
	cfg.Cache.DetailWarmup = "off"
	c.h.m.SetConfig(cfg)
	c.open(t, owner, 2)
	if got := c.settled(t); len(got) != 0 {
		t.Fatalf("asked %v with the preparation off", got)
	}
}
