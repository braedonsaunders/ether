package livetv

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

func TestReelScheduleWindowRepeatAndWholeClips(t *testing.T) {
	anchor := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	for _, placement := range []string{"gap", "insert"} {
		for _, order := range []string{"sequence", "shuffle", "sequence-clock", "shuffle-clock"} {
			t.Run(placement+"/"+order, func(t *testing.T) {
				c := Channel{ID: "reel", Kind: "virtual", Mode: "order", Epoch: anchor, Seed: 35, Items: []Item{{Key: 1, Title: "Programme", DurationMS: 2 * 60 * 1000}}, Look: &ChannelLook{LookID: "look", Breaks: "between", BreakContent: "reel", ReelID: "ads", BreakSeconds: 24, Placement: placement}}
				if placement == "gap" {
					c.Align = "half"
				}
				c.clipDuration = testGraphics{}.Duration
				c.reel = &ReelSnapshot{ID: "ads", Anchor: anchor, Order: strings.TrimSuffix(order, "-clock"), Repeat: 5 * time.Minute, Clips: []ReelClip{{ID: "a", Name: "A", Duration: 12 * time.Second}, {ID: "b", Name: "B", Duration: 20 * time.Second}, {ID: "c", Name: "C", Duration: 28 * time.Second}}}
				if strings.HasSuffix(order, "-clock") {
					c.Clock = []ClockSlot{{SegmentID: "plugin:test/clock", Minute: 5, EveryMinutes: 60, From: 0, Until: 1440}}
				}
				from, until := anchor.Add(3*time.Hour), anchor.Add(48*time.Hour)
				all := Schedule(c, from, until)
				start, end := anchor.Add(23*time.Hour+5*time.Second), anchor.Add(40*time.Hour)
				narrow := Schedule(c, start, end)
				var overlap []Programme
				for _, p := range all {
					if p.End.After(start) && p.Start.Before(end) {
						overlap = append(overlap, p)
					}
				}
				if !reflect.DeepEqual(overlap, narrow) {
					t.Fatal("reel schedule depends on query window")
				}
				last := map[string]time.Time{}
				count := 0
				for _, p := range all {
					if p.Item.ReelClipID == "" {
						continue
					}
					count++
					var duration time.Duration
					for _, clip := range c.reel.Clips {
						if clip.ID == p.Item.ReelClipID {
							duration = clip.Duration
						}
					}
					if p.End.Sub(p.Start) != duration {
						t.Fatalf("clip cut: %+v", p)
					}
					if previous, ok := last[p.Item.ReelClipID]; ok && p.Start.Sub(previous) < c.reel.Repeat {
						t.Fatalf("repeat window violated: %s, %s", previous, p.Start)
					}
					last[p.Item.ReelClipID] = p.Start
				}
				if count == 0 {
					t.Fatal("no reel clips aired")
				}
			})
		}
	}
}

// Shipped showcase reels store updated_at=0 in SQLite/PostgreSQL so pods air on
// every calendar date. Neither a zero Anchor nor a Unix-epoch-0 Anchor may drag
// weeklySchedule back to 1969-12-11 (or walk 57 years of calendar days).
func TestShippedReelEpochZeroDoesNotWalkFrom1970(t *testing.T) {
	pattern, ok := EraBreakPattern("1990s")
	if !ok {
		t.Fatal("missing 1990s break pattern")
	}
	filler := make([]Item, 120)
	for i := range filler {
		filler[i] = Item{Key: core.RatingKey(1000 + i), Title: "Short", DurationMS: 3 * 60 * 1000}
	}
	for _, anchor := range []time.Time{{}, time.Unix(0, 0).UTC()} {
		c := Channel{
			ID:         "showcase-90s",
			Kind:       "virtual",
			Timezone:   "America/Toronto",
			Seed:       90,
			RepeatDays: 21,
			Filler:     filler,
			Blocks: []Block{{
				ID:         "evening",
				Name:       "Prime",
				Start:      1080,
				End:        1440,
				Mode:       "order",
				Align:      "half",
				Fit:        "pad",
				RepeatDays: 21,
				Items:      []Item{{Key: 1, Title: "Episode", DurationMS: 22 * 60 * 1000, BreakPointsMS: []int64{7 * 60 * 1000, 15 * 60 * 1000}}},
			}},
			Look: &ChannelLook{
				LookID:       "90s",
				Breaks:       "inside",
				BreakContent: "reel",
				ReelID:       "shipped-90s",
				BreakPattern: &pattern,
			},
			clipDuration: testGraphics{}.Duration,
			reel: &ReelSnapshot{
				ID:     "shipped-90s",
				Anchor: anchor,
				Order:  "shuffle",
				Repeat: 4 * time.Hour,
				Clips: []ReelClip{
					{ID: "spot-1", Name: "Spot 1", Duration: 30 * time.Second},
					{ID: "spot-2", Name: "Spot 2", Duration: 30 * time.Second},
					{ID: "spot-3", Name: "Spot 3", Duration: 30 * time.Second},
					{ID: "spot-4", Name: "Spot 4", Duration: 30 * time.Second},
					{ID: "spot-5", Name: "Spot 5", Duration: 30 * time.Second},
				},
			},
		}
		now := time.Date(2026, 11, 9, 20, 0, 0, 0, time.UTC)
		got := Schedule(c, now.Add(-6*time.Hour), now.Add(48*time.Hour))
		if len(got) == 0 {
			t.Fatalf("anchor=%v produced empty schedule", anchor)
		}
		pods := 0
		for _, p := range got {
			if p.Item.ReelClipID != "" {
				pods++
			}
		}
		if pods == 0 {
			t.Fatalf("anchor=%v omitted shipped reel pods", anchor)
		}
	}
}

// A channel opened in the middle of a commercial shows the rest of it.
func TestCommercialOpenedInItsMiddleGoesOnThere(t *testing.T) {
	start := time.Date(2026, 12, 25, 20, 0, 0, 0, time.UTC)
	now := start
	s := testService(t, Options{Graphics: &linkTestGraphics{}, Now: func() time.Time { return now }})
	s.reelSnapshots = map[string]*ReelSnapshot{"ads": {ID: "ads", Clips: []ReelClip{{ID: "spot", Duration: 30 * time.Second, Path: "/tmp/spot.mp4"}}}}
	var asked transcode.DecoderRequest
	f := smallBroadcastFormat()
	runner := &broadcastFakeRunner{decoder: func(_ context.Context, req transcode.DecoderRequest) (transcode.Decoder, error) {
		asked = req
		return &broadcastFakeDecoder{format: f, closed: make(chan struct{})}, nil
	}}
	c := Channel{ID: "ch", Kind: "virtual", Look: &ChannelLook{BreakContent: "reel", ReelID: "ads"}}
	p := &scheduleBroadcastPlanner{s: s, channel: c, format: f, runner: runner}
	clip := Programme{ID: "clip", Start: start, End: start.Add(30 * time.Second), Item: Item{Slate: "reel", ReelID: "ads", ReelClipID: "spot"}}
	for at, want := range map[time.Duration]time.Duration{
		-5 * time.Second: 0, 0: 0, 12 * time.Second: 12 * time.Second,
		29500 * time.Millisecond: 0, // all but over
	} {
		now = start.Add(at)
		if _, _, err := p.programme(clip).open(t.Context()); err != nil {
			t.Fatal(err)
		}
		if asked.InputURL != "/tmp/spot.mp4" || asked.Offset != want {
			t.Errorf("opened %v after its start: %q from %v, want %v", at, asked.InputURL, asked.Offset, want)
		}
	}
	// The channel's title stands until 20:00:08: the commercial is joined there.
	now, p.joinAt = start, start.Add(8*time.Second)
	if _, _, err := p.programme(clip).open(t.Context()); err != nil || asked.Offset != 8*time.Second {
		t.Errorf("behind the channel's title: %v from %v", err, asked.Offset)
	}
}
