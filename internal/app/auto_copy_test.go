package app

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

func TestFirstListedCopyAfterAuto(t *testing.T) {
	for _, protocol := range []core.Protocol{"jellyfin", "vela"} {
		t.Run(string(protocol), func(t *testing.T) {
			t.Setenv("ETHER_SOURCE_PREFERENCE", "usenet")
			w := startWorldWithMedia(t, Options{FixtureMedia: siloCopies{startMedia{newLocalClientsRemoteMedia()}}})
			key := core.MovieKey(999)
			w.title(key, "Fixture", "")
			guid := ids.RatingKeyGUID(key)
			user, _ := ids.GUID(ids.User, w.viewer.ID)
			first := func() string {
				if protocol == "vela" {
					code, body := w.call("GET", "/vela/v0/titles/"+guid+"/versions", "", w.vela())
					var list struct {
						Versions []struct {
							ID          string
							Recommended bool
						}
					}
					if code != 200 || json.Unmarshal([]byte(body), &list) != nil || len(list.Versions) == 0 || !list.Versions[0].Recommended || list.Versions[0].ID == "" {
						t.Fatalf("versions %d %.600s", code, body)
					}
					return list.Versions[0].ID
				}
				code, body := w.call("GET", "/jellyfin/Users/"+user+"/Items/"+guid+"?Fields=MediaSources", "", w.jellyfinHeaders())
				var list struct{ MediaSources []struct{ ID string } }
				if code != 200 || json.Unmarshal([]byte(body), &list) != nil || len(list.MediaSources) == 0 || list.MediaSources[0].ID == "" {
					t.Fatalf("sources %d %.600s", code, body)
				}
				return list.MediaSources[0].ID
			}
			play := func(id string) func() {
				var stream string
				var stop func()
				headers := map[string]string{"Range": "bytes=0-1023"}
				if protocol == "vela" {
					more := ""
					if id != "" {
						more = `,"versionId":"` + id + `"`
					}
					code, body := w.velaPlay(key, more)
					var p struct {
						SessionID                        string
						SourceGeneration, SeekGeneration int
						Paths                            []struct{ URL string }
					}
					if code != 200 || json.Unmarshal([]byte(body), &p) != nil || len(p.Paths) == 0 {
						t.Fatalf("play %d %.600s", code, body)
					}
					stream = p.Paths[0].URL
					stop = func() {
						code, body := w.call("POST", "/vela/v0/sessions/"+p.SessionID+"/commands", fmt.Sprintf(`{"kind":"stop","idempotencyKey":"stop-%s","sourceGeneration":%d,"seekGeneration":%d}`, p.SessionID, p.SourceGeneration, p.SeekGeneration), w.vela())
						if code >= 300 {
							t.Fatalf("stop %d %.300s", code, body)
						}
					}
				} else {
					code, body := w.call("POST", "/jellyfin/Items/"+guid+"/PlaybackInfo", `{"IsPlayback":true,"MediaSourceId":"`+id+`","DeviceProfile":{"DirectPlayProfiles":[{"Type":"Video","Container":"mp4","VideoCodec":"h264","AudioCodec":"aac"}]}}`, w.jellyfinHeaders())
					var p struct {
						PlaySessionID string
						MediaSources  []struct{ Path, DirectStreamURL string }
					}
					if code != 200 || json.Unmarshal([]byte(body), &p) != nil || len(p.MediaSources) == 0 {
						t.Fatalf("play %d %.600s", code, body)
					}
					stream = p.MediaSources[0].DirectStreamURL
					if stream == "" {
						stream = p.MediaSources[0].Path
					}
					headers = w.jellyfinHeaders()
					headers["Range"] = "bytes=0-1023"
					stop = func() {
						code, body := w.call("POST", "/jellyfin/Sessions/Playing/Stopped", `{"PlaySessionId":"`+p.PlaySessionID+`","ItemId":"`+guid+`"}`, w.jellyfinHeaders())
						if code >= 300 {
							t.Fatalf("stop %d %.300s", code, body)
						}
					}
				}
				if code, body := w.call("GET", stream, "", headers); code >= 300 {
					t.Fatalf("stream %d %.200s", code, body)
				}
				ps, ok := w.playback.SessionForSurfaceClient(string(protocol), w.viewer.ID, frontend.PlaybackClientID(protocol, "dev-"+string(protocol)), key)
				if !ok || ps.SourceReleaseID() != "second" {
					t.Fatalf("picked %q, found=%v release=%s", id, ok, ps.SourceReleaseID())
				}
				if ps.VersionPick != "" {
					t.Errorf("first row %q became explicit pick %q", id, ps.VersionPick)
				}
				t.Logf("selection %q opened %s", id, ps.SourceReleaseID())
				return stop
			}
			stop := play("")
			active := first()
			stop()
			stopped := first()
			if stopped != active {
				t.Errorf("first row changed: %q to %q", active, stopped)
			}
			play(stopped)()
		})
	}
}
