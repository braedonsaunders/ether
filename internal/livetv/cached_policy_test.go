package livetv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/mediacheck"
	"github.com/braedonsaunders/ether/internal/store"
)

type policyCatalog struct {
	core.Catalog
	calls  int
	titles map[core.RatingKey]*core.Title
}

func (c *policyCatalog) Get(_ context.Context, key core.RatingKey) (*core.Title, error) {
	c.calls++
	t := c.titles[key]
	if t == nil {
		return nil, core.ErrNotFound
	}
	return t, nil
}

func TestHiddenChannelPieceSkipsPolicyRead(t *testing.T) {
	clock := func() time.Time { return time.Unix(100, 0) }
	s := testService(t, Options{Now: clock})
	c := testChannel()
	c.HiddenApps = []string{"xtream"}
	if _, err := s.SaveChannel(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	keeper := mediacheck.Keeper{Down: func() bool { return false }, Now: clock}
	keeper.Serve(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		before := s.policyReads.Load()
		err := s.AllowedChannelCached(core.WithLiveApp(r.Context(), "xtream"), &core.User{ID: 2}, c.ID, nil)
		if !errors.Is(err, core.ErrNotFound) || s.policyReads.Load() != before {
			t.Fatalf("hidden channel reached viewer policy: %v", err)
		}
		w.WriteHeader(404)
	}), httptest.NewRecorder(), httptest.NewRequest("GET", "/piece", nil), new(mediacheck.Play), "grant", false)
}

func TestCachedChannelPolicyIsScopedAndLocal(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(100, 0)
	episode := core.EpisodeKey(7, 1, 1)
	show := core.ShowKey(7)
	titles := map[core.RatingKey]*core.Title{episode: {Key: episode, Type: core.TypeEpisode, ShowKey: show, ContentRating: "PG"}, show: {Key: show, Type: core.TypeShow, ContentRating: "PG"}}
	network := &policyCatalog{titles: titles}
	cacheCalls := 0
	cached := func(_ context.Context, k core.RatingKey) (*core.Title, error) {
		cacheCalls++
		if titles[k] == nil {
			return nil, core.ErrNotFound
		}
		return titles[k], nil
	}
	service := testService(t, Options{Catalog: network, Now: func() time.Time { return now }})
	for i := 0; i < 100; i++ {
		c := testChannel()
		c.ID = fmt.Sprintf("channel-%03d", i)
		c.Items = []Item{{Key: episode, Title: "Episode", DurationMS: 60000, Rating: "PG"}}
		if _, err := service.SaveChannel(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	// Lineups never wait for schedules; a rated viewer sees a virtual channel
	// once its schedule shows what is airing.
	if err := service.refreshVirtualGuide(ctx); err != nil {
		t.Fatal(err)
	}
	viewer := &core.User{ID: 7, MaxContentRating: "PG", AllowedLibraries: []core.LibraryID{2}}
	channels, err := service.AllowedChannels(ctx, viewer)
	if err != nil || len(channels) != 100 {
		t.Fatalf("legacy allowed %d %v", len(channels), err)
	}
	network.calls = 0
	for i := 0; i < 10; i++ {
		if err := service.AllowedChannelCached(ctx, viewer, "channel-000", cached); err != nil {
			t.Fatal(err)
		}
	}
	if network.calls != 0 || cacheCalls != 20 {
		t.Fatalf("network=%d cached=%d, want 0 and 20", network.calls, cacheCalls)
	}
	titles[show].ContentRating = "R"
	if err := service.AllowedChannelCached(ctx, viewer, "channel-000", cached); err == nil {
		t.Fatal("restricted inherited show allowed")
	}
	titles[show].ContentRating = "PG"
	delete(titles, show)
	if err := service.AllowedChannelCached(ctx, viewer, "channel-000", cached); err == nil {
		t.Fatal("missing parent allowed")
	}
	titles[show] = &core.Title{Key: show, Type: core.TypeShow, ContentRating: "PG"}
	if err := service.SavePolicy(ctx, Policy{UserID: viewer.ID, Disabled: true}); err != nil {
		t.Fatal(err)
	}
	if err := service.AllowedChannelCached(ctx, viewer, "channel-000", cached); err == nil {
		t.Fatal("revoked live policy allowed")
	}
	if network.calls != 0 {
		t.Fatalf("remote metadata calls: %d", network.calls)
	}
}

// A channel is closed to a viewer while a title is on that the library rules hide from
// them, or an episode of such a show.
func TestChannelAsksForTheRulesOfItsTitle(t *testing.T) {
	ctx := t.Context()
	episode, show := core.EpisodeKey(7, 1, 1), core.ShowKey(7)
	titles := map[core.RatingKey]*core.Title{episode: {Key: episode, Type: core.TypeEpisode, ShowKey: show}, show: {Key: show, Type: core.TypeShow}}
	cached := func(_ context.Context, k core.RatingKey) (*core.Title, error) {
		if titles[k] == nil {
			return nil, core.ErrNotFound
		}
		return titles[k], nil
	}
	var hidden core.RatingKey
	service := testService(t, Options{Catalog: &policyCatalog{titles: titles}, Now: func() time.Time { return time.Unix(100, 0) },
		Allowed: func(_ context.Context, _ *core.User, title *core.Title) bool { return title.Key != hidden }})
	channel := testChannel()
	channel.Items = []Item{{Key: episode, Title: "Episode", DurationMS: 60000}}
	if _, err := service.SaveChannel(ctx, channel); err != nil {
		t.Fatal(err)
	}
	if err := service.refreshVirtualGuide(ctx); err != nil {
		t.Fatal(err)
	}
	for _, hidden = range []core.RatingKey{0, episode, show} {
		if err := service.AllowedChannelCached(ctx, &core.User{ID: 7}, channel.ID, cached); (err == nil) != (hidden == 0) {
			t.Errorf("%d is hidden: %v", hidden, err)
		}
	}
}

// The guide worker may take its turn at any moment while somebody reads the lineup and
// has said so. It takes away the guides that nobody asked for, and those are never the ones being read:
// a viewer with an age limit had one channel of a hundred then.
func TestTheGuideWorkerLeavesTheLineupBeingRead(t *testing.T) {
	ctx, now := t.Context(), time.Unix(100, 0)
	movie := core.MovieKey(1)
	titles := map[core.RatingKey]*core.Title{movie: {Key: movie, Type: core.TypeMovie, ContentRating: "PG"}}
	var service *Service
	var reading, working atomic.Bool
	service = testService(t, Options{Catalog: &policyCatalog{titles: titles}, Now: func() time.Time {
		if reading.Load() && working.CompareAndSwap(false, true) {
			defer working.Store(false)
			// Not where the clock is read under a lock, or inside a build.
			if !service.mu.TryLock() {
				return now
			}
			service.mu.Unlock()
			if !service.virtualGuide.mu.TryLock() {
				return now
			}
			asked := len(service.virtualGuide.channelDemand) > 0
			service.virtualGuide.mu.Unlock()
			if asked && service.virtualGuide.build.gate.TryAcquire(1) {
				service.virtualGuide.build.release()
				if err := service.refreshDemandedVirtualGuide(ctx); err != nil && ctx.Err() == nil {
					t.Error(err)
				}
			}
		}
		return now
	}})
	for i := range 5 {
		c := testChannel()
		c.Items = c.Items[:1]
		c.ID, c.Number = fmt.Sprint("own-", i), fmt.Sprint(i+1)
		if _, err := service.SaveChannel(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	viewer := &core.User{ID: 7, MaxContentRating: "PG", AllowedLibraries: []core.LibraryID{1}}
	for _, read := range []func() (int, error){
		func() (int, error) { cs, err := service.AllowedChannels(ctx, viewer); return len(cs), err },
		func() (int, error) {
			window, err := service.GuideWindowForChannels(ctx, viewer, now, now.Add(time.Hour), []string{"own-0", "own-1", "own-2", "own-3", "own-4"})
			n := 0
			for _, c := range window.Channels {
				if len(c.Programmes) > 0 {
					n++
				}
			}
			return n, err
		},
	} {
		idle := func() { // guides are there, and nobody has asked for them lately
			t.Helper()
			service.virtualGuide.mu.Lock()
			service.virtualGuide.channelDemand, service.virtualGuide.lastDemand = nil, time.Time{}
			service.virtualGuide.mu.Unlock()
			// The real worker has ended its own turn when it has heard this.
			for service.wakeVirtualGuide(); len(service.virtualGuide.wake) > 0; {
				time.Sleep(time.Millisecond)
			}
			if err := service.refreshVirtualGuide(ctx); err != nil {
				t.Fatal(err)
			}
		}
		idle()
		if n, err := read(); err != nil || n != 5 {
			t.Fatalf("%d of 5 channels: %v", n, err)
		}
		idle()
		reading.Store(true)
		n, err := read()
		reading.Store(false)
		if err != nil || n != 5 {
			t.Errorf("%d of 5 channels while the worker takes its turns: %v", n, err)
		}
	}
}

func TestCachedChannelPolicyDeniesBeforeColdGuide(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	service, err := New(Options{DB: db})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = service.Close() })
	viewer := &core.User{ID: 7}
	if err := service.SavePolicy(ctx, Policy{UserID: viewer.ID, Restricted: true}); err != nil {
		t.Fatal(err)
	}
	// Insert after setting the policy so no policy update warms the guide.
	channel := testChannel()
	data, err := json.Marshal(channel)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO livetv_channels(id,data) VALUES(?,?)`, channel.ID, data); err != nil {
		t.Fatal(err)
	}
	if err := service.AllowedChannelCached(ctx, viewer, channel.ID, nil); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("denied cold channel: %v", err)
	}
}
