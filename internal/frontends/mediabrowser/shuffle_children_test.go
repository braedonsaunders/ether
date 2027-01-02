package mediabrowser

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

// Shuffle on a show or season asks for its episodes with SortBy=Random and
// plays them in the order returned. Every episode can come first, pages of one
// shuffle do not repeat a title, and each press draws a new order.
func TestShuffleOrdersEpisodesRandomly(t *testing.T) {
	const total = 456
	show, season := core.ShowKey(42), core.SeasonKey(42, 1)
	var episodes []frontend.Title
	for n := 1; n <= total; n++ {
		episodes = append(episodes, frontend.Title{Key: core.EpisodeKey(42, 1, n), Type: frontend.TypeEpisode, Title: "Episode", ShowKey: show, Season: 1, Episode: n})
	}
	inst := mountJellyfinViewer(t, frontendtest.Experience{
		ItemFunc: func(_ context.Context, req frontend.ItemRequest) (frontend.ItemDetail, error) {
			switch req.Key {
			case show:
				return frontend.ItemDetail{Title: frontend.Title{Key: show, Type: frontend.TypeShow, Title: "Show"}}, nil
			case season:
				return frontend.ItemDetail{Title: frontend.Title{Key: season, Type: frontend.TypeSeason, ShowKey: show, Season: 1}}, nil
			}
			return frontend.ItemDetail{}, frontend.ErrNotFound
		},
		ChildrenFunc: func(_ context.Context, _ *frontend.Viewer, _ frontend.Device, _ frontend.RatingKey, q frontend.ItemQuery) (core.Page, error) {
			start := min(q.Offset, total)
			end := total
			if q.Limit > 0 {
				end = min(start+q.Limit, total)
			}
			return core.Page{Items: slices.Clone(episodes[start:end]), Total: total}, nil
		},
	}, frontend.Viewer{ID: 1, IsOwner: true})
	get := func(path string) []int {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("X-Emby-Token", "grant")
		inst.Handler().ServeHTTP(rec, req)
		var body struct {
			Items            []struct{ IndexNumber int }
			TotalRecordCount int
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusOK || body.TotalRecordCount != total {
			t.Fatalf("%s: status %d, total %d, %v", path, rec.Code, body.TotalRecordCount, err)
		}
		out := []int{}
		for _, item := range body.Items {
			out = append(out, item.IndexNumber)
		}
		return out
	}
	showID, seasonID := ids.RatingKeyGUID(show), ids.RatingKeyGUID(season)
	for name, path := range map[string]string{
		"show":           "/Shows/" + showID + "/Episodes?SortBy=Random",
		"season":         "/Shows/" + showID + "/Episodes?SeasonId=" + seasonID + "&SortBy=Random",
		"show children":  "/Items?ParentId=" + showID + "&Recursive=true&IncludeItemTypes=Episode&SortBy=Random",
		"season folder":  "/Items?ParentId=" + seasonID + "&SortBy=Random",
		"second sorting": "/Shows/" + showID + "/Episodes?SortBy=Random,SortName",
	} {
		t.Run(name, func(t *testing.T) {
			first := get(path + "&Limit=100")
			if len(first) != 100 || slices.IsSorted(first) {
				t.Fatalf("shuffle returned %d episodes in order", len(first))
			}
			if slices.Max(first) <= 100 {
				t.Fatal("shuffle only drew from the first page of episodes")
			}
			seen := map[int]bool{}
			for start := 100; start < total; start += 100 {
				first = append(first, get(path+"&Limit=100&StartIndex="+strconv.Itoa(start))...)
			}
			for _, n := range first {
				if seen[n] {
					t.Fatalf("episode %d is listed twice in one shuffle", n)
				}
				seen[n] = true
			}
			if len(seen) != total {
				t.Fatalf("one shuffle listed %d of %d episodes", len(seen), total)
			}
			if again := get(path + "&Limit=100"); slices.Equal(again, first[:100]) {
				t.Fatal("a second shuffle repeats the first")
			}
		})
	}
	if plain := get("/Shows/" + showID + "/Episodes?Limit=100"); !slices.IsSorted(plain) {
		t.Fatal("an unsorted episode list lost its order")
	}
}

// Entry ids move with their playlist rows, which can repeat a title.
func TestShuffleKeepsPlaylistEntriesWithTheirTitles(t *testing.T) {
	order := []int{2, 0, 1}
	if got := pickShuffled([]int64{10, 11, 12}, order); !slices.Equal(got, []int64{12, 10, 11}) {
		t.Fatal(got)
	}
	if got := pickShuffled([]int64(nil), order); got != nil {
		t.Fatal(got)
	}
}
