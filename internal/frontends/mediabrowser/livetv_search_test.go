package mediabrowser

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
)

type searchableGuide struct{ frontendtest.LiveTV }

func (searchableGuide) SearchLiveTV(context.Context, *frontend.Viewer, string, int) (frontend.LiveSearchResults, error) {
	start := time.Date(2026, 1, 1, 20, 0, 0, 0, time.UTC)
	programme := func(id, series, episode string) frontend.LiveTVProgramme {
		return frontend.LiveTVProgramme{ID: id, ChannelID: "one", Start: start, End: start.Add(time.Hour),
			Item: frontend.LiveTVItem{Title: series, EpisodeTitle: episode}}
	}
	return frontend.LiveSearchResults{Programmes: []frontend.LiveTVProgramme{
		programme("p1", "Series A", "Gladiator"), programme("p2", "The Gladiators", "Final"), programme("p3", "Series B", "Gladiator"),
	}}, nil
}

// The guide also finds a programme by its episode's name and its description,
// and Jellyfin's apps show it under its series: a search for a film began with
// two series that nobody had typed. One whose own name fits stays in front, and
// all of them stay on the first page.
func TestSearchShowsTheTypedFilmBeforeProgrammesOfAnotherName(t *testing.T) {
	var films []core.Title
	for i := range 8 {
		films = append(films, core.Title{Key: core.MovieKey(int64(90 + i)), Type: core.TypeMovie, Title: fmt.Sprintf("Gladiator %d", i+1), Year: 2000})
	}
	for _, count := range []int{0, 2, 8} {
		testUnnamedProgrammes(t, films[:count])
	}
}

func testUnnamedProgrammes(t *testing.T, films []core.Title) {
	t.Helper()
	// Every page has to be this list, cut.
	want := []string{"The Gladiators"}
	for i, film := range films {
		if i == searchUnnamedAfter {
			want = append(want, "Series A", "Series B")
		}
		want = append(want, film.Title)
	}
	if len(films) <= searchUnnamedAfter {
		want = append(want, "Series A", "Series B")
	}
	host := frontend.Host{
		Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) {
			return &frontend.Viewer{ID: 1}, nil
		}},
		Experience: frontendtest.Experience{SearchFunc: func(_ context.Context, _ *frontend.Viewer, _ frontend.Device, _ string, q frontend.ItemQuery) (frontend.SearchPage, error) {
			from := min(q.Offset, len(films))
			page := frontend.Page{Items: slices.Clone(films[from:min(len(films), from+q.Limit)]), Total: len(films)}
			return frontend.SearchPage{Page: page}, nil
		}},
		LiveTV: searchableGuide{},
	}
	for _, protocol := range []string{"jellyfin", "emby"} {
		var inst frontend.Instance
		var err error
		if protocol == "jellyfin" {
			inst, err = (Jellyfin{MachineID: "test"}).Mount(t.Context(), host)
		} else {
			inst, err = (Emby{MachineID: "test"}).Mount(t.Context(), host)
		}
		if err != nil {
			t.Fatal(err)
		}
		for _, endpoint := range []string{"/Search/Hints?searchTerm=Gladiator", "/Items?Recursive=true&searchTerm=Gladiator"} {
			for _, tc := range []struct {
				query string
				want  []string
				total int
			}{
				{"&Limit=20", want, len(want)},
				{"&Limit=4&StartIndex=0", want[:min(4, len(want))], len(want)},
				{"&Limit=2&StartIndex=1", want[1:3], len(want)},
				{"&Limit=3&StartIndex=5", want[min(5, len(want)):min(8, len(want))], len(want)},
				{"&Limit=4&StartIndex=7", want[min(7, len(want)):min(11, len(want))], len(want)},
				{"&Limit=20&IncludeItemTypes=LiveTvProgram", []string{"The Gladiators", "Series A", "Series B"}, 3},
			} {
				r := httptest.NewRequest(http.MethodGet, endpoint+tc.query, nil)
				r.Header.Set("X-Emby-Token", "grant")
				w := httptest.NewRecorder()
				inst.Handler().ServeHTTP(w, r)
				var answer struct {
					SearchHints, Items []struct{ Name string }
					TotalRecordCount   int
				}
				if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil {
					t.Fatalf("%s %s%s: %d %s", protocol, endpoint, tc.query, w.Code, w.Body)
				}
				var names []string
				for _, item := range append(answer.SearchHints, answer.Items...) {
					names = append(names, item.Name)
				}
				if !slices.Equal(names, tc.want) || answer.TotalRecordCount != tc.total {
					t.Errorf("%s %s%s = %v of %d, want %v of %d", protocol, endpoint, tc.query, names, answer.TotalRecordCount, tc.want, tc.total)
				}
			}
		}
	}
}
