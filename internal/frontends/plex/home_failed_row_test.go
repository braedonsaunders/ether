package plex

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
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

type brokenLiveHome struct {
	liveHomeLineup
	err error
}

func (l *brokenLiveHome) LiveHomeShelves(ctx context.Context, v *frontend.Viewer, now time.Time, limit int, kinds ...string) (map[string]frontend.LiveHomeShelf, error) {
	if l.err != nil {
		return nil, l.err
	}
	return l.liveHomeLineup.LiveHomeShelves(ctx, v, now, limit, kinds...)
}

// Live now rows that cannot be read cost Home these rows and no others.
func TestBrokenLiveRowsLeaveTheRestOfHome(t *testing.T) {
	for _, target := range []string{"/hubs/promoted?count=12", "/hubs/promoted?count=12&contentDirectoryID=1,2"} {
		f := newFixture()
		want := decodeShelfContainer(t, f.get(t, target, jsonAccept...).Body.Bytes())
		f.srv.Close()
		f = newFixture()
		live := &brokenLiveHome{err: errors.New("guide unavailable")}
		f.srv.setLiveTV(live)
		f.srv.setTestSubscription(true)
		rec := f.get(t, target, jsonAccept...)
		if rec.Code != http.StatusOK {
			t.Errorf("%s: %d", target, rec.Code)
		} else if got := decodeShelfContainer(t, rec.Body.Bytes()); len(want.Hub) == 0 || len(got.Hub) != len(want.Hub) {
			t.Errorf("%s: %d rows, %d without Live TV", target, len(got.Hub), len(want.Hub))
		}
		for range 2 { // built, then stored
			if rec := f.get(t, target, jsonAccept...); rec.Header().Get("X-Ether-Home-Partial") == "" || rec.Header().Get("Cache-Control") != "no-store" {
				t.Errorf("%s: an app may keep the unfinished Home: %v", target, rec.Header())
			}
		}
		for err, status := range map[error]int{frontend.ErrForbidden: 403, frontend.ErrUnauthorized: 401, frontend.ErrPolicyUnconfirmed: 503} {
			live.err = fmt.Errorf("read: %w", err)
			if rec := f.get(t, fmt.Sprintf("%s&status=%d", target, status), jsonAccept...); rec.Code != status {
				t.Errorf("%s: %d after %v, want %d", target, rec.Code, err, status)
			}
		}
		f.srv.Close()
	}
}

type slowLiveHome struct {
	liveHomeLineup
	takes time.Duration // the first time
	asks  int
}

func (l *slowLiveHome) LiveHomeShelves(ctx context.Context, v *frontend.Viewer, now time.Time, limit int, kinds ...string) (map[string]frontend.LiveHomeShelf, error) {
	if l.asks++; l.asks == 1 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(l.takes):
		}
	}
	return l.liveHomeLineup.LiveHomeShelves(ctx, v, now, limit, kinds...)
}

// slowHomeHubs takes its time to choose the rows of titles.
type slowHomeHubs struct {
	*fakeRecommender
	takes time.Duration
}

func (s slowHomeHubs) HomeHubs(ctx context.Context, v *core.User, n int) ([]core.Hub, error) {
	time.Sleep(s.takes)
	return s.fakeRecommender.HomeHubs(ctx, v, n)
}

// The Live now rows are on a first Home also when its titles take all of the time. A
// guide that hangs does not cost the titles, and is asked once more behind them.
func TestSlowHomeHasItsLiveRows(t *testing.T) {
	for name, tc := range map[string]struct {
		titles, live time.Duration
		asks         int
		shown        bool
	}{
		"quick":           {0, 0, 1, true},
		"slow titles":     {homeCutAfter + 100*time.Millisecond, 0, 1, true},
		"a guide hangs":   {0, time.Hour, 2, true},
		"both take long":  {homeCutAfter, time.Hour, 1, false},
		"a guide is slow": {0, 3 * time.Second, 1, true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFixture(func(d *testServerDeps) {
					d.Recommender = slowHomeHubs{d.Recommender.(*fakeRecommender), tc.titles}
				})
				defer f.srv.Close()
				live := &slowLiveHome{takes: tc.live}
				f.srv.setLiveTV(live)
				f.srv.setTestSubscription(true)
				start := time.Now()
				steps := &homeSteps{c: newHomeCache(), work: &homeWork{waiting: 1}, started: start, end: start.Add(homeCutAfter)}
				ctx, _ := responseexpiry.Track(withRequest(t.Context(), &Request{User: &ownerUser}), nil)
				ctx = context.WithValue(context.WithValue(ctx, homePluginReadKey{}, &atomic.Bool{}), homeStepsKey{}, steps)
				built := f.srv.buildHomeHubs(httptest.NewRequestWithContext(ctx, http.MethodGet, "/hubs/promoted?count=12", nil), true)
				var titles, shown int
				for _, row := range built.mc.Hub {
					if f.srv.liveHomeRow(row) {
						shown++
					} else {
						titles++
					}
				}
				if built.err != nil || titles == 0 || time.Since(start) > homeCutAfter+homeCutBefore || (shown > 0) != tc.shown || live.asks != tc.asks {
					t.Errorf("%d rows of titles, %d of Live TV, asked %d times, after %v: %v", titles, shown, live.asks, time.Since(start), built.err)
				}
			})
		})
	}
}

// A refresh that cannot read the Live now rows leaves the stored Home as it is.
func TestRefreshWithoutLiveRowsKeepsTheGoodHome(t *testing.T) {
	f := newFixture(func(d *testServerDeps) {
		d.HomeCache = &testHomeCache{Revision: func(context.Context, *core.User) (experience.HomeRevision, error) {
			return experience.HomeRevision{ScopedSectionHubs: true, Viewer: "1.1.1.1.1.1.1.0"}, nil
		}}
	})
	defer f.srv.Close()
	live := &brokenLiveHome{}
	f.srv.setLiveTV(live)
	f.srv.setTestSubscription(true)
	const target = "/hubs/promoted?count=12"
	good := f.get(t, target, jsonAccept...).Body.String()
	c := f.srv.homeCache()
	if len(c.entries) != 1 || !strings.Contains(good, "On now") {
		t.Fatalf("%d stored, body %s", len(c.entries), good)
	}
	live.err = errors.New("guide unavailable")
	for key := range c.entries {
		f.srv.refreshHome(key)
	}
	if got := f.get(t, target, jsonAccept...); got.Body.String() != good || got.Header().Get("X-Ether-Home-Partial") != "" {
		t.Errorf("after a refresh without the guide: %v %s", got.Header(), got.Body.String())
	}
}

type brokenVariantIDs struct {
	frontend.VariantIDs
	broken frontend.RatingKey // 0: everything
	reads  int
}

func (b *brokenVariantIDs) ReadIDs(_ context.Context, refs []frontend.VariantRef) (map[frontend.VariantRef]int64, error) {
	b.reads++
	if slices.ContainsFunc(refs, func(ref frontend.VariantRef) bool { return b.broken == 0 || ref.Key == b.broken }) {
		return nil, errors.New("unreadable version")
	}
	return map[frontend.VariantRef]int64{}, nil
}

// A row that cannot be painted, for whatever reason, takes no other with it.
func TestOneBrokenRowLeavesTheOthers(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	versions := &brokenVariantIDs{broken: core.MovieKey(2)}
	f.srv.variantIDs = &variantIDRegistry{shared: versions}
	page := func(id string, key int64) hubRender {
		return hubRender{paint: func(ctx context.Context) model.Hub {
			if key == 3 {
				panic("broken row")
			}
			slots := ctx.Value(hubTitlePageKey{}).(hubTitlePage).slots
			slots.refs = append(slots.refs, frontend.VariantRef{Key: core.MovieKey(key), ReleaseID: "a"})
			return model.Hub{HubIdentifier: id}
		}}
	}
	pr := &Request{User: &ownerUser}
	ctx, expiry := responseexpiry.Track(withRequest(t.Context(), pr), nil)
	ctx = context.WithValue(ctx, homePluginReadKey{}, &atomic.Bool{})
	var got []string
	for _, row := range f.srv.paintHomePages(ctx, pr, []hubRender{page("first", 1), page("version", 2), page("panic", 3), page("last", 4)}, nil) {
		got = append(got, row.HubIdentifier)
	}
	if want := []string{"first", "", "", "last"}; !slices.Equal(got, want) {
		t.Errorf("rows %q, want %q", got, want)
	}
	if responseexpiry.Valid(expiry.Until(), time.Now()) {
		t.Error("a screen that lacks a row is kept")
	}
	// A database that is gone is not asked for every row.
	versions.broken, versions.reads = 0, 0
	pages := make([]hubRender, 13)
	for i := range pages {
		pages[i] = page("row", 1)
	}
	f.srv.paintHomePages(ctx, pr, pages, nil)
	if versions.reads != 3 {
		t.Errorf("%d reads of version IDs", versions.reads)
	}
}

type onlyPluginLibrary struct {
	*revisionedPluginShelfExperience
}

func (e onlyPluginLibrary) PublishedViews(ctx context.Context) ([]frontend.View, error) {
	views, err := e.revisionedPluginShelfExperience.PublishedViews(ctx)
	return slices.DeleteFunc(views, func(view frontend.View) bool { return view.ID != "9" }), err
}

// A library whose rows cannot be read keeps the other rows of its page. A viewer
// who lost the library gets nothing of it.
func TestPluginLibraryPageStopsOnlyForRights(t *testing.T) {
	for err, status := range map[error]int{
		frontend.ErrNotAvailable: 200, errors.New("disk busy"): 200,
		frontend.ErrForbidden: 403, frontend.ErrUnauthorized: 401, frontend.ErrNotFound: 404, frontend.ErrPolicyUnconfirmed: 503,
	} {
		deps := testServerDeps{}
		exp := onlyPluginLibrary{&revisionedPluginShelfExperience{pluginShelfTestExperience: &pluginShelfTestExperience{
			kindVideoHubExperience: &kindVideoHubExperience{Experience: deps.experienceService()},
			read: func(context.Context, *frontend.Viewer, frontend.Device, string, string) ([]frontend.Row, error) {
				return nil, fmt.Errorf("read plugin row: %w", err)
			},
		}}}
		srv := newTestServer(testServerDeps{Experience: exp})
		srv.setLiveTV(&liveHomeLineup{})
		srv.setTestSubscription(true)
		w := httptest.NewRecorder()
		ctx := withRequest(t.Context(), &Request{User: &ownerUser, Format: model.JSON})
		srv.handlePromotedHubs(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/hubs/promoted?contentDirectoryID=9&pinnedContentDirectoryID=9", nil))
		if live := strings.Contains(w.Body.String(), "On now"); w.Code != status || live != (status == 200) || live && w.Header().Get("X-Ether-Home-Partial") == "" {
			t.Errorf("%v: %d, live row %t, headers %v", err, w.Code, live, w.Header())
		}
		srv.Close()
	}
}

// A Live TV source that has failed is not waited for: the first Home goes out at once with
// all the other rows, says that it isn't whole, and is whole once the source works again.
// One that is slow or still at work is waited for as before.
func TestFirstHomeDoesNotWaitForAFailedSource(t *testing.T) {
	for _, tc := range []struct {
		err   error
		waits bool
	}{
		{errors.New("cannot unmarshal number"), false},
		{fmt.Errorf("guide: %w", frontend.ErrPreparing), true},
		{fmt.Errorf("guide: %w", context.DeadlineExceeded), true},
	} {
		t.Run(tc.err.Error(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFixture(func(d *testServerDeps) {
					d.HomeCache = &testHomeCache{Revision: func(context.Context, *core.User) (experience.HomeRevision, error) {
						return experience.HomeRevision{}, nil
					}}
				})
				defer f.srv.Close()
				f.srv.mutateHost(func(host *frontend.Host) { host.Now = time.Now }) // one clock, as in a server
				live := &brokenLiveHome{err: tc.err}
				f.srv.setLiveTV(live)
				f.srv.setTestSubscription(true)
				open := func() (rows, liveRows int, partial bool, took time.Duration) {
					ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
					defer cancel()
					ctx = withRequest(ctx, &Request{User: &ownerUser, Format: model.JSON, Product: "Plex Web", Platform: "Chrome"})
					w, start := httptest.NewRecorder(), time.Now()
					f.srv.homeHubs(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/hubs/promoted?count=12", nil), true)
					page := decodeShelfContainer(t, w.Body.Bytes())
					for _, row := range page.Hub {
						if frontend.IsLiveHomeSource(row.HubIdentifier) {
							liveRows++
						}
					}
					return len(page.Hub), liveRows, w.Header().Get("X-Ether-Home-Partial") != "" && w.Header().Get("Cache-Control") == "no-store", time.Since(start)
				}
				rows, liveRows, partial, took := open()
				if rows == 0 || liveRows != 0 || !partial || (took > 0) != tc.waits {
					t.Errorf("first: %d rows, %d of Live TV, says that it isn't whole %t, after %s", rows, liveRows, partial, took)
				}
				if _, _, partial, took := open(); !partial || took > 0 {
					t.Errorf("again at once: says that it isn't whole %t, after %s", partial, took)
				}
				live.err = nil
				time.Sleep(homeFailedRowRetry + time.Second)
				if again, liveRows, partial, _ := open(); again <= rows || liveRows == 0 || partial {
					t.Errorf("once it works again: %d rows, %d of Live TV, says that it isn't whole %t", again, liveRows, partial)
				}
			})
		})
	}
}
