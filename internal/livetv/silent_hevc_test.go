package livetv

import (
	"fmt"
	"log/slog"
	"strconv"
	"testing"
	"time"
)

// A weak box shows no picture again after a reconnect screen in an HEVC playlist, though
// it goes on fetching. It gets none: the last picture stays as long as the playlist can
// move, then the channel ends and the app starts it anew.
func TestAnHEVCPlaylistGetsNoReconnectScreen(t *testing.T) {
	sending := UpstreamHealth{Kind: "ts", Connected: true, LiveSocket: true, StallAfter: tapStallAfter, DataAge: 50 * time.Millisecond}
	silent := sending
	silent.Connected, silent.Stalled, silent.DataAge = false, true, tapStallAfter
	failed := silent
	failed.Failed = true
	for _, tc := range []struct {
		name           string
		target, listed int
		container      string
		codec          string
		away           UpstreamHealth
		encode, apple  bool
		card           time.Duration // when the reconnect screen comes; 0 never
		end            time.Duration // when the channel ends; 0 not in two minutes
		back           time.Duration // when the provider's next segment is there
		passed         bool          // the provider's own playlist, passed on
	}{
		{"TS", 2, 12, "ts", "hevc", silent, false, false, 0, 51 * time.Second, 0, false},
		{"fMP4", 2, 12, "m4s", "hevc", silent, false, false, 0, 51 * time.Second, 0, false},
		{"back after 20 s", 2, 12, "m4s", "hevc", silent, false, false, 0, 0, 20 * time.Second, false},
		{"input failed", 2, 12, "m4s", "hevc", failed, false, false, 0, 51 * time.Second, 0, false},
		{"target 6 s", 6, 6, "m4s", "hevc", silent, false, false, 0, 63 * time.Second, 0, false},
		{"only just begun", 2, 2, "m4s", "hevc", silent, false, false, 0, 14 * time.Second, 0, false},
		{"changing to H.264", 2, 12, "m4s", "hevc", silent, true, false, 0, 51 * time.Second, 0, false},
		{"the provider sends", 2, 12, "m4s", "hevc", sending, false, false, 0, 0, 0, false},
		{"the provider's own playlist", 2, 12, "m4s", "hevc", silent, false, false, 51 * time.Second, 0, 0, true},
		{"the provider's own playlist, back after 20 s", 2, 12, "m4s", "hevc", silent, false, false, 0, 0, 20 * time.Second, true},
		{"H.264", 2, 12, "m4s", "h264", silent, false, false, 2250 * time.Millisecond, 0, 0, false},
		{"H.264 in TS", 2, 12, "ts", "h264", silent, false, false, 2250 * time.Millisecond, 0, 0, false},
		{"Apple's player", 2, 12, "m4s", "hevc", silent, false, true, 2250 * time.Millisecond, 0, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := time.Unix(1_000_000, 0)
			target := time.Duration(tc.target) * time.Second
			tl := newOwnedTimeline("hevc", slog.New(slog.DiscardHandler), func() time.Time { return clock }, 0,
				func(slateProfile) *slateClip { return &slateClip{ext: "ts", dur: 2 * time.Second, data: slateTS(0)} })
			stopped := false
			if !tc.passed {
				tl.stopRecovery = func() { stopped = true }
			}
			health := sending
			tl.inputHealth = func() (UpstreamHealth, bool) { return health, true }
			tl.setRelayOutputDeadline(false, true, tc.container == "m4s")
			tl.leavesStill.Store(tc.apple)
			tl.expectStart(1, target)
			piece := func() *ownedSegment {
				seg := &ownedSegment{ext: tc.container, dur: target}
				if tc.container == "m4s" {
					seg.mapRes = "init"
				} else {
					seg.format = mediaFormat{known: true, video: tc.codec}
				}
				return seg
			}
			tl.addResource("init", []byte(map[string]string{"hevc": "hvc1....hvcC", "h264": "avc1....avcC"}[tc.codec]), "video/mp4")
			for range tc.listed {
				tl.ingest(piece())
				clock = clock.Add(target)
			}
			clock = clock.Add(-target)
			health = tc.away
			if tc.encode {
				tl.setRelayOutputDeadline(true, false, false)
				tl.producerChanging()
			}
			list := func() string {
				_, segs := parseOwned(t, tl.render(func(seq int64, _ string) string { return strconv.FormatInt(seq, 10) }, func(name string) string { return name }))
				return fmt.Sprint(segs[0].seq, len(segs))
			}
			began, last := clock, list()
			changed := clock
			for ; clock.Before(began.Add(2 * time.Minute)); clock = clock.Add(50 * time.Millisecond) {
				tl.tickLocked(clock)
				if tl.slateSegments > 0 {
					if at := clock.Sub(began); tc.card == 0 || at < tc.card-500*time.Millisecond || at > tc.card+500*time.Millisecond {
						t.Fatalf("a reconnect screen after %s, want %s", at, tc.card)
					}
					// It stands until the provider is back.
					for until := clock.Add(20 * time.Second); clock.Before(until); clock = clock.Add(50 * time.Millisecond) {
						tl.tickLocked(clock)
						if clock.Sub(tl.lastAt) > target+300*time.Millisecond {
							t.Fatal("the reconnect screen did not go on")
						}
					}
					return
				}
				if stopped {
					if at := clock.Sub(began); tc.end == 0 || at < tc.end-500*time.Millisecond || at > tc.end+500*time.Millisecond {
						t.Fatalf("the channel ended after %s, want %s", at, tc.end)
					}
					if tl.relayFailure() == nil {
						t.Fatal("the app is not told that the channel ended")
					}
					return
				}
				if now := list(); now != last {
					last, changed = now, clock
				} else if len(tl.window) > lateListKeeps && clock.Sub(changed) >= 7*target/2 {
					t.Fatalf("the playlist stood still for %s", clock.Sub(changed))
				}
				if tc.back > 0 && clock.Sub(began) >= tc.back {
					tl.ingest(piece())
					if end := tl.window[len(tl.window)-1]; end.disc || end.seq != int64(tc.listed) {
						t.Fatalf("the next segment is listed as %d, discontinuity %t", end.seq, end.disc)
					}
					return
				}
			}
			if tc.card != 0 || tc.end != 0 || tc.back != 0 {
				t.Fatal("neither the reconnect screen nor the end came")
			}
		})
	}
}
