package mediabrowser

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

// Swiftfin asks for a season episode list with the SEASON id in the path:
// /Shows/{seasonId}/Episodes?seasonId={seasonId}. Jellyfin answers from
// SeasonId and ignores the path id, so Ether must too.
func TestJellyfinEpisodesSeasonIDInPath(t *testing.T) {
	showKey := core.ShowKey(2316)
	seasonKey := core.SeasonKey(2316, 3)
	season := frontend.Title{Key: seasonKey, Type: "season", Title: "Season 3", ShowKey: showKey, Season: 3}
	ep := frontend.Title{Key: core.EpisodeKey(2316, 3, 1), Type: "episode", Title: "Gay Witch Hunt", ShowKey: showKey, ParentKey: seasonKey, Season: 3, Episode: 1}
	exp := frontendtest.Experience{
		ItemFunc: func(_ context.Context, r frontend.ItemRequest) (frontend.ItemDetail, error) {
			switch r.Key {
			case seasonKey:
				return frontend.ItemDetail{Title: season}, nil
			case showKey:
				return frontend.ItemDetail{Title: frontend.Title{Key: showKey, Type: "show", Title: "The Office"}}, nil
			}
			return frontend.ItemDetail{}, core.ErrNotFound
		},
		ChildrenFunc: func(_ context.Context, _ *frontend.Viewer, _ frontend.Device, key frontend.RatingKey, q frontend.ItemQuery) (core.Page, error) {
			if q.Season != nil && *q.Season == 3 {
				return core.Page{Items: []frontend.Title{ep}, Total: 1}, nil
			}
			return core.Page{}, nil
		},
	}
	inst, err := (Jellyfin{MachineID: "season-path"}).Mount(t.Context(), frontend.Host{
		Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) {
			return &frontend.Viewer{ID: 1}, nil
		}},
		Experience: exp,
		Themes:     &themeCache{},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inst.Close(context.Background()) })
	sid := ids.RatingKeyGUID(seasonKey)
	for name, c := range map[string]struct {
		path string
		want int
	}{
		"show in path":         {"/Shows/" + ids.RatingKeyGUID(showKey) + "/Episodes?seasonId=" + sid, 1},
		"season in path":       {"/Shows/" + sid + "/Episodes?seasonId=" + sid, 1},
		"other show in path":   {"/Shows/" + ids.RatingKeyGUID(core.ShowKey(1396)) + "/Episodes?seasonId=" + sid, 0},
		"other season in path": {"/Shows/" + ids.RatingKeyGUID(core.SeasonKey(2316, 2)) + "/Episodes?seasonId=" + sid, 0},
	} {
		t.Run(name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, c.path, nil)
			r.Header.Set("Authorization", `MediaBrowser Client="Swiftfin", Device="Apple TV", DeviceId="atv", Version="1.0", Token="grant"`)
			w := httptest.NewRecorder()
			inst.Handler().ServeHTTP(w, r)
			var body struct{ TotalRecordCount int }
			_ = json.Unmarshal(w.Body.Bytes(), &body)
			if w.Code != 200 || body.TotalRecordCount != c.want {
				t.Fatalf("got %d total=%d body=%s", w.Code, body.TotalRecordCount, w.Body.String())
			}
		})
	}
}
