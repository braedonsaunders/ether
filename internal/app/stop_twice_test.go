package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/startup"
)

// A film's last position and its end are stored, and the answer is lost because the
// database goes away just then: the server does them once more. The film is seen once,
// and stands in the history once. Some apps' row there comes later than this looks: then
// its key, the play's own number, keeps it single.
func TestAPositionStoredTwiceCountsOnce(t *testing.T) {
	for _, app := range []core.Protocol{"plex", "jellyfin", "emby", "silo", "vela"} {
		t.Run(string(app), func(t *testing.T) {
			automaticSubtitleBrokerFlow(t, "plex", automaticSubtitleFixture{mounted: func(ctx context.Context, a *App, viewer *core.Viewer, item core.RatingKey, _ func() (int32, int32)) {
				c := newMountedClient(ctx, t, a, viewer, app, "Player")
				if app == "vela" {
					c.headers = map[string]string{"Authorization": "Bearer " + velaToken(ctx, t, a, viewer), "X-Vela-Device-Id": "device"}
				}
				if app == "silo" {
					token := regexp.MustCompile(`Token="([^"]+)"`).FindStringSubmatch(c.headers["Authorization"])[1]
					c.headers = map[string]string{"Authorization": "Bearer " + token, "X-Silo-Device-Id": "device", "X-Silo-Client": "tv"}
				}
				outage, handler := startup.NewDatabaseOutage(), c.handler
				lose, lost := false, 0
				c.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					outage.Serve(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if !lose {
							handler.ServeHTTP(w, r)
							return
						}
						lose = false
						lost++
						first := httptest.NewRecorder()
						handler.ServeHTTP(first, r)
						if first.Code >= 300 {
							t.Errorf("%s: %d %s", r.URL.Path, first.Code, first.Body)
						}
						outage.SetReachable(false)
						outage.SetReachable(true)
						w.WriteHeader(http.StatusInternalServerError)
					}), w, r)
				})
				call := func(method, path, body string) string {
					t.Helper()
					c.headers["Content-Type"] = "application/json"
					return c.call(method, path, body)
				}
				twice := func(method, path, body string) {
					t.Helper()
					lose = true
					before := lost
					call(method, path, body)
					if lost != before+1 {
						t.Errorf("%s was not lost", path)
					}
				}
				key, id := item.String(), ids.RatingKeyGUID(item)
				find := func(pattern, body string) string {
					t.Helper()
					found := regexp.MustCompile(pattern).FindStringSubmatch(body)
					if found == nil {
						t.Fatalf("no %s in %.600s", pattern, body)
					}
					return found[len(found)-1]
				}
				// The film lasts half a second.
				switch app {
				case "plex":
					decision := call(http.MethodGet, "/video/:/transcode/universal/decision?path=%2Flibrary%2Fmetadata%2F"+key+"&mediaIndex=0&partIndex=0&protocol=http&directPlay=1&directStream=1&hasMDE=1&session=play&X-Plex-Session-Identifier=play", "")
					call(http.MethodGet, strings.ReplaceAll(find(`/library/parts/[^"]+`, decision), "&amp;", "&"), "")
					at := func(state, ms string) string {
						return "/:/timeline?ratingKey=" + key + "&key=%2Flibrary%2Fmetadata%2F" + key + "&state=" + state + "&time=" + ms + "&duration=500&X-Plex-Session-Identifier=play"
					}
					call(http.MethodGet, at("playing", "100"), "")
					twice(http.MethodGet, at("playing", "480"), "")
					twice(http.MethodGet, at("stopped", "480"), "")
				case "jellyfin", "emby":
					info := call(http.MethodPost, "/Items/"+id+"/PlaybackInfo", `{"IsPlayback":true,"DeviceProfile":{"DirectPlayProfiles":[{"Container":"mp4,mkv","Type":"Video"}]}}`)
					session := find(`"PlaySessionId":"([^"]+)"`, info)
					call(http.MethodGet, "/Videos/"+id+"/stream?static=true&mediaSourceId="+find(`"Id":"([^"]+)"`, info)+"&playSessionId="+session, "")
					at := func(ticks int) string {
						return fmt.Sprintf(`{"ItemId":%q,"PlaySessionId":%q,"PositionTicks":%d,"RunTimeTicks":5000000}`, id, session, ticks)
					}
					call(http.MethodPost, "/Sessions/Playing", at(0))
					call(http.MethodPost, "/Sessions/Playing/Progress", at(1000000))
					twice(http.MethodPost, "/Sessions/Playing/Progress", at(4800000))
					twice(http.MethodPost, "/Sessions/Playing/Stopped", at(4800000))
				case "silo":
					server := find(`"installation_id":"([^"]+)"`, call(http.MethodGet, "/api/v2/playback/capabilities", ""))
					file := find(`"file_id":"([^"]+)"`, call(http.MethodGet, "/api/v2/catalog/items/"+id, ""))
					start := call(http.MethodPost, "/api/v2/playback/start", fmt.Sprintf(`{"protocol_version":3,"file_id":%q,"profile_id":"%d","installation_id":%q,"playback_attempt_id":"one","client_capabilities":{"codecs_video":["h264"],"codecs_audio":["aac"],"containers":["mp4","mkv"]}}`, file, viewer.ID, server))
					session := find(`"session_id":"([^"]+)"`, start)
					at := func(sequence int, position string) string {
						return fmt.Sprintf(`{"installation_id":%q,"sequence":%d,"position":%s,"is_paused":false}`, server, sequence, position)
					}
					call(http.MethodPost, "/api/v2/playback/"+session+"/progress", at(1, "0.1"))
					twice(http.MethodPost, "/api/v2/playback/"+session+"/progress", at(2, "0.48"))
				case "vela":
					var play struct {
						SessionID, SelectedPathID        string
						SourceGeneration, SeekGeneration uint64
						Paths                            []struct{ URL string }
					}
					body := call(http.MethodPost, "/vela/v0/playback", fmt.Sprintf(`{"idempotencyKey":"next","titleId":%q,"positionSeconds":0,"client":{"device":{"id":"device"},"videoCodecs":["h264"],"audioCodecs":["aac"]}}`, id))
					if err := json.Unmarshal([]byte(body), &play); err != nil || len(play.Paths) == 0 {
						t.Fatalf("no plan, %v: %.300s", err, body)
					}
					call(http.MethodGet, play.Paths[0].URL, "")
					at := func(sequence int, position string) string {
						return fmt.Sprintf(`{"sequence":%d,"state":"playing","positionSeconds":%s,"selectedPathId":%q,"sourceGeneration":%d,"seekGeneration":%d}`, sequence, position, play.SelectedPathID, play.SourceGeneration, play.SeekGeneration)
					}
					call(http.MethodPost, "/vela/v0/sessions/"+play.SessionID+"/observations", at(1, "0.1"))
					twice(http.MethodPost, "/vela/v0/sessions/"+play.SessionID+"/observations", at(2, "0.48"))
				}
				if idle := a.state.WatchWritesIdle(); idle != nil {
					<-idle
				}
				if status, err := a.state.Get(ctx, viewer.ID, item); err != nil || status.ViewCount != 1 {
					t.Errorf("seen %+v, %v", status, err)
				}
				for _, table := range []string{"stats_plays", "personalize_plays"} {
					column := map[string]string{"stats_plays": "rating_key", "personalize_plays": "item_key"}[table]
					var n int
					if err := a.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table+` WHERE user_id=? AND `+column+`=?`, viewer.ID, int64(item)).Scan(&n); err != nil || n > 1 {
						t.Errorf("%d rows in %s, %v", n, table, err)
					}
					t.Logf("%s: %d", table, n)
				}
			}})
		})
	}
}
