package plex

import (
	"context"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/store"
)

// A film as the version list of F9 had it on 0.4.2: Auto plays, both copies of the
// Director's Cut are broken and the Theatrical Cut is broken or does not answer.
// Pressing any row plays something, with the first press and every one after it.
func TestPlexPlaysWhateverRowIsPressed(t *testing.T) {
	auto := mobileSlotRelease("uhd-auto", "Fjord.Harbor.1999.2160p.UHD.BluRay.REMUX.DV.HEVC.DTS-HD.MA.5.1-AAA", 57)
	cut := mobileSlotRelease("uhd-cut", "Fjord.Harbor.1999.Directors.Cut.2160p.UHD.BluRay.REMUX.DV.HEVC.TrueHD.7.1-BBB", 66)
	cut2 := mobileSlotRelease("uhd-cut2", "Fjord.Harbor.1999.Directors.Cut.2160p.UHD.BluRay.REMUX.DV.HEVC.TrueHD.7.1-CCC", 65)
	theatrical := mobileSlotRelease("uhd-theatrical", "Fjord.Harbor.1999.Theatrical.Cut.PROPER.2160p.UHD.BluRay.REMUX.DV.HEVC.DTS-HD.MA.5.1-DDD", 67)
	hd := mobileSlotRelease("hd", "Fjord.Harbor.1999.1080p.BluRay.H.264.DDP5.1-EEE", 12)
	gone := core.ErrArticleMissing
	for _, tc := range []struct {
		name  string
		dead  map[string]error
		hangs map[string]bool
		plays map[string]string // instead of the row's own file
	}{
		{"every row plays", nil, nil, nil},
		{"one copy of the cut is broken", map[string]error{"uhd-cut2": gone}, nil, map[string]string{"uhd-cut2": "uhd-cut"}},
		{"the cuts are broken", map[string]error{"uhd-cut": gone, "uhd-cut2": gone, "uhd-theatrical": gone}, nil,
			map[string]string{"uhd-cut": "uhd-auto", "uhd-cut2": "uhd-auto", "uhd-theatrical": "uhd-auto"}},
		{"a cut does not answer", map[string]error{"uhd-cut": gone, "uhd-cut2": gone}, map[string]bool{"uhd-theatrical": true},
			map[string]string{"uhd-theatrical": "uhd-auto"}},
	} {
		press := func(t *testing.T, direct bool) {
			picked, instead := pickedVersionWait, copyInsteadWait
			defer func() { pickedVersionWait, copyInsteadWait = picked, instead }()
			pickedVersionWait, copyInsteadWait = time.Hour, time.Hour
			if tc.hangs != nil {
				pickedVersionWait = 200 * time.Millisecond
			}
			cfg := config.Defaults(t.TempDir())
			db, err := store.Open(t.Context(), t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			cfg.Cache.DisableSpeculation = true
			cfg.Cache.DetailWarmup = "off"
			rs := resolver.New(&deadIndexer{&issue94Indexer{[]core.Release{auto, cut, cut2, theatrical, hd}}, tc.dead, tc.hangs}, nil, nil, cfg, resolver.Options{})
			defer rs.Close()
			f := newFixture(func(d *testServerDeps) {
				setDepsConfig(d, func() config.Config { return cfg })
				d.DisableEnrichment = true
			})
			defer f.srv.Close()
			tr := &issue94Transcoder{newFakeTranscoder(core.Decision{})}
			mgr, err := playback.New(playback.Deps{DB: db, State: f.state, Catalog: f.catalog, Resolver: rs, Engine: issue94Engine{}, Transcoder: tr,
				SelectProfile: func(c core.ClientCaps, u *core.User, _ string) core.QualityProfile { return rs.ProfileFor(c, u) },
				NativeProbe: func(_ context.Context, source core.MediaSource) (*core.MediaInfo, error) {
					return mobileSlotProbe(source.ReleaseID()), nil
				},
			}, cfg, playback.Options{DataDir: t.TempDir(), SessionSurface: func(string) string { return "" }})
			if err != nil {
				t.Fatal(err)
			}
			defer mgr.Close()
			f.srv.setPlayback(mgr)
			f.srv.setTranscoder(tr)
			f.srv.setVariants(listedCopies{testEditions{src: plezySlotVariants{rs, mgr}}, rs})
			f.srv.setTestPolicy(testReleaseChoicePolicy{})
			key := fightClub.Key
			title, err := f.catalog.Get(t.Context(), key)
			if err != nil {
				t.Fatal(err)
			}
			if done := rs.RefillSearchCache(title); done != nil {
				<-done
			}
			path := "/library/metadata/" + key.String()
			headers := []string{"X-Plex-Product", "Plex for Apple TV", "X-Plex-Client-Identifier", "viewer-app", "X-Plex-Platform", "tvOS"}
			rec := f.get(t, path+"?checkFiles=1&includeStreams=1", headers...)
			var body struct {
				Media []mobileSlotMedia `xml:"Video>Media"`
			}
			if err := xml.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusOK {
				t.Fatalf("detail HTTP %d: %v", rec.Code, err)
			}
			ik := playIdentityKey{userID: ownerUser.ID, clientID: "viewer-app", key: key}
			rows := f.srv.playIDs.pinned(ik, false, f.srv.now()).variants
			if len(rows) != 6 || rows[1].ID == rows[1].Release.ID || rows[2].ID != "uhd-theatrical" {
				t.Fatalf("the list has no configured version and no row named by its file: %+v", rows)
			}
			// An app picks by the file facts of an entry, so one whose copy failed carries
			// none from then on, whichever way the app reads the page: press, page, press.
			whole := false // the copies are back
			readPage := func(pressed int) {
				t.Helper()
				for _, query := range []string{"?checkFiles=1&asyncCheckFiles=1&includeStreams=1", "?includeStreams=1"} {
					rec := f.get(t, path+query, headers...)
					var again struct {
						Media []mobileSlotMedia `xml:"Video>Media"`
					}
					if err := xml.Unmarshal(rec.Body.Bytes(), &again); err != nil || len(again.Media) != len(rows) {
						t.Fatalf("page %s: %d entries, want %d: %v", query, len(again.Media), len(rows), err)
					}
					for i, m := range again.Media {
						if tc.hangs != nil || isReleaseChoice(rows[i].ID) {
							continue
						}
						failed := !whole && i <= pressed && tc.dead[rows[i].Release.ID] != nil
						facts := m.Width != 0 || m.VideoCodec != ""
						if m.ID != body.Media[i].ID || failed && (facts || !strings.Contains(m.Title, "Unavailable")) ||
							whole && strings.Contains(m.Title, "Unavailable") {
							t.Errorf("page %s after row %d, row %d (%s, failed %t): %+v", query, pressed, i, rows[i].Release.ID, failed, m)
						}
					}
				}
			}
			for index := range rows {
				if tc.hangs != nil && !tc.hangs[rows[index].Release.ID] {
					continue
				}
				for press := range 2 {
					var q url.Values
					if direct {
						rec = f.get(t, body.Media[index].Part[0].Key, headers...)
					} else {
						q = url.Values{"path": {path}, "mediaIndex": {strconv.Itoa(index)}, "partIndex": {"0"}, "session": {fmt.Sprintf("press-%d-%d", index, press)},
							"protocol": {"hls"}, "directPlay": {"1"}, "directStream": {"1"}}
						rec = f.get(t, "/video/:/transcode/universal/decision?"+q.Encode(), headers...)
					}
					ps, ok := mgr.SessionFor(ownerUser.ID, "viewer-app", key)
					if !ok || rec.Code >= 400 || strings.Contains(rec.Body.String(), fmt.Sprintf(`generalDecisionCode="%d"`, codeGeneralError)) {
						t.Errorf("row %d (%s), press %d: nothing plays: HTTP %d %.300s", index, rows[index].Release.ID, press+1, rec.Code, rec.Body.String())
						continue
					}
					want := rows[index].Release.ID
					if instead := tc.plays[want]; instead != "" {
						want = instead
					}
					if got := ps.Resolution.Release.ID; index > 0 && got != want {
						t.Errorf("row %d (%s), press %d: plays %s, want %s", index, rows[index].Release.ID, press+1, got, want)
					}
					// The app goes on with the entry it chose: the rest of the file and
					// the stream belong to the copy that plays.
					later := []string{body.Media[index].Part[0].Key}
					if !direct {
						later = append(later, "/video/:/transcode/universal/start.m3u8?"+q.Encode())
					}
					for _, address := range later {
						rec = f.get(t, address, append(headers, "Range", "bytes=4096-")...)
						if rec.Code >= 400 {
							t.Errorf("row %d (%s), press %d: %s answers HTTP %d %.200s", index, rows[index].Release.ID, press+1, address, rec.Code, rec.Body.String())
						}
						if now, ok := mgr.SessionFor(ownerUser.ID, "viewer-app", key); !ok || now.ID != ps.ID {
							t.Errorf("row %d (%s), press %d: %s starts another play", index, rows[index].Release.ID, press+1, address)
						}
					}
					mgr.Stop(ps.ID)
				}
				readPage(index)
			}
			// Another account may hold what these copies lacked: each is offered again.
			other := cfg
			other.Usenet.Providers = []config.UsenetProvider{{ID: "second", Host: "news.example", Enabled: true}}
			rs.UpdateConfig(other)
			if done := rs.RefillSearchCache(title); done != nil {
				<-done
			}
			whole = true
			readPage(len(rows))
		}
		t.Run(tc.name, func(t *testing.T) { press(t, false) })
		t.Run("file: "+tc.name, func(t *testing.T) { press(t, true) })
	}
}
