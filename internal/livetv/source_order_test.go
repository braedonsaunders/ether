package livetv

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestGroupSourceOrder(t *testing.T) {
	s := testService(t, Options{})
	ctx := t.Context()
	if _, err := s.ImportSource(ctx, Source{ID: "games", Name: "Games", Playlist: m3uFixture("a=Arena")}); err != nil {
		t.Fatal(err)
	}
	c := Channel{ID: "game", Kind: "iptv", SourceID: "games", Group: "Sport", Name: "US| NFL 01: Otters @ Comets 1:00 PM", StreamSources: []StreamSource{
		{ID: "sharp", Name: "Sharp", URL: "https://a.invalid/1", Enabled: true},
		{ID: "smooth", Name: "Smooth", URL: "https://b.invalid/2", Enabled: true},
	}}
	now := s.clockNow()
	sample := func(i, height int, rate float64, channels int, age time.Duration) {
		s.history.update(c.ID, c.StreamSources[i], func(h *SourceHistory) {
			h.LastPlayed = now.Add(-age)
			h.TuneFacts = &tuneFacts{At: h.LastPlayed, Info: core.MediaInfo{Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Height: height, FrameRate: rate}, {Type: "audio", Codec: "aac", Channels: channels}}}}
		})
	}
	check := func(want string) {
		t.Helper()
		got := s.orderedSourceCandidates(c)
		if len(got) != 2 || got[0].ID != want {
			t.Fatalf("expected %s first, got %v", want, got)
		}
	}
	check("sharp")
	sample(0, 1080, 30, 2, 0)
	sample(1, 720, 60, 2, 0)
	check("smooth")
	if c.StreamSources[0].Priority != 0 || c.StreamSources[1].Priority != 0 {
		t.Fatal("snapshot changed stored priorities")
	}
	if got := s.orderedSourceCandidates(c, "smooth"); len(got) != 1 || got[0].ID != "sharp" {
		t.Fatal(got)
	}
	g := tidyGroup{SourceID: c.SourceID, Group: c.Group}
	save := func(p string) {
		t.Helper()
		if err := s.saveOrder(ctx, g, p); err != nil {
			t.Fatal(err)
		}
	}
	save("resolution")
	check("sharp")
	save("automatic")
	check("smooth")
	c.Name = "News"
	check("sharp")
	save("motion")
	check("smooth")
	if err := s.SaveOwnerGroups(ctx, []OwnerGroup{{ID: "custom", Name: "Custom", Channels: []string{c.ID}}}); err != nil {
		t.Fatal(err)
	}
	custom := tidyGroup{OwnerGroupID: "custom"}
	if err := s.saveOrder(ctx, custom, "resolution"); err != nil {
		t.Fatal(err)
	}
	check("sharp")
	if err := s.saveOrder(ctx, custom, "automatic"); err != nil {
		t.Fatal(err)
	}
	check("smooth")
	c.OwnerStreamSources = true
	check("sharp")
	c.OwnerStreamSources = false
	sample(1, 480, 60, 2, 0)
	check("sharp")
	sample(1, 720, 60, 2, 25*time.Hour)
	check("sharp")
	sample(1, 1080, 30, 6, 0)
	check("smooth")
	s.history.update(c.ID, c.StreamSources[1], func(h *SourceHistory) { h.Stalls = 2; h.MediaSeconds = 60 })
	check("sharp")
	s.history.update(c.ID, c.StreamSources[0], func(h *SourceHistory) { h.TuneFacts = nil })
	check("sharp") // a clean HLS input wins over a stalling measured backup
	sample(0, 1080, 30, 2, 0)
	s.history.update(c.ID, c.StreamSources[0], func(h *SourceHistory) { h.TuneFacts.Info.Streams = h.TuneFacts.Info.Streams[:1] })
	check("smooth")
	src := c.StreamSources[0]
	before, _ := s.sourceHistory(c.ID, src)
	s.history.recordSample(&inputGrant{histChannel: c.ID, histSrc: src}, &playedMedia{At: now.Add(time.Second), Height: 1080, Rate: 30})
	after, _ := s.sourceHistory(c.ID, src)
	if after.Played == nil || after.Updated != before.Updated {
		t.Fatal("sample changed source health")
	}
	check("smooth")
	if err := s.saveOrder(ctx, g, "bad"); err == nil {
		t.Fatal("accepted unknown order")
	}
}

func TestGroupOrderDeletion(t *testing.T) {
	s := testService(t, Options{})
	ctx := t.Context()
	provider := Source{ID: "p", Name: "Provider", Playlist: m3uFixture("a=Arena")}
	groups := []OwnerGroup{{ID: "g", Name: "Custom", All: true}}
	keys := []tidyGroup{{SourceID: "p", Group: "Sport"}, {OwnerGroupID: "g"}}
	create := func() {
		if _, err := s.ImportSource(ctx, provider); err != nil {
			t.Fatal(err)
		}
		if err := s.SaveOwnerGroups(ctx, groups); err != nil {
			t.Fatal(err)
		}
	}
	create()
	for _, g := range keys {
		if err := s.saveOrder(ctx, g, "motion"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.DeleteSource(ctx, "p"); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveOwnerGroups(ctx, nil); err != nil {
		t.Fatal(err)
	}
	for _, g := range keys {
		if err := s.saveOrder(ctx, g, "motion"); err == nil {
			t.Fatal("stale save", g)
		}
	}
	create()
	if n := len(s.orders.Load().choices); n != 0 {
		t.Fatal("inherited", n)
	}
	if err := s.saveOrder(ctx, tidyGroup{SourceID: "p", Group: strings.Repeat("界", 700)}, "motion"); err == nil {
		t.Fatal("oversized key")
	}
}

func TestMeasuredDonorFirstRequest(t *testing.T) {
	for _, stalls := range []int64{0, 6, -1} {
		t.Run(fmt.Sprint(stalls), func(t *testing.T) {
			now := time.Date(2026, 11, 19, 18, 0, 0, 0, time.UTC)
			ctx := context.Background()

			var first atomic.Pointer[string]

			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				first.CompareAndSwap(nil, &r.URL.Path)
				switch r.URL.Path {
				case "/2113.m3u8":

					fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\n2113-ok.ts\n")
				case "/2113-ok.ts":
					fmt.Fprint(w, "PRIMARY")
				case "/1873.m3u8":
					fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\n1873-ok.ts\n")
				case "/1873-ok.ts":
					fmt.Fprint(w, "BACKUP_1873_SEGMENT")
				default:
					http.NotFound(w, r)
				}
			}))
			defer up.Close()

			var elapsed atomic.Int64
			s := testService(t, Options{HTTPClient: up.Client(), Now: func() time.Time { return now.Add(time.Duration(elapsed.Load())) }})
			src := Source{
				ID:   "src-news",
				Name: "News Lineup",
				Playlist: strings.Join([]string{
					"#EXTM3U",
					`#EXTINF:-1 tvg-chno="2113" tvg-id="FOXNews.us" group-title="US | News",FOX News 1080p60`,
					up.URL + "/2113.m3u8",
					`#EXTINF:-1 tvg-chno="1873" tvg-id="FOXNews.us" group-title="CA | News",FOX News 720p60`,
					up.URL + "/1873.m3u8",
				}, "\n") + "\n",
			}
			if _, err := s.ImportSource(ctx, src); err != nil {
				t.Fatal(err)
			}

			all, _ := s.Channels(ctx)
			var ch2113 Channel
			for _, c := range all {
				if c.Number == "2113" {
					ch2113 = c
					break
				}
			}
			if len(ch2113.StreamSources) != 2 || ch2113.StreamSources[1].AutoNumber != "1873" {
				t.Fatalf("#2113 automatic backup not wired: %+v", ch2113.StreamSources)
			}

			// A measured but stalling donor must not outrank a clean, unmeasured primary.
			donor := ch2113.StreamSources[1]
			s.history.update(donor.AutoFrom, StreamSource{ID: stableID(donor.AutoFrom, "playlist"), URL: donor.URL}, func(h *SourceHistory) {
				h.LastPlayed = now
				h.MediaSeconds = 600
				h.Stalls = max(stalls, 0)
				h.TuneFacts = &tuneFacts{At: now, Info: core.MediaInfo{Streams: []core.StreamInfo{{Type: "video", Height: 720, FrameRate: 60}, {Type: "audio", Codec: "aac", Channels: 2}}}}
			})

			if stalls < 0 {
				primary := ch2113.StreamSources[0]
				s.recordSourceHealth(ch2113.ID, primary, fmt.Errorf("provider unavailable"), false)
				if st := s.sourceStatus(ch2113.ID, primary); st.RetryAfter.Sub(now) != 15*time.Second || s.orderedSourceCandidates(ch2113)[0].ID == primary.ID {
					t.Fatal("expected a 15 second rest", st)
				}
				elapsed.Store(int64(time.Minute))
			}
			viewer := &core.User{ID: 1}
			sessInfo, err := s.Tune(ctx, viewer, ch2113.ID, core.ClientCaps{})
			if err != nil {
				t.Fatalf("tune #2113: %v", err)
			}
			if first.Load() == nil || *first.Load() != "/2113.m3u8" {
				t.Fatal("did not open own primary first")
			}
			s.Stop(ctx, sessInfo.ID, viewer)
			s.history.update(ch2113.ID, ch2113.StreamSources[0], func(h *SourceHistory) {
				h.LastPlayed = now
				h.TuneFacts = &tuneFacts{At: now, Info: core.MediaInfo{Streams: []core.StreamInfo{{Type: "video", Height: 1080, FrameRate: 30}, {Type: "audio", Codec: "aac", Channels: 2}}}}
			})
			if stalls == 0 {
				if err := s.SaveOwnerGroups(ctx, []OwnerGroup{{ID: "live", Name: "Live", Match: "all", Rules: []OwnerGroupRule{{Field: "number", Op: "is", Value: ch2113.Number}, {Field: "guideId", Op: "is", Value: ch2113.GuideID}}}}); err != nil {
					t.Fatal(err)
				}
				if err := s.saveOrder(ctx, tidyGroup{OwnerGroupID: "live"}, "motion"); err != nil {
					t.Fatal(err)
				}
				current, err := s.Channel(ctx, ch2113.ID)
				if err != nil {
					t.Fatal(err)
				}
				if got := s.orderedSourceCandidates(current); got[0].AutoFrom == "" {
					t.Fatal("group membership did not pick 720p60", got, ch2113.GuideID)
				}
			}
			s.history.update(donor.AutoFrom, StreamSource{ID: stableID(donor.AutoFrom, "playlist"), URL: donor.URL}, func(h *SourceHistory) { h.Stalls = 0; h.RetryAfter = now.Add(time.Minute); h.Failures = 1 })
			if got := s.orderedSourceCandidates(ch2113); got[0].AutoFrom != "" {
				t.Fatal("cooling donor promoted")
			}
		})
	}
}

func TestSourceOrderScan(t *testing.T) {
	now := time.Now()
	for want, v := range map[string]core.StreamInfo{"": {}, "i": {Interlaced: true}, "p": {FieldOrder: "progressive"}} {
		v.Type = "video"
		h := SourceHistory{LastPlayed: now, TuneFacts: &tuneFacts{At: now, Info: core.MediaInfo{Streams: []core.StreamInfo{v}}}}
		if got := measuredInput(h, now).scan; got != want {
			t.Fatalf("scan %q want %q", got, want)
		}
	}
}
