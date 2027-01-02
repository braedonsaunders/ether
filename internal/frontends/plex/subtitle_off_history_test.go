package plex

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/trackprefs"
)

func TestSubtitleOffWithUncertainHistory(t *testing.T) {
	for _, state := range []string{"restart", "other server", "expired", "empty", "attached"} {
		for _, source := range []string{"part", "timeline"} {
			t.Run(state+"/"+source, func(t *testing.T) {
				prefs := trackprefs.New(store.OpenTest(t))
				start := func() *fixture {
					f := newFixture()
					f.srv.setTrackPreferences(prefs)
					return f
				}
				f := start()
				pr := &Request{User: &ownerUser, ClientID: "client-1"}
				key := fightClub.Key
				ik := f.srv.playIdentityFor(pr, key)
				info := core.CloneMediaInfo(sampleInfo)
				if state == "empty" || state == "attached" || state == "expired" {
					info.Streams = info.Streams[:3]
				}
				f.srv.issuedStreams(key, ik, int64(key), info, selection{}, pr.User)
				switch state {
				case "restart":
					f.srv.Close()
					f = start()
				case "other server":
					defer f.srv.Close()
					f = start()
				case "expired":
					later := f.srv.now().Add(playIdentityTTL + time.Second)
					f.srv.mutateHost(func(h *frontend.Host) { h.Now = func() time.Time { return later } })
				case "attached":
					err := f.srv.SelectAutomaticSubtitle(frontend.SessionAccess{Viewer: pr.User, Device: core.Device{ID: pr.ClientID}}, key,
						core.StreamInfo{Type: "subtitle", Language: "nl", External: true, ExternalURL: "ether-subtitle:track"})
					if err != nil {
						t.Fatal(err)
					}
				}
				defer f.srv.Close()
				want := state != "empty"
				if source == "part" {
					w := f.request(t, http.MethodPut, "/library/parts/"+key.String()+"?subtitleStreamID=0", nil)
					sel := f.srv.selections.get(ownerUser.ID, int64(key))
					if w.Code != 200 || (sel.subtitleSet && sel.subtitle == -1 && sel.subtitleStream == nil) != want {
						t.Errorf("status %d selection %+v, want Off=%t", w.Code, sel, want)
					}
				} else {
					req := httptest.NewRequest(http.MethodGet, "/:/timeline?subtitleStreamID=0", nil)
					f.srv.rememberStreamRequest(req.WithContext(withRequest(t.Context(), pr)), pr.User, key)
				}
				_, _, saved, err := prefs.AutomaticSubtitleRules(t.Context(), pr.User.ID, key, "en", trackprefs.Scope{})
				if err != nil || (saved != nil && saved.Off) != want {
					t.Fatalf("saved %+v, want Off=%t, err=%v", saved, want, err)
				}
			})
		}
	}
}

func TestAddonOffWithUnknownMenu(t *testing.T) {
	for _, empty := range []bool{false, true} {
		f, _, _ := newIssue459Fixture(t, sampleInfo, "en")
		f.playback.resolution.Release.StreamOrigin = "https://addon.example"
		if empty {
			info := core.CloneMediaInfo(sampleInfo)
			info.Streams = info.Streams[:3]
			key := fightClub.Key
			f.srv.issuedStreams(key, playIdentityKey{userID: ownerUser.ID, clientID: "client-1", key: key}, int64(key), info, selection{}, &ownerUser)
		}
		w := f.get(t, "/video/:/transcode/universal/decision?path=/library/metadata/"+fightClub.Key.String()+"&session=off&subtitleStreamID=0&protocol=hls&directPlay=0&subtitles=burn")
		if w.Code != 200 {
			t.Fatalf("decision: %d", w.Code)
		}
		selected := selectedTag(subtitleTags(w.Body.String()))
		if (f.trans.lastOpts.SubtitleStream >= 0) != empty || (selected != "") != empty {
			t.Fatalf("known empty=%t: track=%d selected=%s", empty, f.trans.lastOpts.SubtitleStream, selected)
		}
	}
}
