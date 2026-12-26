package plex

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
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
					d.Recommender = presentLayout{fakeRecommender: &fakeRecommender{}, order: picks}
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
				if homeFront(ctx) {
					t.Error("a quick build reads less than the whole page")
				}
				time.Sleep(time.Second)
				if homeFront(ctx) != tc.first {
					t.Errorf("the short form: %t", !tc.first)
				}
				if tc.first {
					places = f.srv.homeFrontOrder(ctx, pr, 12, places, hubs)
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
				if homeFront(ctx) {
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
