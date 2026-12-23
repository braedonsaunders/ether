package silo

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

type nextUpHome struct {
	resume, next, eligible []frontend.Title
	fail                   bool
	reads                  int
}

func (h *nextUpHome) get(t *testing.T, path string) map[string][]string {
	t.Helper()
	row := func(purpose frontend.RowPurpose, titles []frontend.Title) frontend.Row {
		out := frontend.Row{ID: string(purpose), Purpose: purpose}
		for n := range titles {
			out.Entries = append(out.Entries, frontend.RowEntry{Kind: frontend.RowEntryTitle, Title: &titles[n]})
		}
		return out
	}
	exp := frontendtest.Experience{
		RowsFunc: func(_ context.Context, req frontend.RowRequest) ([]frontend.Row, error) {
			if req.Purpose == frontend.RowNextUp {
				h.reads++
				if h.fail {
					return nil, errors.New("history unavailable")
				}
				return []frontend.Row{row(frontend.RowNextUp, h.eligible[:min(req.Limit, len(h.eligible))])}, nil
			}
			var rows []frontend.Row
			if len(h.resume) > 0 {
				rows = append(rows, row(frontend.RowContinue, h.resume))
			}
			return append(rows, row(frontend.RowNextUp, h.next)), nil
		},
		UserDataFunc: func(context.Context, *frontend.Viewer, []frontend.RatingKey) (map[frontend.RatingKey]frontend.WatchStatus, error) {
			return map[frontend.RatingKey]frontend.WatchStatus{}, nil
		},
	}
	inst, err := (Frontend{MachineID: "test"}).Mount(context.Background(), frontend.Host{Identity: frontendtest.Identity{
		ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return &frontend.Viewer{ID: 5}, nil }}, Experience: exp})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", path, nil)
	r.Header.Set("Authorization", "Bearer grant")
	w := httptest.NewRecorder()
	inst.Handler().ServeHTTP(w, r)
	type section struct {
		Type  string `json:"section_type"`
		Limit int    `json:"item_limit"`
		Total int    `json:"total_count"`
		Items []struct {
			ID string `json:"content_id"`
		} `json:"items"`
	}
	var body struct {
		Sections []section `json:"sections"`
		Included []section `json:"included_sections"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != 200 {
		t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
	}
	if body.Included != nil {
		for n, s := range body.Included {
			if s.Total != body.Sections[n].Limit {
				t.Fatalf("layout says %d cards, section %d: %s", body.Sections[n].Limit, s.Total, w.Body.String())
			}
		}
		body.Sections = body.Included
	}
	out := map[string][]string{}
	for _, s := range body.Sections {
		if s.Limit != len(s.Items) {
			t.Fatalf("counts do not match the cards: %s", w.Body.String())
		}
		for _, item := range s.Items {
			out[s.Type] = append(out[s.Type], item.ID)
		}
	}
	return out
}

func nextUpEpisode(show int64, n int) frontend.Title {
	return frontend.Title{Key: core.EpisodeKey(show, 1, n), Type: "episode", Title: "Episode", Season: 1, Episode: n}
}

func wireIDs(titles ...frontend.Title) []string {
	out := make([]string, len(titles))
	for n, title := range titles {
		out[n] = ids.RatingKeyGUID(title.Key)
	}
	return out
}

func TestNextUpFillsPlacesOfShowsInContinueWatching(t *testing.T) {
	a, b, c, d, e := nextUpEpisode(1, 4), nextUpEpisode(2, 9), nextUpEpisode(3, 1), nextUpEpisode(4, 2), nextUpEpisode(5, 7)
	movie := frontend.Title{Key: core.MovieKey(8), Type: "movie", Title: "Movie"}
	home := &nextUpHome{
		resume: []frontend.Title{nextUpEpisode(1, 3), movie},
		next:   []frontend.Title{a, b, movie},
		// The wider read repeats the show in progress and the kept card.
		eligible: []frontend.Title{a, b, c, d, e},
	}
	for _, path := range []string{"/api/v2/home/sections", "/api/v2/home/layout?include_items=2"} {
		got := home.get(t, path)
		if want := wireIDs(b, c, d); !slices.Equal(got["next_up"], want) {
			t.Fatalf("%s next up = %v, want %v", path, got["next_up"], want)
		}
		if want := wireIDs(home.resume...); !slices.Equal(got["continue_watching"], want) {
			t.Fatalf("%s continue watching = %v, want %v", path, got["continue_watching"], want)
		}
	}

	// Without a repeat there is nothing to fill, and no second read.
	home.reads, home.next = 0, []frontend.Title{b, c}
	if got := home.get(t, "/api/v2/home/sections"); !slices.Equal(got["next_up"], wireIDs(b, c)) || home.reads != 0 {
		t.Fatalf("untouched row = %v after %d reads", got["next_up"], home.reads)
	}

	// A failed read leaves the row short instead of failing Home.
	home.next, home.fail = []frontend.Title{a, b}, true
	if got := home.get(t, "/api/v2/home/sections"); !slices.Equal(got["next_up"], wireIDs(b)) {
		t.Fatalf("row after a failed read = %v", got["next_up"])
	}
}

func TestShowReturnsToNextUpWhenItLeavesContinueWatching(t *testing.T) {
	next, other := nextUpEpisode(1, 4), nextUpEpisode(2, 9)
	home := &nextUpHome{resume: []frontend.Title{nextUpEpisode(1, 3)}, next: []frontend.Title{next, other}, eligible: []frontend.Title{other}}
	if got := home.get(t, "/api/v2/home/sections"); !slices.Equal(got["next_up"], wireIDs(other)) {
		t.Fatalf("while in progress: %v", got["next_up"])
	}
	home.resume = nil
	if got := home.get(t, "/api/v2/home/sections"); !slices.Equal(got["next_up"], wireIDs(next, other)) {
		t.Fatalf("after leaving Continue Watching: %v", got["next_up"])
	}
}

// A show beyond the Continue Watching cards of the page keeps its Next Up card.
func TestNextUpKeepsShowsTheContinueRowCutsOff(t *testing.T) {
	first, second := nextUpEpisode(1, 3), nextUpEpisode(2, 3)
	home := &nextUpHome{resume: []frontend.Title{first, second}, next: []frontend.Title{nextUpEpisode(2, 4)}}
	got := home.get(t, "/api/v2/home/layout?include_items=2&item_limit=1")
	if !slices.Equal(got["continue_watching"], wireIDs(first)) || !slices.Equal(got["next_up"], wireIDs(nextUpEpisode(2, 4))) {
		t.Fatalf("rows = %v", got)
	}
}
