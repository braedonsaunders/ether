package livetv

import (
	"log/slog"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/transcode"
)

func TestOwnedTimelineReleasesShortCuts(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		tl := newOwnedTimeline("variable", slog.New(slog.DiscardHandler), time.Now, 0, nil)
		tl.target = 6 * time.Second
		tl.dvrWindow = time.Hour
		tl.dvr = transcode.NewLiveDVRCache(dir, func() int64 { return 1 << 20 }).Open()
		defer tl.dvr.Close()
		peak := 0
		for i := range 200 {
			// Longer cuts following short ones can move several pieces into history at once.
			dur := time.Duration(1+i%6) * time.Second
			seg := &ownedSegment{dur: dur, ext: "ts", data: []byte{byte(i)}}
			tl.appendLocked(seg, time.Now())
			synctest.Wait()
			if !seg.disk.Ready() || len(tl.window) != i+1 {
				t.Fatal("missing rewind history")
			}
			keep := tl.liveSegmentCountLocked()
			resident := 0
			for _, piece := range tl.history {
				if piece.data != nil {
					resident++
				}
			}
			for j, piece := range tl.window {
				if piece.data != nil {
					resident++
				} else if j >= len(tl.window)-keep {
					t.Fatal("discarded live piece")
				}
			}
			peak = max(peak, resident-keep)
		}
		if peak > ownedHistory {
			t.Errorf("retained up to %d extra pieces beyond the live window", peak)
		}
	})
}

func TestOwnedTimelinePreviousPlaylist(t *testing.T) {
	for _, tc := range []struct {
		name               string
		budget             int64
		seconds, blockCall int
	}{
		{"one piece", 1, 1, 0},
		{"third pending", 100, 1, 3},
		{"eviction after trim", 11, 2, 13},
		{"another writer", 13, 2, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				tl := newOwnedTimeline("previous", slog.New(slog.DiscardHandler), time.Now, 0, nil)
				tl.target, tl.windowSpan, tl.dvrWindow = 6*time.Second, 24*time.Second, time.Hour
				gate := make(chan struct{})
				calls := 0
				cache := transcode.NewLiveDVRCache(dir, func() int64 {
					calls++
					if calls == tc.blockCall {
						<-gate
					}
					return tc.budget
				})
				tl.dvr = cache.Open()
				defer tl.dvr.Close()
				released := false
				defer func() {
					if !released {
						close(gate)
					}
				}()
				publish := func(seconds int) {
					tl.appendLocked(&ownedSegment{dur: time.Duration(seconds) * time.Second, ext: "ts", data: []byte{byte(tl.nextSeq)}}, time.Now())
					synctest.Wait()
				}
				for range 24 / tc.seconds {
					publish(tc.seconds)
				}
				_, list := parseOwned(t, tl.render(func(seq int64, ext string) string { return strconv.FormatInt(seq, 10) + "." + ext }, func(name string) string { return name }))
				if len(list) != 24/tc.seconds || list[0].seq != 0 {
					t.Fatal("expected the playlist to start at zero")
				}
				publish(3 * tc.seconds)
				if tc.blockCall != 0 && calls != tc.blockCall {
					t.Errorf("writer at call %d, want %d", calls, tc.blockCall)
				}
				close(gate)
				released = true
				synctest.Wait()
				if tc.budget == 13 {
					other := cache.Open()
					defer other.Close()
					other.Save(0, []byte{99})
					synctest.Wait()
				}
				for _, entry := range list[:3] {
					seg, _, err := tl.segment(t.Context(), entry.seq)
					if err != nil || seg == nil || len(seg.data) != 1 || seg.data[0] != byte(entry.seq) {
						t.Errorf("previous playlist piece %d unavailable: %v", entry.seq, err)
					}
				}
			})
		})
	}
}

func TestOwnedTimelineWithoutDiskSpace(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		tl := newOwnedTimeline("no disk", slog.New(slog.DiscardHandler), time.Now, 0, nil)
		tl.target, tl.dvrWindow = 6*time.Second, time.Hour
		tl.dvr = transcode.NewLiveDVRCache(dir, func() int64 { return 0 }).Open()
		defer tl.dvr.Close()
		for i := range 200 {
			tl.appendLocked(&ownedSegment{dur: time.Duration(1+i%6) * time.Second, ext: "ts", data: []byte{byte(i)}}, time.Now())
			synctest.Wait()
			keep := tl.liveSegmentCountLocked()
			if len(tl.window) > keep || len(tl.history) > ownedHistory {
				t.Fatalf("piece %d: %d live (limit %d), %d history", i, len(tl.window), keep, len(tl.history))
			}
			for _, pieces := range [][]*ownedSegment{tl.window, tl.history} {
				for _, seg := range pieces {
					if len(seg.data) != 1 || seg.data[0] != byte(seg.seq) {
						t.Fatalf("lost memory-only piece %d at %d", seg.seq, i)
					}
				}
			}
		}
	})
}
