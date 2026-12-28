package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/identity"
)

// An app gives up after half a minute and closes the connection. "Watched" is
// stored all the same, however early the server notices: here the app has left
// before the first read, and an update holds the only writer.
func TestWatchedIsKeptWhenTheAppHasLeft(t *testing.T) {
	for _, tc := range []struct {
		app                core.Protocol
		method, path, body string
	}{
		{"plex", http.MethodGet, "/:/scrobble?key={key}&identifier=com.plexapp.plugins.library", ""},
		{"jellyfin", http.MethodPost, "/UserPlayedItems/{id}", ""},
		{"jellyfin", http.MethodPost, "/UserItems/{id}/UserData", `{"Played":true}`},
		{"emby", http.MethodPost, "/emby/Users/{viewer}/PlayedItems/{id}", ""},
		{"silo", http.MethodPost, "/silo/api/v2/watched/{id}", ""},
		{"vela", http.MethodPost, "/vela/v0/titles/{id}/watch", `{"played":true,"idempotencyKey":"one"}`},
	} {
		t.Run(string(tc.app)+tc.path, func(t *testing.T) {
			automaticSubtitleBrokerFlow(t, "plex", automaticSubtitleFixture{mounted: func(ctx context.Context, a *App, viewer *core.Viewer, item core.RatingKey, _ func() (int32, int32)) {
				c := newMountedClient(ctx, t, a, viewer, tc.app, "Player")
				if tc.app == "silo" || tc.app == "vela" {
					_, token, _ := strings.Cut(c.headers["Authorization"], `Token="`)
					c.headers = map[string]string{"Authorization": "Bearer " + strings.TrimSuffix(token, `"`), "X-Vela-Device-Id": "device", "X-Device-Id": "device"}
					if tc.app == "vela" {
						grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
						if err != nil {
							t.Fatal(err)
						}
						if _, err := grants.IssueRefresh(ctx, "vela", strings.TrimSuffix(token, `"`), core.Device{ID: "device"}); err != nil {
							t.Fatal(err)
						}
					}
				}
				writer, err := a.db.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer writer.Rollback()
				if _, err := writer.ExecContext(ctx, `UPDATE viewer_policy_epoch SET generation=generation+1 WHERE id=1`); err != nil {
					t.Fatal(err)
				}
				userID, err := ids.GUID(ids.User, viewer.ID)
				if err != nil {
					t.Fatal(err)
				}
				gone, leave := context.WithCancel(ctx)
				leave()
				path := strings.NewReplacer("{key}", item.String(), "{id}", ids.RatingKeyGUID(item), "{viewer}", userID).Replace(tc.path)
				r := httptest.NewRequest(tc.method, path, strings.NewReader(tc.body)).WithContext(gone)
				for name, value := range c.headers {
					r.Header.Set(name, value)
				}
				answered := make(chan *httptest.ResponseRecorder, 1)
				go func() {
					w := httptest.NewRecorder()
					c.handler.ServeHTTP(w, r)
					answered <- w
				}()
				var w *httptest.ResponseRecorder
				// Vela's receipt and Jellyfin's exact patch wait for the writer.
				if tc.app != "vela" && !strings.HasSuffix(tc.path, "/UserData") {
					w = <-answered
				}
				if err := writer.Rollback(); err != nil {
					t.Fatal(err)
				}
				if w == nil {
					w = <-answered
				}
				if idle := a.state.WatchWritesIdle(); idle != nil {
					<-idle
				}
				var stored int
				if err := a.db.QueryRowContext(ctx, `SELECT view_count FROM state_watch WHERE user_id=? AND rating_key=?`, viewer.ID, int64(item)).Scan(&stored); err != nil || stored != 1 {
					t.Fatalf("stored %d, %v; the server answered %d %.300s", stored, err, w.Code, w.Body)
				}
			}})
		})
	}
}
