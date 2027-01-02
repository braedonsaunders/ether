package mediabrowser

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
)

type infuseArchive struct{ *frontendtest.CatchUpLive }

func (a infuseArchive) CatchUpItems(ctx context.Context, v *frontend.Viewer, q frontend.CatchUpQuery) (frontend.CatchUpPage, error) {
	page, err := a.CatchUpLive.CatchUpItems(ctx, v, q)
	if err == nil && q.Search != "" && len(page.Items) == 1 {
		for n := 1; n < 25; n++ {
			item := page.Items[0]
			item.Programme.Item.Title = fmt.Sprintf("News %d", n)
			item.ID = frontend.CatchUpGroupID(frontend.TypeShow, item.Programme.Item.Title)
			if q.Recursive {
				item.Programme.ChannelID = fmt.Sprintf("channel%d", n)
				item.Programme.ID = item.Programme.ChannelID + "-1700000000000"
				item.ID = frontend.CatchUpEpisodeID(item.Programme.ID)
			}
			page.Items = append(page.Items, item)
		}
		page.Total = len(page.Items)
	}
	return page, err
}

func TestInfuseLibraryBeforeCatchUp(t *testing.T) {
	live := infuseArchive{frontendtest.NewCatchUpLive()}
	host := frontend.Host{
		LiveTV: live, Sessions: frontendtest.Sessions{}, Capabilities: frontendtest.Capabilities{},
		Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) {
			return &frontend.Viewer{ID: 1, IsOwner: true}, nil
		}},
		Experience: frontendtest.Experience{SearchFunc: func(_ context.Context, _ *frontend.Viewer, _ frontend.Device, _ string, q frontend.ItemQuery) (frontend.SearchPage, error) {
			page := frontend.Page{Total: 7}
			for n := q.Offset; n < min(7, q.Offset+q.Limit); n++ {
				page.Items = append(page.Items, core.Title{Key: core.MovieKey(int64(90 + n)), Type: core.TypeMovie, Title: fmt.Sprintf("News film %d", n)})
			}
			return frontend.SearchPage{Page: page}, nil
		}},
	}
	h, err := mount(t.Context(), host, "test", "jellyfin")
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, path, client string, out any) {
		t.Helper()
		body := ""
		if method == "POST" {
			body = `{"IsPlayback":true}`
		}
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("X-Emby-Token", "grant")
		r.Header.Set("X-Emby-Client", client)
		w := httptest.NewRecorder()
		h.Handler().ServeHTTP(w, r)
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), out) != nil {
			t.Fatalf("%s: %d %.160s", path, w.Code, w.Body.String())
		}
	}
	type result struct {
		Items []struct {
			ID, Type string
			IsFolder bool
		}
		TotalRecordCount int
	}
	const path = "/Items?searchTerm=News&limit=24&recursive=true&excludeLocationTypes=Virtual"
	var first, next, other result
	request("GET", path, "Infuse-Direct", &first)
	request("GET", path+"&startIndex=24", "Infuse-Direct", &next)
	request("GET", path, "Swiftfin", &other)
	if len(other.Items) != 24 || other.Items[0].Type != "Series" {
		t.Fatal("other Jellyfin clients lost their series results")
	}
	var excluded result
	request("GET", path+"&excludeItemTypes=Episode", "Infuse-Direct", &excluded)
	if excluded.TotalRecordCount != 32 || len(excluded.Items) != 24 {
		t.Fatalf("excluding episodes: %d of %d", len(excluded.Items), excluded.TotalRecordCount)
	}
	series, episodes := 0, 0
	for _, item := range excluded.Items {
		if item.Type == "Series" && item.IsFolder {
			series++
		}
		if item.Type == "Episode" {
			episodes++
		}
	}
	if episodes != 0 || series != 24 {
		t.Fatalf("excluding episodes returned %d episodes and %d series folders", episodes, series)
	}
	if first.TotalRecordCount != 32 || next.TotalRecordCount != 32 || len(first.Items) != 24 || len(next.Items) != 8 {
		t.Fatalf("pages %d/%d and %d/%d", len(first.Items), first.TotalRecordCount, len(next.Items), next.TotalRecordCount)
	}
	seen := map[string]bool{}
	for n, item := range append(first.Items, next.Items...) {
		if seen[item.ID] || item.IsFolder || n < 7 && item.Type != "Movie" || n >= 7 && item.Type != "Episode" {
			t.Fatalf("unexpected item %d: %+v", n, item)
		}
		seen[item.ID] = true
	}
	var info struct {
		MediaSources []struct{ TranscodingURL string }
	}
	request("POST", "/Items/"+first.Items[7].ID+"/PlaybackInfo?IsPlayback=true", "Infuse-Direct", &info)
	if len(info.MediaSources) != 1 || live.Opened.ProgrammeID != live.Item.Programme.ID {
		t.Fatal("search result did not open the airing")
	}
}
