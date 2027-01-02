package plex

import (
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestFireTVDirectRestartTimeline(t *testing.T) {
	const duration = 44*60 + 38
	db := store.OpenTest(t)
	for _, tc := range []struct {
		name          string
		restart, seek int
		query         string
		origin, first int
		running       bool
	}{
		{"Fire TV seeks from the beginning", 13*60 + 34, 14*60 + 42, "", 0, 13*60 + 34, false},
		{"late seek still fits", 26*60 + 22, 27*60 + 38, "", 0, 26*60 + 22, false},
		{"player requests piece zero", 814, 0, "", 0, 814, false},
		{"explicit offset", 814, 0, "&offset=882", 882, 0, false},
		{"replacement caps a running encoder", 814, 882, "", 0, 814, true},
		{"explicit zero", 814, 0, "&offset=0", 0, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture()
			defer f.srv.Close()
			watch := state.New(db, state.Options{})
			f.srv.setState(watch)
			tr := &deliveryTranscoder{fakeTranscoder: f.trans}
			f.srv.setTranscoder(tr)
			f.playback.info.Duration = duration * time.Second
			f.trans.decision = core.Decision{Kind: core.DecisionTranscode, VideoCodec: "h264", AudioCopy: true, Container: "mpegts"}
			headers := []string{"X-Plex-Product", "Plex for Android (TV)", "X-Plex-Platform", "Android", "X-Plex-Device", "Fire TV", "X-Plex-Client-Identifier", "fire"}
			start := "/video/:/transcode/universal/start.m3u8?path=/library/metadata/" + fightClub.Key.String() + "&session=restart&protocol=hls&directStream=1" + tc.query
			f.get(t, decisionPath(start), headers...)
			ps, ok := f.playback.SessionFor(ownerUser.ID, "fire", fightClub.Key)
			if !ok {
				t.Fatal("decision did not prepare playback")
			}
			if tc.running {
				if rec := f.get(t, start, headers...); rec.Code != 200 {
					t.Fatalf("first start HTTP %d: %s", rec.Code, rec.Body.String())
				}
				entry, found := f.srv.transcodes.get("restart")
				if !found || !entry.started {
					t.Fatal("first encoder did not start")
				}
				ps.ReplacementRestartHeight = 720
			}
			ps.DirectRestartAt = time.Duration(tc.restart) * time.Second
			if rec := f.get(t, start, headers...); rec.Code != 200 {
				t.Fatalf("start HTTP %d: %s", rec.Code, rec.Body.String())
			}
			h := f.trans.sessions["restart"]
			if h == nil {
				t.Fatal("no encoder")
			}
			req := h.req
			at := min(duration-1, int(req.StartOffset/time.Second)+tc.seek)
			if req.StartOffset != time.Duration(tc.origin)*time.Second || req.FirstSegmentAt != time.Duration(tc.first)*time.Second || at != tc.origin+tc.seek {
				t.Errorf("playlist starts at %v, encoder hint %v, player lands at %d:%02d", req.StartOffset, req.FirstSegmentAt, at/60, at%60)
			}
			segment := fmt.Sprintf("/video/:/transcode/universal/session/restart/base/%05d.ts", tc.seek/2)
			if rec := f.get(t, segment, headers...); rec.Code != 200 || !tr.delivered.Load() {
				t.Fatalf("segment HTTP %d: %s", rec.Code, rec.Body.String())
			}
			if tc.seek > 0 {
				path := fmt.Sprintf("/:/timeline?ratingKey=%s&state=playing&time=%d&duration=%d", fightClub.Key, at*1000, duration*1000)
				if rec := f.get(t, path, headers...); rec.Code != 200 {
					t.Fatal(rec.Code)
				}
				saved, err := watch.Get(t.Context(), ownerUser.ID, fightClub.Key)
				if err != nil || saved.ViewOffset != time.Duration(tc.seek)*time.Second {
					t.Errorf("saved %v, %v", saved.ViewOffset, err)
				}
			}
		})
	}
}
