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
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

// On a slow disk the first Home reads what the page will show: its rows in their order,
// and one more for each that has nothing to show.
func TestFirstHomeOnASlowDiskPaintsTheRowsOfThePage(t *testing.T) {
	picks := []string{"row7", "row2", "row9", "row4", "row0", "row8", "row5"}
	for _, tc := range []struct {
		name  string
		empty string
		first bool
		want  string
	}{
		{"only the shown ones", "", true, "home.continue row7 row2 row9 row4 row0 row8 row5"},
		{"one is empty", "row9", true, "home.continue row7 row2 row9 row4 row0 row8 row5 row1"},
		{"an older one is there", "", false, "home.continue row0 row1 row2 row3 row4 row5 row6 row7 row8 row9"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFixture(func(d *testServerDeps) {
					d.Recommender = presentLayout{fakeRecommender: &fakeRecommender{}, order: picks, stamp: "page"}
				})
				defer f.srv.Close()
				film := func(id int) []frontend.Title {
					return []frontend.Title{{Key: core.MovieKey(int64(id)), Type: core.TypeMovie}}
				}
				pr := &Request{User: &ownerUser}
				steps := &homeSteps{c: newHomeCache(), work: &homeWork{waiting: 1, first: tc.first}, started: time.Now(), end: time.Now().Add(homeCutAfter)}
				ctx := context.WithValue(withRequest(t.Context(), pr), homeStepsKey{}, steps)
				places := []homePagePlace{{"home.continue", -1, "home.continue"}}
				hubs := []frontend.Hub{{ID: "home.continue", Items: film(0)}}
				for i := range 10 {
					id := fmt.Sprint("row", i)
					places = append(places, homePagePlace{id, i, id})
					hubs = append(hubs, frontend.Hub{ID: id, Items: film(i)})
				}
				if _, front := f.srv.homeFront(ctx, pr, 12, places, hubs); front {
					t.Error("a quick build reads less than the whole page")
				}
				time.Sleep(time.Second)
				places, front := f.srv.homeFront(ctx, pr, 12, places, hubs)
				if front != tc.first {
					t.Errorf("the short form: %t", front)
				}
				var order []string
				f.srv.paintHomeRows(ctx, pr, 0, make([]hubRender, len(places)), homeRowGroups(ctx, places), func(_ context.Context, i int) hubRender {
					order = append(order, places[i].row)
					return hubRender{paint: func(context.Context) model.Hub {
						if places[i].row == tc.empty {
							return model.Hub{}
						}
						return model.Hub{HubIdentifier: places[i].row}
					}}
				})
				if got := strings.Join(order, " "); got != tc.want {
					t.Errorf("painted %s, want %s", got, tc.want)
				}
			})
		})
	}
}

// The short form goes out as soon as it is there, marked, and is not kept. The whole page
// is made behind it for the next opening.
func TestFirstHomeOnASlowDiskGoesOutAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHomeBuildFixture(t)
		defer h.srv.Close()
		get := func() (string, bool, time.Duration) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			ctx = withRequest(ctx, &Request{User: h.user, Format: model.JSON, Product: "Plex for Apple TV", Platform: "tvOS"})
			w, start := httptest.NewRecorder(), time.Now()
			h.srv.serveHome(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/hubs/promoted?count=12", nil), "hubs/promoted", func(ctx context.Context, _ *http.Request) homeBuild {
				title, takes := "Whole", 20*time.Second
				time.Sleep(time.Second) // its candidates
				if _, front := h.srv.homeFront(ctx, FromContext(ctx), 12, nil, nil); front {
					title, takes = "Short", 6*time.Second
				}
				time.Sleep(takes)
				return homeBuild{mc: &model.MediaContainer{Hub: []model.Hub{{HubIdentifier: "row", Metadata: []model.Metadata{{RatingKey: core.MovieKey(1).String(), Title: title}}}}}}
			})
			took := time.Since(start)
			for _, title := range []string{"Whole", "Short"} {
				if strings.Contains(w.Body.String(), title) {
					return title, w.Header().Get("X-Ether-Home-Partial") != "", took
				}
			}
			return "", false, took
		}
		if got, marked, took := get(); got != "Short" || !marked || took != 7*time.Second {
			t.Fatalf("first: %q after %s, marked %t", got, took, marked)
		}
		time.Sleep(30 * time.Second)
		if got, marked, took := get(); got != "Whole" || marked || took != 0 {
			t.Fatalf("second: %q after %s, marked %t", got, took, marked)
		}
	})
}

// slowGUIDs reads proofs from a disk that needs this long for them.
type slowGUIDs struct {
	frontend.LibraryGUIDs
	takes time.Duration
	asked int
}

func (s *slowGUIDs) CachedMany(_ context.Context, keys []frontend.RatingKey) map[frontend.RatingKey]string {
	s.asked += len(keys)
	time.Sleep(s.takes)
	return nil
}

// The candidates can be in memory from a search just before, while their cards are not.
func TestFirstHomeSeesASlowDiskByItsCards(t *testing.T) {
	for _, tc := range []struct {
		takes time.Duration
		front bool
	}{{20 * time.Millisecond, false}, {time.Second, true}} {
		synctest.Test(t, func(t *testing.T) {
			f := newFixture()
			defer f.srv.Close()
			guids := &slowGUIDs{takes: tc.takes}
			f.srv.setPlexGUID(guids)
			pr := &Request{User: &ownerUser}
			steps := &homeSteps{c: newHomeCache(), work: &homeWork{waiting: 1, first: true}, started: time.Now(), end: time.Now().Add(homeCutAfter)}
			ctx := context.WithValue(withRequest(t.Context(), pr), homeStepsKey{}, steps)
			places := []homePagePlace{{"row", 0, "row"}}
			hubs := []frontend.Hub{{ID: "row"}}
			for i := range int64(50) {
				hubs[0].Items = append(hubs[0].Items, frontend.Title{Key: core.MovieKey(i), Type: core.TypeMovie})
			}
			if _, front := f.srv.homeFront(ctx, pr, 12, places, hubs); front != tc.front || guids.asked != 12 {
				t.Errorf("after %s for %d cards: the short form %t", tc.takes, guids.asked, front)
			}
		})
	}
}

// A viewer with limits may see few of the first cards of a row, or none. The next ones are
// asked for then, and only for that row.
func TestFirstHomeOnASlowDiskLooksFurtherForAViewerWithLimits(t *testing.T) {
	kid := frontend.User{ID: 3, Username: "kid", MaxContentRating: "PG"}
	for _, tc := range []struct {
		name      string
		forbidden int // the first ones of the row
		shown     int
		asked     int // of the fifty
	}{
		{"none", 0, 12, 16},
		{"some", 8, 8, 16},
		{"14 of the first 16", 14, 12, 32},
		{"all of the first 16", 16, 12, 32},
		{"all but the last", 49, 1, 50},
		{"all", 50, 0, 50},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var catalog batchCatalog
				f := newFixture(func(d *testServerDeps) {
					catalog = batchCatalog{d.Catalog.(*fakeCatalog), nil, nil, nil}
					d.Catalog = catalog
				})
				defer f.srv.Close()
				hub := frontend.Hub{ID: "row", Title: "Row", Type: core.TypeMovie}
				for i := range 50 {
					rating := "G"
					if i < tc.forbidden {
						rating = "R"
					}
					title := core.Title{Key: core.MovieKey(int64(i + 1)), Type: core.TypeMovie, Title: "Film", ContentRating: rating, Released: time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)}
					catalog.titles[title.Key] = title
					hub.Items = append(hub.Items, title)
				}
				pr := &Request{User: &kid, Format: model.JSON}
				steps := &homeSteps{c: newHomeCache(), work: &homeWork{waiting: 1, first: true}, started: time.Now(), end: time.Now().Add(homeCutAfter), shown: 1}
				steps.front.Store(true)
				ctx := context.WithValue(withRequest(t.Context(), pr), homePluginReadKey{}, &atomic.Bool{})
				ctx = context.WithValue(ctx, homeStepsKey{}, steps)
				places, asked := []homePagePlace{{"row", 0, "row"}}, 0
				rows := f.srv.paintHomeRows(ctx, pr, 0, make([]hubRender, 1), homeRowGroups(ctx, places), func(ctx context.Context, _ int) hubRender {
					return homeFrontPage(ctx, hub, 12, 12+homeFrontSpare, func(ctx context.Context, h frontend.Hub, spare int) hubRender {
						asked = len(h.Items)
						return f.srv.prepareHomeHub(ctx, pr, hubSpec{Hub: h}, hubCtx{visible: 12, spare: spare}, f.srv.visibilityCtx(ctx))
					})
				})
				if len(rows[0].Metadata) != tc.shown || asked != tc.asked {
					t.Errorf("%d cards after asking for %d, want %d after %d", len(rows[0].Metadata), asked, tc.shown, tc.asked)
				}
				if tc.shown == 12 && !rows[0].More {
					t.Error("the app isn't told that there are more")
				}
				for _, card := range rows[0].Metadata {
					if card.ContentRating != "G" {
						t.Errorf("a card rated %s", card.ContentRating)
					}
				}
			})
		})
	}
}

// The first row is made ready alone, so that it goes out however slow the disk is. The
// others come three at a time, and what isn't ready in time is left out.
func TestFirstHomeOnAVerySlowDiskShowsWhatIsReady(t *testing.T) {
	for _, tc := range []struct {
		each time.Duration // to make one row ready
		want string
	}{
		{time.Second, "continue row0 row1 row2 row3 row4 row5 row6 row7"},
		{2500 * time.Millisecond, "continue row0 row1 row2"},
		{4 * time.Second, "continue"},
		{12 * time.Second, "continue"},
	} {
		t.Run(tc.each.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFixture()
				defer f.srv.Close()
				pr := &Request{User: &ownerUser}
				start := time.Now()
				steps := &homeSteps{c: newHomeCache(), work: &homeWork{waiting: 1, first: true}, started: start, end: start.Add(homeCutAfter), shown: 9}
				steps.front.Store(true)
				ctx := context.WithValue(withRequest(t.Context(), pr), homePluginReadKey{}, &atomic.Bool{})
				ctx = context.WithValue(ctx, homeStepsKey{}, steps)
				places := []homePagePlace{{"continue", -1, "home.continue"}}
				for i := range 8 {
					id := fmt.Sprint("row", i)
					places = append(places, homePagePlace{id, i, id})
				}
				rows := f.srv.paintHomeRows(ctx, pr, 0, make([]hubRender, len(places)), homeRowGroups(ctx, places), func(ctx context.Context, i int) hubRender {
					select {
					case <-time.After(tc.each):
					case <-ctx.Done():
					}
					return hubRender{paint: func(context.Context) model.Hub { return model.Hub{HubIdentifier: places[i].row} }}
				})
				var got []string
				for _, row := range rows {
					if row.HubIdentifier != "" {
						got = append(got, row.HubIdentifier)
					}
				}
				if shown, took := strings.Join(got, " "), time.Since(start); shown != tc.want || took > homeCutAfter+time.Second {
					t.Errorf("%s after %s, want %s", shown, took, tc.want)
				}
			})
		})
	}
}
