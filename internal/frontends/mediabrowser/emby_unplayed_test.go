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

// An Emby series carries the same unwatched count as a Jellyfin one, and says
// it is played once nothing is left. With no stored episodes it says neither.
func TestEmbySeriesWatchState(t *testing.T) {
	show := core.ShowKey(42)
	first, second := core.EpisodeKey(42, 1, 1), core.EpisodeKey(42, 1, 2)
	for name, c := range map[string]struct {
		episodes []frontend.Title
		watched  []core.RatingKey
		count    any
		played   bool
	}{
		"partly watched": {[]frontend.Title{{Key: first, Type: "episode"}, {Key: second, Type: "episode"}}, []core.RatingKey{first}, float64(1), false},
		"all watched":    {[]frontend.Title{{Key: first, Type: "episode"}, {Key: second, Type: "episode"}}, []core.RatingKey{first, second}, float64(0), true},
		"nothing stored": {nil, nil, nil, false},
	} {
		title := frontend.Title{Key: show, Type: "show", Title: "Show"}
		inst := mountDialect(t, "emby", frontendtest.Experience{
			ItemFunc: func(context.Context, frontend.ItemRequest) (frontend.ItemDetail, error) {
				return frontend.ItemDetail{Title: title}, nil
			},
			ChildrenFunc: func(_ context.Context, _ *frontend.Viewer, _ frontend.Device, key frontend.RatingKey, _ frontend.ItemQuery) (core.Page, error) {
				if key == show {
					return core.Page{Items: c.episodes, Total: len(c.episodes)}, nil
				}
				return core.Page{Items: []frontend.Title{title}, Total: 1}, nil
			},
			UserDataFunc: func(context.Context, *frontend.Viewer, []frontend.RatingKey) (map[frontend.RatingKey]frontend.WatchStatus, error) {
				out := map[frontend.RatingKey]frontend.WatchStatus{}
				for _, key := range c.watched {
					out[key] = frontend.WatchStatus{ViewCount: 1}
				}
				return out, nil
			},
		})
		// The series page, then the series as a row of a list.
		for _, path := range []string{"/Items/" + ids.RatingKeyGUID(show), "/Items?ParentId=" + ids.RatingKeyGUID(core.ShowKey(7))} {
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodGet, path, nil)
			r.Header.Set("X-Emby-Token", "grant")
			inst.Handler().ServeHTTP(w, r)
			var body struct {
				UserData map[string]any
				Items    []struct{ UserData map[string]any }
			}
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &body) != nil {
				t.Fatal(name, path, w.Code, w.Body.String())
			}
			data := body.UserData
			if len(body.Items) == 1 {
				data = body.Items[0].UserData
			}
			if data["UnplayedItemCount"] != c.count || data["Played"] != c.played {
				t.Fatal(name, path, data)
			}
		}
	}
}
