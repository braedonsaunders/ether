package plex

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

// buildCountingRecommender titles its first row with the build number, so a
// response shows which build produced it.
type buildCountingRecommender struct {
	*fakeRecommender
	n atomic.Int64
}

func TestHomeCacheRebuildsAtReleaseBoundary(t *testing.T) {
	var clock atomic.Int64
	clock.Store(time.Date(2026, 12, 14, 12, 0, 1, 0, time.UTC).Unix())
	release := time.Unix(clock.Load()+5, 0)
	var rec *buildCountingRecommender
	f := newFixture(func(d *testServerDeps) {
		rec = &buildCountingRecommender{fakeRecommender: d.Recommender.(*fakeRecommender)}
		d.Recommender = rec
		d.HomeCache = &testHomeCache{Revision: func(context.Context, *core.User) (experience.HomeRevision, error) {
			return experience.HomeRevision{Viewer: "same"}, nil
		}}
		d.Deps.Host.Now = func() time.Time { return time.Unix(clock.Load(), 0) }
		d.Deps.Host.BrowseBoundary = func(_ context.Context, now time.Time) (time.Time, error) {
			if now.Before(release) {
				return release, nil
			}
			return time.Time{}, nil
		}
	})
	defer f.srv.Close()
	check := func(want int64) {
		t.Helper()
		w := f.get(t, "/hubs/promoted?count=12", "Accept", "application/json", "X-Plex-Token", ownerToken,
			"X-Plex-Client-Identifier", "release-tv", "X-Plex-Product", "Plex for Apple TV", "X-Plex-Platform", "tvOS")
		if body := w.Body.String(); w.Code != 200 || !strings.Contains(body, fmt.Sprintf("Trending build %d", want)) || rec.n.Load() != want {
			t.Fatalf("status %d, builds %d, want %d, body %s", w.Code, rec.n.Load(), want, body)
		}
	}
	check(1)
	clock.Store(release.Unix() - 1)
	check(1)
	clock.Store(release.Unix())
	check(2)
	check(2)
}

func (c *buildCountingRecommender) HomeHubs(ctx context.Context, u *core.User, n int) ([]core.Hub, error) {
	hubs := append([]core.Hub(nil), c.fakeRecommender.home...)
	hubs[0].Title = fmt.Sprintf("Trending build %d", c.n.Add(1))
	return hubs, nil
}

// TestHomeCacheRevisionContract pins what may be served from a viewer's
// cached Home: devices with the same effective profile share a cached screen;
// a viewer revision change (watch state, playlists, exclusions) is rebuilt
// on the request; the shared policy epoch only refreshes behind the response
// for an unrestricted viewer, but is rebuilt on the request for a restricted
// one.
func TestHomeCacheRevisionContract(t *testing.T) {
	var mu sync.Mutex
	revs := map[int64]experience.HomeRevision{}
	setRev := func(id int64, fn func(*experience.HomeRevision)) {
		mu.Lock()
		r := revs[id]
		fn(&r)
		revs[id] = r
		mu.Unlock()
	}
	restricted := core.User{ID: 3, PlexID: 3003, Username: "kid", Title: "Kid", MaxContentRating: "NC-17"}
	var rec *buildCountingRecommender
	f := newFixture(func(d *testServerDeps) {
		rec = &buildCountingRecommender{fakeRecommender: d.Recommender.(*fakeRecommender)}
		d.Recommender = rec
		setDepsAuth(d, &fakeAuth{users: map[string]core.User{ownerToken: ownerUser, friendToken: friendUser, "kid-token": restricted}})
		d.HomeCache = &testHomeCache{Revision: func(_ context.Context, u *core.User) (experience.HomeRevision, error) {
			mu.Lock()
			defer mu.Unlock()
			return revs[u.ID], nil
		}}
	})
	defer f.srv.Close()
	home := func(token, client string) string {
		t.Helper()
		r := f.get(t, "/hubs/promoted?count=12", "Accept", "application/json", "X-Plex-Token", token, "X-Plex-Client-Identifier", client, "X-Plex-Device-Name", client, "X-Plex-Product", "Plex for Apple TV", "X-Plex-Platform", "tvOS")
		if r.Code != 200 {
			t.Fatalf("status %d", r.Code)
		}
		body := r.Body.String()
		if !strings.Contains(body, "Trending build ") {
			t.Fatalf("no recommender row: %s", body)
		}
		return body
	}
	first := home(ownerToken, "living-room")
	if again := home(ownerToken, "bedroom"); again != first {
		t.Fatal("a second client of the same kind rebuilt the viewer's Home")
	}
	setRev(ownerUser.ID, func(r *experience.HomeRevision) { r.Policy++ })
	if soft := home(ownerToken, "living-room"); soft != first {
		t.Fatal("an unrestricted viewer waited for a rebuild on a shared policy change")
	}
	setRev(ownerUser.ID, func(r *experience.HomeRevision) { r.Viewer = "watched-more" })
	if hard := home(ownerToken, "living-room"); hard == first {
		t.Fatal("a viewer revision change was served from the cache")
	}

	kid := home("kid-token", "kid-tv")
	if home("kid-token", "kid-tv") != kid {
		t.Fatal("an unchanged restricted viewer rebuilt")
	}
	setRev(restricted.ID, func(r *experience.HomeRevision) { r.Policy++ })
	if home("kid-token", "kid-tv") == kid {
		t.Fatal("a restricted viewer was served a screen from before a policy change")
	}
}

// elapsedHomeBudget gives the response timer an elapsed deadline without
// depending on a sleep or canceling the detached build's parent.
type elapsedHomeBudget struct{ context.Context }

func (elapsedHomeBudget) Deadline() (time.Time, bool) { return time.Unix(1, 0), true }

func TestManagedHomePublishesAfterResponseBudget(t *testing.T) {
	f := newFixture(func(d *testServerDeps) {
		d.HomeCache = &testHomeCache{Revision: func(_ context.Context, _ *core.User) (experience.HomeRevision, error) {
			return experience.HomeRevision{}, nil
		}}
	})
	defer f.srv.Close()

	progress := make(chan struct{})
	finish := make(chan struct{})
	release := sync.OnceFunc(func() { close(finish) })
	defer release()
	var builds atomic.Int64
	build := func(ctx context.Context, _ *http.Request) homeBuild {
		mc := hubContainer()
		mc.Hub = []model.Hub{{HubIdentifier: "first-row", Title: "First row", Size: 1,
			Metadata: []model.Metadata{{RatingKey: "1", Title: "First item"}}}}
		mc.Size = len(mc.Hub)
		if frontend.FullHomeBuild(ctx) {
			builds.Add(1)
			preview := *mc
			publishHomeRows(ctx, homeBuild{mc: &preview})
			close(progress)
			select {
			case <-ctx.Done():
				return homeBuild{mc: mc, skipCache: true}
			case <-finish:
			}
			mc.Hub = append(mc.Hub, model.Hub{HubIdentifier: "last-row", Title: "Last row", Size: 1,
				Metadata: []model.Metadata{{RatingKey: "2", Title: "Last item"}}})
			mc.Size = len(mc.Hub)
		}
		return homeBuild{mc: mc}
	}
	request := func(ctx context.Context) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/hubs/promoted", nil)
		pr := &Request{User: &ownerUser, Format: model.XML}
		r = r.WithContext(withRequest(ctx, pr))
		w := httptest.NewRecorder()
		f.srv.serveManagedHome(w, r, "hubs/promoted", "slow-home", homeStamp{}, "catalogue", frontend.HomeRevision{}, build, false)
		return w
	}

	first := request(elapsedHomeBudget{context.Background()})
	if first.Code != http.StatusOK || first.Header().Get("Cache-Control") != "no-store" || !strings.Contains(first.Body.String(), "first-row") {
		t.Fatalf("want partial response, got %d %v", first.Code, first.Header())
	}
	<-progress
	during := request(context.Background())
	if body := during.Body.String(); !strings.Contains(body, "first-row") || strings.Contains(body, "last-row") {
		t.Fatalf("want the row published so far, got %s", body)
	}
	release()
	f.srv.homeCache().work.Wait()

	after := request(context.Background())
	if body := after.Body.String(); !strings.Contains(body, "first-row") || !strings.Contains(body, "last-row") || after.Header().Get("Cache-Control") == "no-store" {
		t.Fatalf("want cached, completed Home, got %v %s", after.Header(), body)
	}
	if n := builds.Load(); n != 1 {
		t.Fatalf("want one build across requests, got %d", n)
	}
}

func TestManagedHomeStampsDistinguishContentAndVisibility(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	fresh := frontend.PageFreshness{Config: 1, Layout: 1, LayoutSettings: 1, KindSync: 1}
	f.srv.mutateHost(func(host *frontend.Host) {
		host.PageFreshness = func() frontend.PageFreshness { return fresh }
	})
	ctx := context.Background()
	pr := &Request{User: &ownerUser}
	rev := frontend.HomeRevision{Viewer: "first", ViewerVisibility: "rules"}
	first, firstSoft := f.srv.homeResponseStamps(ctx, pr, rev, "hubs/promoted", true)
	firstSection, _ := f.srv.homeResponseStamps(ctx, pr, rev, "hubs/sections/1", true)

	fresh.Layout++
	fresh.KindSync++
	rev.Viewer = "content changed"
	next, nextSoft := f.srv.homeResponseStamps(ctx, pr, rev, "hubs/promoted", true)
	if !first.matches(next, true) || firstSoft == nextSoft || first.kindSync == next.kindSync {
		t.Fatalf("expected a stale but reusable Home after content changes: %v %v", first, next)
	}
	nextSection, _ := f.srv.homeResponseStamps(ctx, pr, rev, "hubs/sections/1", true)
	if firstSection.matches(nextSection, true) {
		t.Fatal("library Recommended must keep its strict stamp")
	}

	rev.AvailabilityRows = "newly verified title"
	admitted, _ := f.srv.homeResponseStamps(ctx, pr, rev, "hubs/promoted", true)
	if next.matches(admitted, true) {
		t.Fatal("newly available titles must invalidate the stored Home")
	}

	rev.ViewerVisibility = "new rules"
	changed, _ := f.srv.homeResponseStamps(ctx, pr, rev, "hubs/promoted", true)
	if admitted.matches(changed, true) {
		t.Fatal("new visibility rules must invalidate the stored Home")
	}
}
