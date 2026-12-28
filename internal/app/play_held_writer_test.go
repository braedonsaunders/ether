package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/identity"
)

// An update of a large library builds an index that holds SQLite's only writer
// for up to half a minute. A film whose copies were never listed before starts
// all the same, and what its viewer does is accepted and shown: the position, a
// rating, "watched", and the film's return to Continue Watching.
func TestPlayStartsWhileTheWriterIsHeld(t *testing.T) {
	for _, tc := range []struct {
		app core.Protocol
		// picked plays a copy chosen in the version menu instead of Auto.
		picked bool
	}{{"plex", false}, {"plex", true}, {"jellyfin", false}, {"vela", false}} {
		app := tc.app
		t.Run(fmt.Sprintf("%s picked=%v", app, tc.picked), func(t *testing.T) {
			automaticSubtitleBrokerFlow(t, "plex", automaticSubtitleFixture{mounted: func(ctx context.Context, a *App, viewer *core.Viewer, item core.RatingKey, _ func() (int32, int32)) {
				c := newMountedClient(ctx, t, a, viewer, app, map[core.Protocol]string{"plex": "Plex for Android (TV)", "jellyfin": "Jellyfin Web", "vela": "Vela"}[app])
				if app == "vela" {
					c.headers = map[string]string{"Authorization": "Bearer " + velaToken(ctx, t, a, viewer), "X-Vela-Device-Id": "device", "Content-Type": "application/json"}
				}
				// While the writer is held, a request that needs it runs into its
				// own limit.
				do := func(method, path, body string) string {
					t.Helper()
					ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
					defer cancel()
					r := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
					for name, value := range c.headers {
						r.Header.Set(name, value)
					}
					w := httptest.NewRecorder()
					c.handler.ServeHTTP(w, r)
					if w.Code >= 300 || ctx.Err() != nil {
						t.Fatalf("%s %s: %d after %v: %.300s", method, path, w.Code, ctx.Err(), w.Body.String())
					}
					return w.Body.String()
				}
				match := func(pattern, body string) string {
					t.Helper()
					found := regexp.MustCompile(pattern).FindStringSubmatch(body)
					if found == nil {
						t.Fatalf("no %s in %.600s", pattern, body)
					}
					return found[len(found)-1]
				}
				menu := "/library/metadata/" + item.String() + "?checkFiles=1&includeExtras=1"
				media := "0"
				if tc.picked {
					// Only a copy that has its number is in the menu.
					for media = "1"; strings.Count(do(http.MethodGet, menu, ""), `"/library/parts/`) < 2; {
						if ctx.Err() != nil {
							t.Fatal("the menu never listed the copy")
						}
					}
				}
				if err := errors.Join(a.state.HideContinue(ctx, viewer.ID, item), a.discoveryPersonal.RemoveContinue(ctx, viewer.ID, item)); err != nil {
					t.Fatal(err)
				}
				writer, err := a.db.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer writer.Rollback()
				if _, err := writer.ExecContext(ctx, `UPDATE viewer_policy_epoch SET generation=generation+1 WHERE id=1`); err != nil {
					t.Fatal(err)
				}
				if app == "plex" {
					key := item.String()
					do(http.MethodGet, menu, "")
					decision := do(http.MethodGet, "/video/:/transcode/universal/decision?path=%2Flibrary%2Fmetadata%2F"+key+"&mediaIndex="+media+"&partIndex=0&protocol=http&directPlay=1&directStream=1&hasMDE=1&session=play&X-Plex-Session-Identifier=play", "")
					do(http.MethodGet, strings.ReplaceAll(match(`/library/parts/[^"]+`, decision), "&amp;", "&"), "")
					// The film lasts half a second: seen to its end.
					for _, at := range []string{"100", "480"} {
						do(http.MethodGet, "/:/timeline?ratingKey="+key+"&key=%2Flibrary%2Fmetadata%2F"+key+"&state=playing&time="+at+"&duration=500&X-Plex-Session-Identifier=play", "")
					}
					title, err := a.catalog.Get(ctx, item)
					if err != nil {
						t.Fatal(err)
					}
					if _, hidden, err := a.state.ContinueHiddenAt(ctx, viewer.ID, item); err != nil || hidden || !a.discoveryPersonal.ContinueAllowed(ctx, viewer.ID, title) {
						t.Fatalf("still removed from Continue Watching %t, %v", hidden, err)
					}
					do(http.MethodPut, "/:/rate?key="+key+"&identifier=com.plexapp.plugins.library&rating=8", "")
					do(http.MethodGet, "/:/unscrobble?key="+key+"&identifier=com.plexapp.plugins.library", "")
					do(http.MethodGet, "/:/scrobble?key="+key+"&identifier=com.plexapp.plugins.library", "")
					do(http.MethodPut, "/actions/removeFromContinueWatching?ratingKey="+key, "")
				} else if app == "vela" {
					var play struct {
						SessionID, SelectedPathID        string
						SourceGeneration, SeekGeneration uint64
						Paths                            []struct{ URL string }
					}
					start := func() {
						t.Helper()
						body := do(http.MethodPost, "/vela/v0/playback", fmt.Sprintf(`{"idempotencyKey":%q,"titleId":%q,"positionSeconds":0,"client":{"device":{"id":"device"},"videoCodecs":["h264"],"audioCodecs":["aac"]}}`, play.SessionID+"next", ids.RatingKeyGUID(item)))
						if err := json.Unmarshal([]byte(body), &play); err != nil || play.SessionID == "" || len(play.Paths) == 0 {
							t.Fatalf("no plan, %v: %.300s", err, body)
						}
						do(http.MethodGet, play.Paths[0].URL, "")
					}
					start()
					for n, at := range []string{"0.1", "0.48"} {
						do(http.MethodPost, "/vela/v0/sessions/"+play.SessionID+"/observations", fmt.Sprintf(`{"sequence":%d,"state":"playing","positionSeconds":%s,"selectedPathId":%q,"sourceGeneration":%d,"seekGeneration":%d}`, n+1, at, play.SelectedPathID, play.SourceGeneration, play.SeekGeneration))
					}
					// Back, and the next one, wait for the report before them.
					do(http.MethodPost, "/vela/v0/sessions/"+play.SessionID+"/commands", fmt.Sprintf(`{"kind":"stop","idempotencyKey":"stop","sourceGeneration":%d,"seekGeneration":%d}`, play.SourceGeneration, play.SeekGeneration))
					start()
					for n, set := range []string{
						`"offline":true,"observedAt":"2001-01-01T00:00:00Z","positionSeconds":0.2`,
						`"favorite":true`, `"thumbsUp":true`, `"continueWatching":false`,
					} {
						do(http.MethodPost, "/vela/v0/titles/"+ids.RatingKeyGUID(item)+"/watch", fmt.Sprintf(`{"idempotencyKey":"set%d",%s}`, n, set))
					}
				} else {
					id := ids.RatingKeyGUID(item)
					info := do(http.MethodPost, "/Items/"+id+"/PlaybackInfo", `{"IsPlayback":true,"DeviceProfile":{"DirectPlayProfiles":[{"Container":"mp4,mkv","Type":"Video"}]}}`)
					do(http.MethodGet, "/Videos/"+id+"/stream?static=true&mediaSourceId="+match(`"Id":"([^"]+)"`, info)+"&playSessionId="+match(`"PlaySessionId":"([^"]+)"`, info), "")
					do(http.MethodPost, "/UserPlayedItems/"+id, "")
					do(http.MethodPost, "/UserFavoriteItems/"+id, "")
					do(http.MethodPost, "/UserItems/"+id+"/Rating?likes=true", "")
					if page := do(http.MethodGet, "/Items?Recursive=true&IncludeItemTypes=Movie&Filters=IsFavorite", ""); !strings.Contains(page, id) {
						t.Errorf("the Favourites page doesn't have the film: %.300s", page)
					}
				}
				watched := func() {
					t.Helper()
					if status, err := a.state.Get(ctx, viewer.ID, item); err != nil || status.ViewCount != 1 {
						t.Fatalf("watched %+v, %v", status, err)
					} else if want := map[core.Protocol]float64{"plex": 8, "vela": 10, "jellyfin": 10}[app]; status.UserRating != want {
						t.Fatalf("rated %+v, want %v", status, want)
					}
					marks, err := a.state.PageUserData(ctx, viewer.ID, []core.RatingKey{item})
					if err != nil || marks[item].IsFavorite != (app != "plex") {
						t.Fatalf("marked %+v, %v", marks[item], err)
					}
					if _, removed, err := a.state.ContinueHiddenAt(ctx, viewer.ID, item); err != nil || !removed {
						t.Fatalf("removed from Continue Watching %t, %v", removed, err)
					}
				}
				watched()
				if err := writer.Rollback(); err != nil {
					t.Fatal(err)
				}
				if idle := a.state.WatchWritesIdle(); idle != nil {
					<-idle
				}
				watched()
				var stored int
				if err := a.db.QueryRowContext(ctx, `SELECT view_count FROM state_watch WHERE user_id=? AND rating_key=?`, viewer.ID, int64(item)).Scan(&stored); err != nil || stored != 1 {
					t.Fatalf("stored %d, %v", stored, err)
				}
			}})
		})
	}
}

// A film that somebody takes off Continue Watching in Plex is gone from both of its pages at
// once, also while the writer is held.
func TestPlexLosesARemovedFilmWhileTheWriterIsHeld(t *testing.T) {
	automaticSubtitleBrokerFlow(t, "plex", automaticSubtitleFixture{mounted: func(ctx context.Context, a *App, viewer *core.Viewer, item core.RatingKey, _ func() (int32, int32)) {
		c := newMountedClient(ctx, t, a, viewer, "plex", "Plex for Android (TV)")
		do := func(method, path string) string {
			t.Helper()
			r := httptest.NewRequest(method, path, nil).WithContext(ctx)
			for name, value := range c.headers {
				r.Header.Set(name, value)
			}
			w := httptest.NewRecorder()
			c.handler.ServeHTTP(w, r)
			if w.Code >= 300 {
				t.Fatalf("%s %s: %d %.300s", method, path, w.Code, w.Body.String())
			}
			return w.Body.String()
		}
		goesOn := func(when string, want bool) {
			t.Helper()
			for _, page := range []string{"/hubs/continueWatching/items", "/library/onDeck"} {
				if on := strings.Contains(do(http.MethodGet, page), `"ratingKey":"`+item.String()+`"`); on != want {
					t.Errorf("%s: %s has the film %t, want %t", when, page, on, want)
				}
			}
		}
		if err := a.state.Progress(ctx, viewer.ID, item, 20*time.Minute, time.Hour, "stopped"); err != nil {
			t.Fatal(err)
		}
		if idle := a.state.WatchWritesIdle(); idle != nil {
			<-idle
		}
		goesOn("begun", true)
		writer, err := a.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer writer.Rollback()
		if _, err := writer.ExecContext(ctx, `UPDATE viewer_policy_epoch SET generation=generation+1 WHERE id=1`); err != nil {
			t.Fatal(err)
		}
		do(http.MethodPut, "/actions/removeFromContinueWatching?ratingKey="+item.String())
		goesOn("removed, and it waits", false)
		if err := writer.Rollback(); err != nil {
			t.Fatal(err)
		}
		if idle := a.state.WatchWritesIdle(); idle != nil {
			<-idle
		}
		goesOn("stored", false)
	}})
}

func velaToken(ctx context.Context, t *testing.T, a *App, viewer *core.Viewer) string {
	t.Helper()
	device := core.Device{ID: "device"}
	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	token, err := grants.Issue(ctx, viewer.ID, nil, "vela", device)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := grants.IssueRefresh(ctx, "vela", token, device); err != nil {
		t.Fatal(err)
	}
	return token
}
