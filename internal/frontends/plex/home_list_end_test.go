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
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

// silentRecommender has one row. It takes its time, and never answers once it is silent.
type silentRecommender struct {
	fakeRecommender
	silent atomic.Bool
	takes  time.Duration
	asked  func()
	recent atomic.Bool // what was added last is silent, too
	layout string      // of a server whose rows are arranged
}

func (r *silentRecommender) ViewerHomeLayoutStamp() string { return r.layout }

func (r *silentRecommender) HomeHubs(ctx context.Context, _ *core.User, _ int) ([]core.Hub, error) {
	if r.asked != nil {
		r.asked()
	}
	if r.silent.Load() {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	select {
	case <-time.After(r.takes):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return []core.Hub{{ID: "home.picks", Title: "Picks", Type: core.TypeMovie, Promoted: true, Items: []core.Title{alien}}}, nil
}

func (r *silentRecommender) SectionHubs(ctx context.Context, u *core.User, _ core.MediaType, n int) ([]core.Hub, error) {
	return r.HomeHubs(ctx, u, n)
}

// silentCatalog never answers what was added last, once it is silent.
type silentCatalog struct {
	*fakeCatalog
	silent *atomic.Bool
}

func (c silentCatalog) Browse(ctx context.Context, q core.BrowseQuery) (core.Page, error) {
	if c.silent.Load() && q.Sort == core.SortAdded {
		<-ctx.Done()
		return core.Page{}, ctx.Err()
	}
	return c.fakeCatalog.Browse(ctx, q)
}

// silentHome is a server whose people have all begun a film.
func silentHome(people ...*core.User) (*fixture, *silentRecommender, *atomic.Pointer[experience.HomeRevision]) {
	source, rev := &silentRecommender{}, &atomic.Pointer[experience.HomeRevision]{}
	rev.Store(&experience.HomeRevision{})
	f := newFixture(func(d *testServerDeps) {
		d.Recommender, d.Catalog = source, silentCatalog{d.Catalog.(*fakeCatalog), &source.recent}
		d.HomeCache = &testHomeCache{Revision: func(context.Context, *core.User) (experience.HomeRevision, error) { return *rev.Load(), nil }}
	})
	for _, u := range people {
		f.state.set(u.ID, core.WatchStatus{Key: fightClub.Key, ViewOffset: time.Hour, Duration: 2 * time.Hour, LastViewedAt: fixedNow})
	}
	return f, source, rev
}

// openHome asks as an app that gives up after fifteen seconds.
func openHome(t *testing.T, f *fixture, u *core.User, path string, product ...string) (*httptest.ResponseRecorder, time.Duration) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	ctx = withRequest(ctx, &Request{User: u, Format: model.JSON, Product: append(product, "Plex Web")[0], Platform: "Chrome"})
	w, start := httptest.NewRecorder(), time.Now()
	f.srv.homeHubs(w, httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil), strings.Contains(path, "promoted"))
	return w, time.Since(start)
}

// The source of the rows never answers. Whoever asks gets Continue Watching before their app
// gives up, and it is never taken for the whole screen.
func TestHomeOfASourceThatNeverAnswers(t *testing.T) {
	for _, layout := range []string{"", "arranged"} {
		for _, path := range []string{"/hubs/promoted?count=12", "/hubs/promoted?count=12&contentDirectoryID=1,2", "/hubs?count=12"} {
			for _, recent := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s%s,%t", layout, path, recent), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						f, source, _ := silentHome(&ownerUser)
						defer f.srv.Close()
						source.layout = layout
						source.silent.Store(true)
						source.recent.Store(recent)
						w, took := openHome(t, f, &ownerUser, path)
						if !strings.Contains(w.Body.String(), fightClub.Title) || w.Header().Get("X-Ether-Home-Partial") == "" || w.Header().Get("Cache-Control") != "no-store" {
							t.Errorf("%d after %s: %s", w.Code, took, fmt.Sprintf("%.300s", w.Body))
						}
						if n := len(f.srv.homeCache().entries); n != 0 {
							t.Errorf("%d screens were kept", n)
						}
					})
				})
			}
		}
	}
}

// Without anything else to show the list of the rows is not cut: somebody who has begun
// nothing yet, a TV that asks for Continue Watching elsewhere, and who names other rows.
func TestTheListHasItsTimeWhenItIsAll(t *testing.T) {
	for _, path := range []string{"/hubs/promoted?count=12", "/hubs/promoted?count=12&contentDirectoryID=1"} {
		for product, begun := range map[string][]*core.User{"Plex Web": nil, "Plex for Android (TV)": {&ownerUser}, "Plex for Fire TV": {&ownerUser}, "Plex for iOS": {&ownerUser}} {
			path := path
			if product == "Plex for iOS" {
				path += "&identifier=home.picks"
			}
			t.Run(product+path, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					f, source, _ := silentHome(begun...)
					defer f.srv.Close()
					source.layout = "arranged"
					source.takes = 11 * time.Second
					w, took := openHome(t, f, &ownerUser, path, product)
					if !strings.Contains(w.Body.String(), alien.Title) {
						t.Errorf("%d after %s: %.300s", w.Code, took, w.Body)
					}
				})
			})
		}
	}
}

// Whoever has a whole Home from before gets that one, not a part of the new one.
func TestStoredHomeBeforeAPartOfOne(t *testing.T) {
	const path = "/hubs/promoted?count=12"
	synctest.Test(t, func(t *testing.T) {
		f, source, rev := silentHome(&ownerUser)
		defer f.srv.Close()
		if w, _ := openHome(t, f, &ownerUser, path); !strings.Contains(w.Body.String(), alien.Title) || w.Header().Get("X-Ether-Home-Partial") != "" {
			t.Fatalf("the first one: %d %.300s", w.Code, w.Body)
		}
		source.silent.Store(true)
		rev.Store(&experience.HomeRevision{Ranking: "changed"})
		w, took := openHome(t, f, &ownerUser, path)
		if body := w.Body.String(); !strings.Contains(body, alien.Title) || !strings.Contains(body, fightClub.Title) || w.Header().Get("X-Ether-Home-Partial") != "" {
			t.Errorf("%d after %s: %.300s", w.Code, took, body)
		}
	})
}

// The builds that wait for a silent source hold every place. Whoever stands behind them
// still gets Continue Watching before their app gives up.
func TestWhoStandsBehindASilentSourceIsShownSomething(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var users []*core.User
		for id := range int64(2 * homeBuildSlots) {
			users = append(users, &core.User{ID: 100 + id, IsOwner: true})
		}
		f, source, _ := silentHome(users...)
		defer f.srv.Close()
		source.silent.Store(true)
		var people sync.WaitGroup
		for _, u := range users {
			people.Go(func() {
				if w, took := openHome(t, f, u, "/hubs/promoted?count=12"); !strings.Contains(w.Body.String(), fightClub.Title) {
					t.Errorf("person %d: %d after %s: %.200s", u.ID, w.Code, took, w.Body)
				}
			})
			time.Sleep(time.Millisecond)
		}
		people.Wait()
	})
}
