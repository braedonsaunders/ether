package plex

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

// The owner changes a setting, a library, another account or its limits. On a slow disk a new
// Home takes longer than any app waits, so everybody gets the one from before, without what
// they may not see now. One that was being built just then is not begun again. A setting that
// Home doesn't depend on does nothing at all.
func TestHomeAfterAChangedSetting(t *testing.T) {
	film := func(id int64) core.Title {
		return core.Title{Key: core.MovieKey(id), Type: core.TypeMovie, Title: fmt.Sprint("Film ", id), ContentRating: "G", Year: 2001, Released: time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)}
	}
	for name, tc := range map[string]struct {
		change func(*frontend.PageFreshness)
		wait   time.Duration
		hides  bool
	}{
		"one that no Home depends on": {change: func(f *frontend.PageFreshness) { f.Config++ }},
		"how titles are shown":        {change: func(f *frontend.PageFreshness) { f.Config++; f.HomeLook++ }, wait: homeBriefPatience},
		"which titles there are":      {change: func(f *frontend.PageFreshness) { f.Config++; f.HomeLimits++ }, wait: homeBriefPatience, hides: true},
		"a library":                   {change: func(f *frontend.PageFreshness) { f.LibraryRights++ }, wait: homeBriefPatience, hides: true},
		"another account":             {change: func(f *frontend.PageFreshness) { f.AccountAccess++ }, wait: homeBriefPatience, hides: true},
		"somebody's limits":           {change: func(f *frontend.PageFreshness) { f.Safety++ }, wait: homeBriefPatience, hides: true},
	} {
		for _, when := range []string{"after it was built", "while it is built"} {
			t.Run(name+" "+when, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					fresh := frontend.PageFreshness{Config: 1, HomeLook: 1, HomeLimits: 1, LibraryRights: 1, AccountAccess: 1, Safety: 1}
					var catalog batchCatalog
					f := newFixture(func(d *testServerDeps) {
						catalog = batchCatalog{fakeCatalog: d.Catalog.(*fakeCatalog)}
						d.Catalog = catalog
						d.HomeCache = &testHomeCache{Revision: func(context.Context, *core.User) (experience.HomeRevision, error) {
							return experience.HomeRevision{ScopedSectionHubs: true, Viewer: "1.1.1.1.1.1.1.0"}, nil
						}}
					})
					defer f.srv.Close()
					f.srv.mutateHost(func(host *frontend.Host) { host.PageFreshness = func() frontend.PageFreshness { return fresh } })
					for id := int64(1); id <= 2; id++ {
						catalog.titles[core.MovieKey(id)] = film(id)
					}
					change := func() {
						tc.change(&fresh)
						if tc.hides {
							delete(catalog.titles, core.MovieKey(2)) // the owner may not see it now
						}
					}
					var builds atomic.Int32
					takes, during := time.Second, func() {}
					open := func() (body string, code int, took time.Duration) {
						ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
						defer cancel()
						ctx = withRequest(ctx, &Request{User: &ownerUser, Format: model.JSON})
						w, start := httptest.NewRecorder(), time.Now()
						f.srv.serveHome(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/hubs/promoted", nil), "hubs/promoted", func(ctx context.Context, _ *http.Request) homeBuild {
							if !wholeHome(ctx) {
								return homeBuild{mc: &model.MediaContainer{}}
							}
							builds.Add(1)
							var cards []model.Metadata
							for id := int64(1); id <= 2; id++ {
								if _, there := catalog.titles[core.MovieKey(id)]; there {
									cards = append(cards, model.Metadata{RatingKey: core.MovieKey(id).String(), Title: fmt.Sprintf("Film %d.", id)})
								}
							}
							time.Sleep(takes)
							during()
							return homeBuild{mc: &model.MediaContainer{Hub: []model.Hub{{HubIdentifier: "a", Size: len(cards), Metadata: cards}}}}
						})
						return w.Body.String(), w.Code, time.Since(start)
					}
					want := func(body string, code int) {
						t.Helper()
						if code != http.StatusOK || !strings.Contains(body, "Film 1.") || strings.Contains(body, "Film 2.") == tc.hides {
							t.Errorf("%d: %s", code, body)
						}
					}
					if when == "while it is built" {
						takes, during = 10*time.Second, func() { change(); during = func() {} }
						body, code, took := open()
						want(body, code)
						if took != takes || builds.Load() != 1 {
							t.Errorf("shown after %s and %d builds", took, builds.Load())
						}
						return
					}
					open()
					synctest.Wait()
					change()
					takes = 20 * time.Second
					body, code, took := open()
					want(body, code)
					if took != tc.wait {
						t.Errorf("shown after %s, want %s", took, tc.wait)
					}
					time.Sleep(takes)
					synctest.Wait()
					body, code, took = open()
					want(body, code)
					if newer := tc.wait > 0; took != 0 || (builds.Load() == 2) != newer {
						t.Errorf("later: shown after %s, %d builds", took, builds.Load())
					}
				})
			})
		}
	}
}

// What a change hides besides titles is not on a Home either that was being built just then
// while somebody waited: Live TV that the owner no longer offers to apps, a channel or a
// collection that is not this viewer's any more. A row that an AI model named is left out,
// because nobody can tell what it names. All the rest is there.
func TestHomeUnderWayLacksWhatWasTakenAway(t *testing.T) {
	franchise := core.CollectionKey(8092)
	airing := fixedNow.Add(-time.Hour)
	for name, tc := range map[string]struct {
		change func(*onNowLineup, *fakeCollections)
		gone   string
	}{
		"nothing":      {func(*onNowLineup, *fakeCollections) {}, ""},
		"all channels": {func(live *onNowLineup, _ *fakeCollections) { live.channels = nil }, "News."},
		"one channel":  {func(live *onNowLineup, _ *fakeCollections) { live.channels = []string{"two"} }, "News."},
		"a collection": {func(_ *onNowLineup, cols *fakeCollections) { delete(cols.cols, franchise) }, "Fight Collection"},
	} {
		for _, when := range []string{"while it is built", "after it was built"} {
			t.Run(name+" "+when, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					fresh := frontend.PageFreshness{Config: 1, HomeLook: 1, HomeLimits: 1}
					var catalog batchCatalog
					var cols *fakeCollections
					live := &onNowLineup{channels: []string{"one", "two"}, start: airing}
					f := newFixture(func(d *testServerDeps) {
						catalog = batchCatalog{fakeCatalog: d.Catalog.(*fakeCatalog)}
						d.Catalog = catalog
						cols = d.Collections.(*fakeCollections)
						d.HomeCache = &testHomeCache{Revision: func(context.Context, *core.User) (experience.HomeRevision, error) {
							return experience.HomeRevision{ScopedSectionHubs: true, Viewer: "1.1.1.1.1.1.1.0"}, nil
						}}
					})
					defer f.srv.Close()
					f.srv.setLiveTV(live)
					f.srv.setTestSubscription(true)
					f.srv.mutateHost(func(host *frontend.Host) { host.PageFreshness = func() frontend.PageFreshness { return fresh } })
					catalog.titles[core.MovieKey(1)] = core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Film 1", ContentRating: "G", Released: time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)}
					cols.cols[franchise] = core.Collection{Key: franchise, Title: "Fight Collection", Kind: "franchise", Type: core.TypeMovie, ChildCount: 1}
					change := func() {
						fresh.HomeLimits++
						tc.change(live, cols)
					}
					takes, during := 10*time.Second, func() {}
					open := func() string {
						ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
						defer cancel()
						ctx = withRequest(ctx, &Request{User: &ownerUser, Format: model.JSON})
						w := httptest.NewRecorder()
						f.srv.serveHome(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/hubs/promoted", nil), "hubs/promoted", func(ctx context.Context, _ *http.Request) homeBuild {
							if !wholeHome(ctx) {
								return homeBuild{mc: &model.MediaContainer{}}
							}
							film := func(name string) []model.Metadata {
								return []model.Metadata{{RatingKey: core.MovieKey(1).String(), Title: name}}
							}
							mc := &model.MediaContainer{Hub: []model.Hub{
								{HubIdentifier: "a", Title: "Plain", Metadata: film("Film 1.")},
								{HubIdentifier: "home.llm.dark-nights", Title: "Like that one", Metadata: film("Film 1.")},
								{HubIdentifier: "collection." + franchise.String(), Title: "Fight Collection", Metadata: film("Film 1.")},
								{HubIdentifier: "live", Context: "hub.livetv.onnow", Metadata: []model.Metadata{
									{RatingKey: "channel-1", Title: "News.", LiveChannel: "one", LiveStart: airing.Unix()}, {RatingKey: "channel-2", Title: "No guide.", LiveChannel: "two"}}},
							}}
							time.Sleep(takes)
							during()
							return homeBuild{mc: mc}
						})
						synctest.Wait()
						if w.Code != http.StatusOK {
							t.Fatalf("%d: %s", w.Code, w.Body)
						}
						return w.Body.String()
					}
					if when == "while it is built" {
						during = change
					} else {
						if body := open(); !strings.Contains(body, "Like that one") {
							t.Fatalf("at first: %s", body)
						}
						change()
						takes = time.Minute
					}
					body := open()
					for _, title := range []string{"Plain", "Film 1.", "Fight Collection", "News.", "No guide."} {
						gone := title == tc.gone || name == "all channels" && title == "No guide."
						if strings.Contains(body, title) == gone {
							t.Errorf("%q is there: %t", title, !gone)
						}
					}
					if strings.Contains(body, "Like that one") {
						t.Error("a row that nobody can judge is shown")
					}
				})
			})
		}
	}
}

// During an upgrade no new Home is whole for a long time. After a change of a setting, a
// library or an account an unfinished one takes the place of the last whole one, or every
// opening would have one built again.
func TestUnfinishedHomeIsKeptAfterAChange(t *testing.T) {
	for name, change := range map[string]func(*frontend.PageFreshness){
		"a library":            func(f *frontend.PageFreshness) { f.LibraryRights++ },
		"another account":      func(f *frontend.PageFreshness) { f.AccountAccess++ },
		"somebody's limits":    func(f *frontend.PageFreshness) { f.Safety++ },
		"a setting":            func(f *frontend.PageFreshness) { f.Config++ },
		"how titles are shown": func(f *frontend.PageFreshness) { f.HomeLook++ },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newHomeBuildFixture(t)
				defer h.srv.Close()
				h.fresh.HomeLook = 1
				if name == "a setting" {
					h.fresh.HomeLook = 0
				}
				h.takes = 100 * time.Millisecond
				h.get(t, 15*time.Second)
				change(&h.fresh)
				h.lacks.Store(true)
				h.get(t, 15*time.Second)
				time.Sleep(time.Second)
				for range 3 {
					if got, took := h.get(t, 15*time.Second); got == 0 || took != 0 || h.builds.Load() != 2 {
						t.Errorf("build %d is shown after %s and %d builds", got, took, h.builds.Load())
					}
				}
			})
		})
	}
}
