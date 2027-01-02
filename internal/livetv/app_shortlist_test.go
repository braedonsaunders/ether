package livetv

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

type countedOffers struct {
	memoryOffers
	lists int // shortlists written
}

func (o *countedOffers) SaveLiveOffer(ctx context.Context, app string, viewer int64, body []byte) error {
	if strings.HasSuffix(app, ".shortlist") {
		o.mu.Lock()
		o.lists++
		o.mu.Unlock()
	}
	return o.memoryOffers.SaveLiveOffer(ctx, app, viewer, body)
}

func (o *countedOffers) written() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.lists
}

func settleAvailability(t *testing.T, s *Service, ctx context.Context, u *core.User) {
	t.Helper()
	if err := s.WaitForAppAvailability(ctx, u); err != nil {
		t.Fatal(err)
	}
	for idle := s.AppAvailabilityIdle(); idle != nil; idle = s.AppAvailabilityIdle() {
		<-idle
	}
}

// The first Home after a start has its Live TV rows, before the check that works them
// out anew. It shows nothing that the viewer may not see now, and it stays pending.
func TestTheFirstHomeAfterAStartHasItsChannels(t *testing.T) {
	now := time.Date(2026, 2, 19, 12, 0, 0, 0, time.UTC)
	var passed atomic.Int64
	clock := func() time.Time { return now.Add(time.Duration(passed.Load())) }
	db, err := store.OpenMemory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	offers := &countedOffers{memoryOffers: memoryOffers{rows: map[string][]byte{}}}
	start := func() *Service {
		return testService(t, Options{DB: db, Offers: offers, Now: clock})
	}
	ctx := core.WithLiveApp(t.Context(), "plex")
	s := start()
	owner, viewer := &core.User{ID: 7, IsOwner: true}, &core.User{ID: 8}
	for _, id := range []string{"news", "sport"} {
		c, err := s.SaveChannel(ctx, Channel{ID: id, Name: id, Group: id, Number: "1", Kind: "iptv", Enabled: true, GuideID: id + "-guide", GuideSourceID: "guide", StreamURL: "https://example.invalid/" + id})
		if err != nil {
			t.Fatal(err)
		}
		insertRatedCatchUpProgramme(t, s, c, "Now on "+id, "PG", now.Add(-time.Hour), 2*time.Hour)
		insertRatedCatchUpProgramme(t, s, c, "Later on "+id, "PG", now.Add(time.Hour), 2*time.Hour)
		for _, u := range []*core.User{owner, viewer} {
			if _, err := db.ExecContext(ctx, `INSERT INTO stats_plays(id,user_id,rating_key,username,title,platform,device,decision,started,updated,channel_id,watched_ms)
				VALUES(?,?,1,'','','','','',?,0,?,60000)`, id+string(rune('0'+u.ID)), u.ID, now.Unix(), id); err != nil {
				t.Fatal(err)
			}
		}
	}
	look := func(s *Service, u *core.User) (onNow, forYou []string, pending bool) {
		t.Helper()
		page := core.WithHomeWorkPending(reqmemo.With(ctx), func() { pending = true })
		channels, _, err := s.HomeOnNow(page, u, clock(), clock().Add(time.Hour), homeChannelLimit)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := s.HomeLiveRows(page, u, clock(), clock().Add(time.Hour), homeChannelLimit, core.LiveHomeForYou)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range channels {
			onNow = append(onNow, c.ID)
		}
		for _, c := range rows[core.LiveHomeForYou].Channels {
			forYou = append(forYou, c.ID)
		}
		slices.Sort(onNow)
		slices.Sort(forYou)
		return onNow, forYou, pending
	}
	expect := func(what string, s *Service, u *core.User, onNow, forYou []string, pending bool) {
		t.Helper()
		if a, b, p := look(s, u); !slices.Equal(a, onNow) || !slices.Equal(b, forYou) || p != pending {
			t.Errorf("%s, viewer %d: on now %v, for you %v, pending %t; want %v, %v, %t", what, u.ID, a, b, p, onNow, forYou, pending)
		}
	}
	both, news := []string{"news", "sport"}, []string{"news"}
	for _, u := range []*core.User{owner, viewer} {
		settleAvailability(t, s, ctx, u)
		expect("before the restart", s, u, both, both, false)
	}
	if err := s.SavePolicy(ctx, Policy{UserID: viewer.ID, Restricted: true, Channels: []string{"news"}}); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s = start()
	hold := make(chan struct{})
	release := sync.OnceFunc(func() { close(hold) })
	defer release()
	holdAppAvailability(s, hold)
	expect("after the restart", s, owner, both, both, true)
	expect("one channel taken away meanwhile", s, viewer, news, news, true)
	if _, err := db.ExecContext(ctx, `UPDATE viewer_policy_epoch SET generation=generation+1 WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	expect("a title has changed since", s, owner, both, both, true)
	passed.Store(int64(90 * time.Minute))
	expect("other programmes are on", s, owner, both, both, true)
	release()
	for _, u := range []*core.User{owner, viewer} {
		settleAvailability(t, s, ctx, u)
	}
	expect("worked out anew", s, owner, both, both, false)
	expect("worked out anew", s, viewer, news, news, false)
}

// A list is written once per start and then every five minutes at most, however often it
// is worked out. A check that failed or met a cold guide writes none.
func TestTheShortlistIsSeldomWritten(t *testing.T) {
	offers := &countedOffers{memoryOffers: memoryOffers{rows: map[string][]byte{}}}
	s := testService(t, Options{Offers: offers})
	saveAccessChannels(t, s, "a")
	if err := s.refreshVirtualGuide(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx := core.WithLiveApp(t.Context(), "plex")
	u := &core.User{ID: 7}
	for range 4 {
		settleAvailability(t, s, ctx, u)
		s.ExpireAppAvailability()
		if _, err := s.o.DB.ExecContext(ctx, `UPDATE viewer_policy_epoch SET generation=generation+1 WHERE id=1`); err != nil {
			t.Fatal(err)
		}
	}
	if n := offers.written(); n != 1 {
		t.Errorf("written %d times, want once", n)
	}
	c := &s.appAvailability
	c.mu.Lock()
	c.entries[availabilityAudience(ctx, u)].keptAt = time.Now().Add(-shortlistKeptEvery)
	c.mu.Unlock()
	settleAvailability(t, s, ctx, u)
	if n := offers.written(); n != 2 {
		t.Errorf("written %d times after a while, want twice", n)
	}
}

// Own channels are ready some seconds after a start. The first check leaves them out, the
// list from before the start still names them, and it isn't replaced by the shorter one.
func TestAColdGuideDoesNotShortenTheKeptList(t *testing.T) {
	db, err := store.OpenMemory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ctx := core.WithLiveApp(t.Context(), "plex")
	u := &core.User{ID: 7}
	own := testChannel()
	own.Epoch = time.Now().Add(-time.Hour)
	own.Items = []Item{{Key: core.MovieKey(1), Title: "First", DurationMS: 12000}}
	raw, err := json.Marshal(own)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO livetv_channels(id,data) VALUES(?,?)`, own.ID, string(raw)); err != nil {
		t.Fatal(err)
	}
	offers := &countedOffers{memoryOffers: memoryOffers{rows: map[string][]byte{}}}
	kept := `{"home":["` + own.ID + `"]}`
	if err := offers.SaveLiveOffer(ctx, shortlistName("plex"), u.ID, []byte(kept)); err != nil {
		t.Fatal(err)
	}
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	s, err := New(Options{DB: db, Offers: offers, Catalog: ratedStartupCatalog{&startupCatalog{gate: gate}}, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	defer release()
	settleAvailability(t, s, ctx, u)
	value := s.appAvailabilityFor(ctx, u)
	if value.homeReady || !slices.Equal(value.homeIDs, []string{own.ID}) {
		t.Errorf("while the channel gets ready: ready %t, %v", value.homeReady, value.homeIDs)
	}
	// Nor does a viewer who has no list yet get an incomplete one.
	settleAvailability(t, s, ctx, &core.User{ID: 8})
	if n := offers.written(); n != 1 {
		t.Errorf("an incomplete list was written")
	}
	release()
	for s.appAvailability.guidesWarmed.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	settleAvailability(t, s, ctx, u)
	if value := s.appAvailabilityFor(ctx, u); !value.homeReady || !slices.Equal(value.homeIDs, []string{own.ID}) {
		t.Errorf("once it is ready: ready %t, %v", value.homeReady, value.homeIDs)
	}
}
