package segcache

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"
)

func TestSweepCountsWholeFiles(t *testing.T) {
	const budget = 1000
	for _, tc := range []struct{ files, start, goal int }{ // percent of budget
		{0, 95, 90}, {4, 91, 86}, {6, 89, 84}, {20, 75, 70},
		{85, 10, 5}, {89, 6, 3}, {91, 4, 2},
		{95, 5, 5}, {97, 3, 3}, // no sweep even at capacity
	} {
		for _, mode := range []string{"lru", "adaptive"} {
			t.Run(fmt.Sprintf("%d%% files/%s", tc.files, mode), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					c := previewCacheT(t, false, budget)
					c.SetPolicy(Policy{Mode: mode, ReplayBoost: time.Hour})
					c.SetFilePool(&fixedFilePool{accounted: int64(tc.files * 10)})
					for i := range tc.start - 1 {
						mustPut(t, c, "film", i, make([]byte, 10))
					}
					synctest.Wait()
					if used, _ := c.SegmentUsage(); used != int64(tc.start-1)*10 || c.evictReq.Load() != 0 {
						t.Fatalf("early sweep with %d segment bytes", used)
					}
					play(t, c, "film", tc.start-1, 10)
					if used, _ := c.SegmentUsage(); used != int64(tc.goal*10) {
						t.Errorf("left %d segment bytes, want %d", used, tc.goal*10)
					}
					if tc.start == tc.goal {
						if c.evictReq.Load() != 0 {
							t.Error("files alone at or above the high mark woke the worker")
						}
						return
					}
					if c.Has("film", 0) || !c.Has("film", tc.start-1) {
						t.Error("expected the oldest segments to go first")
					}
					if got, want := c.AdmissibleRoom(), highWatermark(budget)-1-int64((tc.goal+tc.files)*10); got != want {
						t.Errorf("room %d, want %d", got, want)
					}
				})
			})
		}
	}
}

func TestSweepWholeFilesBetweenSteps(t *testing.T) {
	c := previewCacheT(t, false, 1000<<20)
	pool := &fixedFilePool{accounted: 200 << 20}
	c.SetFilePool(pool)
	// The first step leaves 718 MiB, below the start but above the new
	// goal of 710 MiB. No need to write the large pieces to disk.
	c.mu.Lock()
	for i, size := range []int64{32, 8, 10, 700} {
		c.insertLocked(c.releaseLocked("film"), i, size<<20, int64(i+1))
	}
	c.mu.Unlock()
	c.beforeUnlink = func() { pool.accounted = 190 << 20 }
	c.evictWorkerPass()
	if got, _ := c.SegmentUsage(); got != 710<<20 {
		t.Errorf("left %d MiB, want 710", got>>20)
	}
}

func TestSweepWholeFilesKeepsLastSegment(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := previewCacheT(t, false, 1000)
		c.SetFilePool(&fixedFilePool{accounted: 200})
		play(t, c, "old", 0, 10)
		play(t, c, "film", 0, 740)
		if c.Has("old", 0) || !c.Has("film", 0) {
			t.Error("only the last segment should remain")
		}
	})
}

func TestSweepWholeFilesAndPreviews(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := previewCacheT(t, false, 1000)
		c.SetFilePool(&fixedFilePool{accounted: 200})
		watch(t, c, "playing")
		putPicture(t, c, "playing", 0, 1)
		putPicture(t, c, "idle", 0, 1)
		play(t, c, "old", 0, 40)
		play(t, c, "film", 0, 690)
		if c.Has("old", 0) || c.Has("idle", 0) || !c.Has("playing", 0) || !c.Has("film", 0) {
			t.Error("sweep should give up the idle picture and old segment, keeping the live share")
		}
		if room := c.AdmissibleRoom(); room != 59 {
			t.Errorf("room %d, want 59 excluding the live picture", room)
		}
		if err := putPreview(c, "playing", 1, 10); err != nil {
			t.Fatalf("preview in the recovered space: %v", err)
		}
	})
}

// oldFilePool has one idle file, older than every segment.
type oldFilePool struct{ passes, evicted int }

func (*oldFilePool) FileUsage() (int64, int64, error) { return 200 << 20, 0, nil }

func (pool *oldFilePool) WithAllocation(_ context.Context, fn func(int64, int64, FileCandidates) error) error {
	if pool.passes++; pool.passes > 10 {
		return errors.New("the sweep never ends")
	}
	return fn(200<<20, 0, func() ([]FileCandidate, error) {
		return []FileCandidate{{LastUsed: time.Unix(0, 1), Evict: func() (int64, error) {
			pool.evicted++
			return 200 << 20, nil
		}}}, nil
	})
}

// More than one step is wanted, but the oldest file stops the first.
func TestSweepEndsAtOldestFile(t *testing.T) {
	c := previewCacheT(t, false, 1000<<20)
	pool := &oldFilePool{}
	c.SetFilePool(pool)
	c.mu.Lock()
	for i := range 760 {
		c.insertLocked(c.releaseLocked("film"), i, 1<<20, int64(i+2))
	}
	c.mu.Unlock()
	pool.passes = 0
	c.evictWorkerPass()
	if used, _ := c.SegmentUsage(); pool.passes == 0 || pool.passes > 2 || pool.evicted != 0 || used != 760<<20 {
		t.Errorf("%d passes, %d files evicted, %d MiB of segments left", pool.passes, pool.evicted, used>>20)
	}
}

func TestLongestFailedFile(t *testing.T) {
	for _, tc := range []struct {
		failed []int64 // seconds, 0 for an ordinary file
		want   int
	}{
		{nil, -1}, {[]int64{0, 3}, -1}, {[]int64{5}, 0}, {[]int64{5, 3, 4}, 1},
		{[]int64{5, 0, 3}, 0}, {[]int64{5, 4, 0, 3}, 1},
	} {
		var files []FileCandidate
		for _, at := range tc.failed {
			file := FileCandidate{}
			if at != 0 {
				file.FailedAt = time.Unix(at, 0)
			}
			files = append(files, file)
		}
		if got := longestFailed(files); got != tc.want {
			t.Errorf("%v: file %d, want %d", tc.failed, got, tc.want)
		}
	}
}
