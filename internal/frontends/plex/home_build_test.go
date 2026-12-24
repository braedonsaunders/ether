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
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

// homeBuildFixture serves Homes titled with the number of their build, each of
// which takes takes.
type homeBuildFixture struct {
	srv      *Server
	mu       sync.Mutex // guards rev and fresh, which a running build reads at its end
	rev      experience.HomeRevision
	fresh    frontend.PageFreshness
	takes    time.Duration
	user     *frontend.User
	strict   bool // rules of their own
	builds   atomic.Int32
	building atomic.Int32
	fail     bool
	during   func() // runs in the middle of the first build
}

func newHomeBuildFixture(t *testing.T) *homeBuildFixture {
	h := &homeBuildFixture{user: &ownerUser, rev: experience.HomeRevision{ScopedSectionHubs: true, Viewer: "1.1.1.1.1.1.1.0", Ranking: "a"}}
	f := newFixture(func(d *testServerDeps) {
		d.HomeCache = &testHomeCache{Revision: func(context.Context, *core.User) (experience.HomeRevision, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			return h.rev, nil
		}}
	})
	h.srv = f.srv
	h.srv.mutateHost(func(host *frontend.Host) {
		host.PageFreshness = func() frontend.PageFreshness {
			h.mu.Lock()
			defer h.mu.Unlock()
			return h.fresh
		}
		host.StrictViewer = func(*frontend.User) bool { return h.strict }
		host.BeginPageBuild = func() func() { h.building.Add(1); return func() { h.building.Add(-1) } }
	})
	return h
}

func (h *homeBuildFixture) changeRev(change func(*experience.HomeRevision)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	change(&h.rev)
}

// get asks for Home with a deadline as the server's own, and returns the build
// it shows, or 0.
func (h *homeBuildFixture) get(t *testing.T, limit time.Duration) (build int, took time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), limit)
	defer cancel()
	ctx = withRequest(ctx, &Request{User: h.user, Format: model.JSON, Product: "Plex for Apple TV", Platform: "tvOS"})
	w, start := httptest.NewRecorder(), time.Now()
	h.srv.serveHome(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/hubs/promoted?count=12", nil), "hubs/promoted", func(ctx context.Context, _ *http.Request) homeBuild {
		n := h.builds.Add(1)
		select {
		case <-time.After(h.takes):
		case <-ctx.Done():
			return homeBuild{err: ctx.Err()}
		}
		if n == 1 && h.during != nil {
			h.during()
		}
		if h.fail {
			panic("broken row")
		}
		return homeBuild{mc: &model.MediaContainer{Hub: []model.Hub{{HubIdentifier: "row", Title: fmt.Sprintf("build %d.", n), Metadata: []model.Metadata{{Title: "Film"}}}}}}
	})
	if _, after, ok := strings.Cut(w.Body.String(), "build "); ok && w.Code == http.StatusOK {
		fmt.Sscanf(after, "%d.", &build)
	}
	took = time.Since(start)
	synctest.Wait()
	return build, took
}

// A Home that takes longer than its request may is not begun again: the next
// request waits for the same build. It counts as a waiting client all the while.
func TestHomeBuildOutlivesItsRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHomeBuildFixture(t)
		defer h.srv.Close()
		h.takes = 25 * time.Second
		if got, took := h.get(t, 15*time.Second); got != 0 || took != 15*time.Second {
			t.Fatalf("first request: build %d after %s", got, took)
		}
		if h.building.Load() != 1 {
			t.Fatal("the build is not counted once its request has ended")
		}
		if got, took := h.get(t, 15*time.Second); got != 1 || took != 10*time.Second || h.builds.Load() != 1 {
			t.Fatalf("second request: build %d after %s, %d builds", got, took, h.builds.Load())
		}
		if h.building.Load() != 0 {
			t.Fatal("a finished build still counts")
		}
		if got, took := h.get(t, 15*time.Second); got != 1 || took != 0 {
			t.Fatalf("third request: build %d after %s", got, took)
		}
	})
}

// While a new Home takes its time, the finished one is shown unless it is about
// what the viewer may see.
func TestFinishedHomeIsShownWhileANewOneIsBuilt(t *testing.T) {
	const limit = 15 * time.Second
	for _, tc := range []struct {
		name   string
		change func(*homeBuildFixture)
		after  time.Duration // 0: never
	}{
		{"ranking", func(h *homeBuildFixture) { h.rev.Ranking = "b" }, homePatience},
		{"recommendations", func(h *homeBuildFixture) { h.rev.Recommendations++ }, homePatience},
		{"new release rows", func(h *homeBuildFixture) { h.rev.AvailabilityRows = "b" }, homePatience},
		{"watched", func(h *homeBuildFixture) { h.rev.Viewer = "2.1.1.1.1.1.1.0" }, homeOwnPatience},
		{"layout", func(h *homeBuildFixture) { h.fresh.Layout++ }, homeOwnPatience},
		{"settings", func(h *homeBuildFixture) { h.fresh.Config++ }, 0},
		{"rights without a name", func(h *homeBuildFixture) { h.rev.ViewerHidden = "9" }, 0},
		{"age", func(h *homeBuildFixture) { h.rev.Ranking = "b"; time.Sleep(homeOldest + time.Minute) }, 0},
		{"hidden", func(h *homeBuildFixture) { h.rev.Viewer = "1.2.1.1.1.1.1.0" }, 0},
		{"not interested", func(h *homeBuildFixture) { h.rev.Viewer = "1.1.1.1.1.2.1.0" }, 0},
		{"viewer rules", func(h *homeBuildFixture) { h.rev.Viewer = "1.1.1.1.1.1.2.0" }, 0},
		{"grants", func(h *homeBuildFixture) { h.fresh.Grants++ }, 0},
		{"accounts and ranking", func(h *homeBuildFixture) { h.fresh.Accounts++; h.rev.Ranking = "b" }, 0},
		{"libraries", func(h *homeBuildFixture) { h.fresh.Libraries++ }, 0},
		{"safety", func(h *homeBuildFixture) { h.fresh.Safety++ }, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newHomeBuildFixture(t)
				defer h.srv.Close()
				if got, _ := h.get(t, limit); got != 1 {
					t.Fatalf("no Home to begin with: %d", got)
				}
				tc.change(h)
				h.takes = 20 * time.Second
				want, after := 1, tc.after
				if after == 0 {
					want, after = 0, limit
				}
				if got, took := h.get(t, limit); got != want || took != after {
					t.Errorf("got build %d after %s, want %d after %s", got, took, want, after)
				}
				time.Sleep(h.takes)
				if got, took := h.get(t, limit); got != 2 || took != 0 || h.builds.Load() != 2 {
					t.Errorf("later: build %d after %s, %d builds", got, took, h.builds.Load())
				}
			})
		})
	}
}

// Rights that change while a Home is built make it useless for everybody.
func TestHomeBuiltUnderOldRightsIsNotShown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHomeBuildFixture(t)
		defer h.srv.Close()
		h.takes = 2 * time.Second
		h.during = func() { h.fresh.Grants++ }
		if got, took := h.get(t, 15*time.Second); got != 2 || took != 4*time.Second {
			t.Errorf("got build %d after %s", got, took)
		}
	})
}

// While titles are written somewhere all the time, a viewer with limits gets the
// Home that was built for them. It is not kept: the next request gets a new one.
func TestHomeOfAViewerWithLimitsEndsWhileTitlesChange(t *testing.T) {
	kid := frontend.User{ID: 3, Username: "kid", MaxContentRating: "PG"}
	friend := frontend.User{ID: 4, Username: "friend", AllowedLibraries: []core.LibraryID{1, 2}}
	for _, user := range []*frontend.User{&kid, &friend} {
		synctest.Test(t, func(t *testing.T) {
			h := newHomeBuildFixture(t)
			defer h.srv.Close()
			h.user, h.takes = user, 2*time.Second
			stop := make(chan struct{})
			go func() {
				for {
					select {
					case <-stop:
						return
					case <-time.After(200 * time.Millisecond):
						h.changeRev(func(r *experience.HomeRevision) { r.Policy++; r.MovieHubs.Visibility++ })
					}
				}
			}()
			defer close(stop)
			for want := 1; want <= 3; want++ {
				if got, took := h.get(t, 15*time.Second); got != want || took != h.takes {
					t.Errorf("%s: got build %d after %s, want build %d after %s", user.Username, got, took, want, h.takes)
				}
			}
			// A change of their own rights still makes the build useless.
			h.during = nil
			time.AfterFunc(time.Second, func() {
				h.mu.Lock()
				defer h.mu.Unlock()
				h.fresh.Grants++
			})
			if got, _ := h.get(t, 15*time.Second); got != 5 {
				t.Errorf("%s: got build %d after their rights changed, want 5", user.Username, got)
			}
		})
	}
}

func TestFailedOrClosedHomeBuildEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHomeBuildFixture(t)
		h.fail = true
		if got, _ := h.get(t, 15*time.Second); got != 0 {
			t.Error("a broken build was shown")
		}
		h.fail = false
		if got, _ := h.get(t, 15*time.Second); got != 2 {
			t.Errorf("after a broken build: %d", got)
		}
		h.rev.Ranking, h.takes = "c", time.Hour
		h.get(t, time.Second)
		start := time.Now()
		h.srv.Close()
		if waited := time.Since(start); waited != 0 || h.building.Load() != 0 {
			t.Errorf("Close waited %s for a build, %d still count", waited, h.building.Load())
		}
	})
}

// Rights that change while the request waits for the new Home count for the old
// one too.
func TestFinishedHomeIsNotShownAfterALock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHomeBuildFixture(t)
		defer h.srv.Close()
		h.get(t, 15*time.Second)
		h.takes = 20 * time.Second
		h.rev.Ranking = "b"
		h.srv.mutateHost(func(host *frontend.Host) {
			start, locked := time.Now(), h.fresh
			locked.Grants++
			host.PageFreshness = func() frontend.PageFreshness {
				if time.Since(start) >= time.Second {
					return locked
				}
				return h.fresh
			}
		})
		if got, _ := h.get(t, 15*time.Second); got != 0 {
			t.Errorf("build %d was shown after a lock", got)
		}
	})
}

// One failed check that may be about rights rules the stored Home out, whatever
// else failed before it.
func TestAnyOtherFailedCheckRulesTheFinishedHomeOut(t *testing.T) {
	ctx, expiry := responseexpiry.Track(t.Context(), nil)
	expiry.MarkPartial()
	e := homeEntry{builtAt: time.Now(), checks: expiry.Checks()}
	frontend.HomeWorkSettled()
	if wait, ok := e.patience(ctx, e.hard); !ok || wait != homeUnfinishedPatience {
		t.Errorf("more rows are ready: %s, %t", wait, ok)
	}
	e.checks = append(e.checks, func(context.Context) bool { return false })
	if _, ok := e.patience(ctx, e.hard); ok {
		t.Error("only the first failed check was looked at")
	}
}

// The apps of one viewer leave room for everybody else, and one that waits for
// its turn holds nothing.
func TestOneViewerDoesNotTakeEveryHomeSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newHomeCache()
		var leave []func()
		for range homeViewerBuilds {
			l, err := c.enterHomeBuild(t.Context(), 1)
			if err != nil {
				t.Fatal(err)
			}
			leave = append(leave, l)
		}
		short, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if _, err := c.enterHomeBuild(short, 1); err == nil {
			t.Fatal("the viewer got another place")
		}
		l, err := c.enterHomeBuild(t.Context(), 2)
		if err != nil || len(c.slots) != homeViewerBuilds+1 {
			t.Fatalf("another viewer: %v, %d slots taken", err, len(c.slots))
		}
		for _, l := range append(leave, l) {
			l()
		}
		if len(c.slots) != 0 || len(c.viewers) != 0 {
			t.Fatalf("left behind: %d slots, %v", len(c.slots), c.viewers)
		}
	})
}

// Every change to a title of the catalogue counts as a loss somewhere. It keeps
// neither the finished Home from a viewer without limits nor a build from ending,
// but it may be the title a viewer with limits must no longer see.
func TestCatalogueLossKeepsHomeUnlessTheViewerHasLimits(t *testing.T) {
	const limit = 15 * time.Second
	kid := frontend.User{ID: 3, Username: "kid", MaxContentRating: "PG"}
	for _, tc := range []struct {
		name   string
		user   *frontend.User
		strict bool
		change func(*experience.HomeRevision)
		stays  bool
	}{
		{"no limits", &ownerUser, false, func(r *experience.HomeRevision) { r.MovieHubs.Visibility++ }, true},
		{"no limits, revoked elsewhere", &ownerUser, false, func(r *experience.HomeRevision) { r.ShowHubs.Revocations++ }, true},
		{"own rules", &ownerUser, true, func(r *experience.HomeRevision) { r.MovieHubs.Visibility++ }, false},
		{"age limit", &kid, false, func(r *experience.HomeRevision) { r.MovieHubs.Visibility++ }, false},
		{"age limit, policy", &kid, false, func(r *experience.HomeRevision) { r.Policy++ }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newHomeBuildFixture(t)
				defer h.srv.Close()
				h.user, h.strict = tc.user, tc.strict
				// The very first build goes on through a loss while nobody waits.
				h.takes = 20 * time.Second
				if got, _ := h.get(t, limit); got != 0 {
					t.Fatalf("build %d before it was done", got)
				}
				h.changeRev(tc.change)
				got, took := h.get(t, limit)
				if tc.stays && (got != 1 || took != 5*time.Second) || !tc.stays && got != 0 {
					t.Fatalf("second request: build %d after %s", got, took)
				}
				if !tc.stays {
					return
				}
				// The finished one is shown, and the slow new one is there next time.
				h.changeRev(tc.change)
				if got, took := h.get(t, limit); got != 1 || took != homePatience {
					t.Errorf("finished Home: build %d after %s", got, took)
				}
				h.changeRev(tc.change)
				time.Sleep(10 * time.Second)
				h.get(t, limit)
				time.Sleep(limit)
				if h.builds.Load() != 2 {
					t.Errorf("%d builds, want the second to go on through another loss", h.builds.Load())
				}
				if got, _ := h.get(t, limit); got != 2 {
					t.Errorf("the second build is not shown: %d", got)
				}
			})
		})
	}
}

func TestFinishedHomeIsNotShownToAViewerWithLimitsAfterALoss(t *testing.T) {
	for _, strict := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			h := newHomeBuildFixture(t)
			defer h.srv.Close()
			h.strict = strict
			h.get(t, 15*time.Second)
			h.takes = 20 * time.Second
			h.rev.MovieHubs.Visibility++
			if got, _ := h.get(t, 15*time.Second); (got == 0) != strict {
				t.Errorf("own rules %t: build %d", strict, got)
			}
		})
	}
}

type batchCatalog struct {
	*fakeCatalog
	owned map[core.RatingKey]core.Title // a file of its own, but no release yet
}

func (c batchCatalog) SessionTitles(_ context.Context, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
	out := map[core.RatingKey]core.Title{}
	for _, k := range keys {
		if t, ok := c.owned[k]; ok {
			out[k] = t
		}
	}
	return out, nil
}

func (c batchCatalog) CachedGetMany(_ context.Context, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := map[core.RatingKey]core.Title{}
	for _, k := range keys {
		if t, ok := c.titles[k]; ok {
			out[k] = t
		}
	}
	return out, nil
}

// A title that a viewer may not see any more, since their Home was begun, is not
// on it. The others are, and what is no title stays as it is.
func TestHomeLeavesOutWhatBecameForbiddenMeanwhile(t *testing.T) {
	kid := frontend.User{ID: 3, Username: "kid", MaxContentRating: "PG"}
	film := func(id int64, rating string) core.Title {
		return core.Title{Key: core.MovieKey(id), Type: core.TypeMovie, Title: fmt.Sprint("Film ", id), ContentRating: rating, Year: 2001, Released: time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)}
	}
	for _, change := range []string{"rating", "gone", "nothing"} {
		rev := experience.HomeRevision{ScopedSectionHubs: true, Viewer: "1.1.1.1.1.1.1.0"}
		var catalog batchCatalog
		f := newFixture(func(d *testServerDeps) {
			catalog = batchCatalog{d.Catalog.(*fakeCatalog), map[core.RatingKey]core.Title{core.MovieKey(4): film(4, "G"), core.MovieKey(5): film(5, "R")}}
			d.Catalog = catalog
			d.HomeCache = &testHomeCache{Revision: func(context.Context, *core.User) (experience.HomeRevision, error) { return rev, nil }}
		})
		for id := int64(1); id <= 3; id++ {
			catalog.titles[core.MovieKey(id)] = film(id, "G")
		}
		builds := 0
		ctx := withRequest(t.Context(), &Request{User: &kid, Format: model.JSON})
		w := httptest.NewRecorder()
		f.srv.serveHome(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/hubs/promoted", nil), "hubs/promoted", func(context.Context, *http.Request) homeBuild {
			builds++
			item := func(id int64) model.Metadata {
				return model.Metadata{RatingKey: core.MovieKey(id).String(), Title: fmt.Sprintf("Film %d.", id)}
			}
			mc := &model.MediaContainer{Size: 3, Hub: []model.Hub{
				{HubIdentifier: "a", Size: 2, TotalSize: model.Ptr(9), Metadata: []model.Metadata{item(1), item(2)}},
				{HubIdentifier: "b", Size: 1, Metadata: []model.Metadata{item(2)}},
				{HubIdentifier: "c", Size: 4, Metadata: []model.Metadata{{RatingKey: "a-playlist", Title: "Mine."}, item(3), item(4), item(5)}},
			}}
			// Film 2 changes after the rows were read.
			switch change {
			case "rating":
				catalog.titles[core.MovieKey(2)] = film(2, "R")
			case "gone":
				delete(catalog.titles, core.MovieKey(2))
			}
			rev.Policy++
			return homeBuild{mc: mc}
		})
		body := w.Body.String()
		if w.Code != http.StatusOK || builds != 1 || w.Header().Get("X-Ether-Home-Partial") == "" {
			t.Fatalf("%s: %d after %d builds, headers %v", change, w.Code, builds, w.Header())
		}
		if strings.Contains(body, "Film 2.") != (change == "nothing") || !strings.Contains(body, "Film 1.") || !strings.Contains(body, "Film 3.") || !strings.Contains(body, "Mine.") ||
			!strings.Contains(body, "Film 4.") || strings.Contains(body, "Film 5.") {
			t.Errorf("%s: %s", change, body)
		}
		if change != "nothing" && (strings.Contains(body, `"hubIdentifier":"b"`) || !strings.Contains(body, `"totalSize":8`)) {
			t.Errorf("%s: an empty row or a wrong total: %s", change, body)
		}
		f.srv.Close()
	}
}
