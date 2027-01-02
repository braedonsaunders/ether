package plex

import (
	"context"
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
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

// slowCatalog takes this long for each question about titles.
type slowCatalog struct {
	batchCatalog
	takes  *time.Duration
	asking *atomic.Int32
	asked  *[]core.RatingKey
}

func (c slowCatalog) CachedGetMany(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
	c.asking.Add(1)
	defer c.asking.Add(-1)
	*c.asked = append(*c.asked, keys...)
	select {
	case <-time.After(*c.takes):
		return c.batchCatalog.CachedGetMany(ctx, keys)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Right after a start on a slow disk the saved Home can't be read through in time. The
// request gets the rows that were, in their order, and the whole Home is there afterwards:
// then only the others are asked for. No new one is built beside that.
// Without any there is no Home, and not an empty one.
func TestSavedHomeOnASlowDisk(t *testing.T) {
	viewer := frontend.User{ID: 3, Username: "friend", MaxContentRating: "PG"}
	for _, tc := range []struct {
		name   string
		takes  time.Duration
		gone   int64 // a film that is not there any more
		rows   string
		within time.Duration
		change func(h *homeBuildFixture, e *homeEntry)
	}{
		{"in time", time.Second, 0, "1 2 3 4 5 6 7", 4 * time.Second, nil},
		{"in time, one film is gone", time.Second, 2, "1 3 4 5 6 7", 4 * time.Second, nil},
		{"not all in time", 5 * time.Second, 0, "1 2 3 4", 13 * time.Second, nil},
		{"only the first in time", 9 * time.Second, 0, "1", 13 * time.Second, nil},
		{"not all in time, one film is gone", 5 * time.Second, 2, "1 3 4", 13 * time.Second, nil},
		{"not all in time, a film in a row's name is gone", 5 * time.Second, 20, "2 3 4", 13 * time.Second, nil},
		{"not all in time, the owner took a row off", 5 * time.Second, 0, "1 3 4", 13 * time.Second, func(h *homeBuildFixture, e *homeEntry) {
			h.fresh.Layout++
			e.savedLayout, e.layoutRows = "layout", map[string]string{}
			for _, id := range e.rows {
				e.layoutRows[id] = "as it was"
			}
			h.srv.mutateHost(func(host *frontend.Host) {
				host.ShownRows = func(ctx context.Context, _ *frontend.Viewer, ids []string) (map[string]string, string) {
					names := map[string]string{}
					for _, id := range ids {
						if ctx.Err() == nil && id != "row.2" {
							names[id] = "as it was"
						}
					}
					return names, "another"
				}
			})
		}},
		{"not all in time, nor what is on a channel", 5 * time.Second, 0, "1 3 4", 13 * time.Second, func(_ *homeBuildFixture, e *homeEntry) {
			e.shows.live = []homeAiring{{channel: "news", row: "row.2"}}
		}},
		{"not all in time, and meanwhile the viewer may see less", 5 * time.Second, 0, "", 15 * time.Second, func(h *homeBuildFixture, _ *homeEntry) {
			time.AfterFunc(7*time.Second, func() {
				h.mu.Lock()
				defer h.mu.Unlock()
				h.fresh.Grants++
			})
		}},
		{"none in time", time.Minute, 0, "", 15 * time.Second, nil},
	} {
		for _, format := range []model.Format{model.JSON, model.XML} {
			t.Run(fmt.Sprint(tc.name, " ", format), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					var takes, builds time.Duration
					var asking atomic.Int32
					var later atomic.Bool
					var asked []core.RatingKey
					h := newHomeBuildFixture(t, func(d *testServerDeps) {
						d.Catalog = slowCatalog{d.Catalog.(batchCatalog), &takes, &asking, &asked}
					})
					defer h.srv.Close()
					film := h.catalog.titles[core.MovieKey(1)]
					for _, id := range []int64{1, 2, 3, 4, 5, 6, 7, 20} {
						film.Key = core.MovieKey(id)
						h.catalog.titles[film.Key] = film
					}
					get := func() (rows string, w *httptest.ResponseRecorder, took time.Duration) {
						ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
						defer cancel()
						ctx = withRequest(ctx, &Request{User: &viewer, Format: format, Product: "Plex for Apple TV", Platform: "tvOS"})
						asked := time.Now()
						w = httptest.NewRecorder()
						h.srv.serveHome(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/hubs/promoted?count=12", nil), "hubs/promoted", func(ctx context.Context, _ *http.Request) homeBuild {
							if asking.Load() > 0 && !later.Load() {
								t.Error("a new one is begun while the saved one is read")
							}
							select {
							case <-time.After(builds):
							case <-ctx.Done():
								return homeBuild{err: ctx.Err()}
							}
							mc := &model.MediaContainer{Size: 7}
							for id := int64(1); id <= 7; id++ {
								row := model.Hub{HubIdentifier: fmt.Sprintf("row.%d", id), Title: "Row", Metadata: []model.Metadata{{RatingKey: core.MovieKey(id).String(), Title: "Film"}}}
								if id == 1 {
									row.HubIdentifier += "." + core.MovieKey(20).String()
								}
								mc.Hub = append(mc.Hub, row)
							}
							return homeBuild{mc: mc}
						})
						took = time.Since(asked)
						if w.Body.Len() == 0 {
							return "", w, took
						}
						all, err := encodedRows(w.Body.Bytes(), format)
						if err != nil {
							t.Fatalf("%v: %s", err, w.Body)
						}
						var ids []string
						for _, row := range all {
							ids = append(ids, strings.Split(row.id, ".")[1])
						}
						return strings.Join(ids, " "), w, took
					}
					if rows, w, _ := get(); rows != "1 2 3 4 5 6 7" {
						t.Fatalf("before the start: %q: %s", rows, w.Body)
					}
					c := h.srv.homeCache()
					c.mu.Lock()
					for _, e := range c.entries {
						e.saved, e.opened, e.hard.titles = true, &homeOpened{}, "saved"
						if tc.change != nil {
							tc.change(h, e)
						}
					}
					c.mu.Unlock()
					delete(h.catalog.titles, core.MovieKey(tc.gone))
					takes, builds = tc.takes, time.Minute
					rows, w, took := get()
					if rows != tc.rows || took > tc.within || rows == "" && w.Body.Len() > 0 {
						t.Errorf("rows %q after %s: %s", rows, took, w.Body)
					}
					short := tc.takes > time.Second && tc.rows != ""
					if (w.Header().Get("X-Ether-Home-Partial") != "") != short || short && w.Header().Get("Cache-Control") != "no-store" {
						t.Errorf("headers %v", w.Header())
					}
					if tc.change != nil {
						return
					}
					later.Store(true)
					if short { // opened again while it is as slow: what is known comes soon
						if again, w, took := get(); again != tc.rows || took != homeStoredTime || w.Header().Get("X-Ether-Home-Partial") == "" {
							t.Errorf("opened again: rows %q after %s", again, took)
						}
					}
					// It is still the whole one that is asked for again.
					takes, asked = 0, nil
					want := "1 2 3 4 5 6 7"
					switch tc.gone {
					case 2:
						want = "1 3 4 5 6 7"
					case 20:
						want = "2 3 4 5 6 7"
					}
					if rows, _, _ := get(); rows != want {
						t.Errorf("then rows %q", rows)
					}
					if tc.rows != "" && slices.Contains(asked, core.MovieKey(1)) || short && !slices.Contains(asked, core.MovieKey(7)) {
						t.Errorf("then asked for %v", asked)
					}
				})
			})
		}
	}
}
