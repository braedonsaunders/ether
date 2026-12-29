package segcache

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// wholeFiles is a file pool whose files are all idle.
type wholeFiles struct {
	mu      sync.Mutex
	bytes   atomic.Int64
	recent  bool // used after any segment, not before
	held    atomic.Int64
	evicted atomic.Int64
}

func (p *wholeFiles) WithAllocation(_ context.Context, fn func(int64, int64, FileCandidates) error) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.held.Add(1) > 10000 {
		return errors.New("a sweep that does not end")
	}
	return fn(p.bytes.Load(), 0, func() ([]FileCandidate, error) {
		if p.bytes.Load() == 0 {
			return nil, nil
		}
		used := time.Unix(1, 0)
		if p.recent {
			used = time.Now().Add(time.Hour)
		}
		return []FileCandidate{{LastUsed: used, Evict: func() (int64, error) {
			p.evicted.Add(1)
			return p.bytes.Swap(0), nil
		}}}, nil
	})
}

func (p *wholeFiles) FileUsage() (int64, int64, error) { return p.bytes.Load(), 0, nil }

func openIndexed(t *testing.T, budget int64) *Cache {
	t.Helper()
	c := openT(t, t.TempDir(), budget)
	if err := c.Account(context.Background()); err != nil {
		t.Fatal(err)
	}
	return c
}

func attachFiles(c *Cache, size int64) *wholeFiles {
	pool := &wholeFiles{}
	pool.bytes.Store(size)
	c.SetFilePool(pool)
	return pool
}

func segmentBytes(c *Cache) int64 {
	used, _ := c.SegmentUsage()
	return used
}

var sweepPolicies = []Policy{{Mode: "lru"}, {Mode: "adaptive", ReplayBoost: time.Hour}}

func TestSweepCountsWholeFiles(t *testing.T) {
	const budget, size = 10000, 50
	for _, tc := range []struct{ files, start, goal int64 }{ // percent of the budget
		{0, 95, 90}, {4, 91, 86}, {6, 89, 84}, {20, 75, 70},
		{50, 45, 40}, {85, 10, 5}, {89, 6, 3}, {91, 4, 2},
		{95, 5, 5}, // no sweep even at capacity
		{97, 3, 3},
	} {
		for _, policy := range sweepPolicies {
			t.Run(fmt.Sprintf("%d%% files/%s", tc.files, policy.Mode), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					c := openIndexed(t, budget)
					c.SetPolicy(policy)
					pool := attachFiles(c, tc.files*budget/100)
					last := tc.start*budget/100/size - 1
					for seg := range int(last) {
						mustPut(t, c, "film", seg, make([]byte, size))
					}
					synctest.Wait() // the worker is done
					if got := segmentBytes(c); got != last*size {
						t.Fatalf("swept before the start: %d bytes of segments, want %d", got, last*size)
					}
					signals := c.evictReq.Load()
					mustPut(t, c, "film", int(last), make([]byte, size))
					synctest.Wait() // the worker is done
					if tc.files > 0 && tc.start != tc.goal {
						if got := segmentBytes(c); got != tc.start*budget/100 || c.AdmissibleRoom() != 0 {
							t.Fatalf("swept past an older file: %d bytes of segments", got)
						}
						// Once the file is used again, the segments are older.
						pool.mu.Lock()
						pool.recent = true
						pool.mu.Unlock()
						c.evictWorkerPass()
					}
					if got := segmentBytes(c); got != tc.goal*budget/100 {
						t.Errorf("%d bytes of segments left, want %d", got, tc.goal*budget/100)
					}
					if tc.start == tc.goal {
						if c.evictReq.Load() != 0 {
							t.Error("files at or above the high mark woke the worker")
						}
					} else {
						if got := c.evictReq.Load(); got != signals+1 {
							t.Errorf("%d signals for one sweep", got-signals)
						}
						want := highWatermark(budget) - 1 - segmentBytes(c) - pool.bytes.Load()
						if got := c.AdmissibleRoom(); got != want || got <= 0 {
							t.Errorf("room %d after the sweep, want %d", got, want)
						}
						if !c.Has("film", int(last)) || c.Has("film", 0) {
							t.Error("the sweep did not take the oldest segments")
						}
					}
					if pool.evicted.Load() != 0 {
						t.Error("the marks evicted a whole file")
					}
					checkInvariants(t, c)
				})
			})
		}
	}
}

// A full cache makes room for read-ahead without losing pinned or playing films.
func TestFullCacheWithWholeFilesKeepsRoomForAFilm(t *testing.T) {
	const budget, size = 10000, 50
	for _, files := range []int64{4, 6, 20} {
		for _, policy := range sweepPolicies {
			t.Run(fmt.Sprintf("%d%% files/%s", files, policy.Mode), func(t *testing.T) {
				c := openIndexed(t, 0)
				c.SetPolicy(policy)
				if err := c.Pin("pinned", "owner"); err != nil {
					t.Fatal(err)
				}
				c.Protect(func() map[string]bool { return map[string]bool{"playing": true} })
				for seg := range 10 {
					mustPut(t, c, "pinned", seg, payload("pinned", seg, 0, size))
					mustPut(t, c, "playing", seg, payload("playing", seg, 0, size))
				}
				for seg := range int((100-files)*budget/100/size) - 20 {
					mustPut(t, c, "old", seg, payload("old", seg, 0, size))
				}
				pool := &wholeFiles{recent: true} // so that no admission takes them
				pool.bytes.Store(files * budget / 100)
				c.SetFilePool(pool)
				c.SetBudget(budget)
				if used, _ := c.Usage(); used != budget || c.AdmissibleRoom() != 0 {
					t.Fatalf("fixture: %d bytes used and room for %d, want a full cache", used, c.AdmissibleRoom())
				}
				for seg := 10; seg < 100; seg++ { // 45% of the budget
					mustPut(t, c, "playing", seg, payload("playing", seg, 0, size))
					c.waitEvict()
					if c.AdmissibleRoom() <= 0 {
						t.Fatalf("no room after segment %d: %d bytes of segments, %d of files", seg, segmentBytes(c), pool.bytes.Load())
					}
				}
				for seg := range 100 {
					if !c.Has("playing", seg) || seg < 10 && !c.Has("pinned", seg) {
						t.Fatalf("protected or pinned segment %d is gone", seg)
					}
				}
				if pool.evicted.Load() != 0 {
					t.Error("a whole file was evicted")
				}
				checkInvariants(t, c)
			})
		}
	}
}

func TestSweepAndTheLastSegment(t *testing.T) {
	for _, tc := range []struct {
		name             string
		files, old, film int
		signals          uint64
		stays            bool
	}{
		{"last of two", 5600, 300, 3600, 1, true}, // the goal is 3400
		{"alone", 5600, 0, 3950, 0, true},
		{"empty pool", 0, 300, 9200, 1, false}, // the goal is 9000
		{"empty pool, alone", 0, 0, 9600, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := openIndexed(t, 10000)
			pool := attachFiles(c, int64(tc.files))
			pool.recent = true
			if tc.old > 0 {
				mustPut(t, c, "old", 0, payload("old", 0, 0, tc.old))
			}
			mustPut(t, c, "film", 0, payload("film", 0, 0, tc.film))
			c.waitEvict()
			if c.Has("old", 0) || c.Has("film", 0) != tc.stays {
				t.Errorf("old segment kept: %v, last one kept: %v, want false and %v", c.Has("old", 0), c.Has("film", 0), tc.stays)
			}
			if got := c.evictReq.Load(); got != tc.signals {
				t.Errorf("%d signals, want %d", got, tc.signals)
			}
			if pool.evicted.Load() != 0 {
				t.Error("the marks evicted a whole file")
			}
		})
	}
}

// Index large segments without writing hundreds of MiB to disk.
func indexMiB(c *Cache, sizes ...int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, size := range sizes {
		c.insertLocked(c.releaseLocked("film"), i, size<<20, int64(i+1))
	}
}

func TestSweepWithWholeFilesEndsWhenEverythingIsPinned(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := openIndexed(t, 400<<20)
		pool := attachFiles(c, 0)
		if err := c.Pin("film", "owner"); err != nil {
			t.Fatal(err)
		}
		indexMiB(c, 95)
		pool.bytes.Store(300 << 20)
		for seg := 95; seg < 97; seg++ {
			held := pool.held.Load()
			signals := c.evictReq.Load()
			mustPut(t, c, "film", seg, make([]byte, 1<<20))
			synctest.Wait() // the worker waits for a signal again
			if now := pool.held.Load(); now != held+2 {
				t.Errorf("a write and its sweep took the allocation lock %d times, want 2", now-held)
			}
			if got := c.evictReq.Load(); got != signals+1 {
				t.Errorf("%d signals for one write", got-signals)
			}
		}
		if got := segmentBytes(c); got != 97<<20 {
			t.Errorf("%d bytes of pinned segments left, want all", got)
		}
	})
}

func TestSweepFollowsWholeFilesThatChange(t *testing.T) {
	for _, tc := range []struct {
		name                             string
		budget, segments, files, changed int64 // MiB; changed from the second step on
		want                             int64 // MiB of segments left
	}{
		{"stay", 400, 96, 300, 300, 60},
		{"grow", 400, 96, 300, 310, 50},
		{"grow to the high watermark", 1600, 80, 1440, 1520, 48}, // no second step
		{"shrink", 400, 96, 300, 280, 64},                        // the first step was enough
		{"go", 400, 96, 300, 0, 64},
		{"go above the low mark", 1000, 940, 10, 0, 900},
		{"appear", 1000, 950, 0, 10, 890},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := openIndexed(t, tc.budget<<20)
			pool := attachFiles(c, 0)
			sizes := make([]int64, tc.segments)
			for i := range sizes {
				sizes[i] = 1
			}
			indexMiB(c, sizes...)
			c.mu.Lock()
			c.segmentReserved = 5 << 20 // never part of the segment goal
			c.mu.Unlock()
			pool.bytes.Store(tc.files << 20)
			c.beforeUnlink = func() { pool.bytes.Store(tc.changed << 20) }
			c.evictWorkerPass()
			if got := segmentBytes(c); got != tc.want<<20 {
				t.Errorf("%d MiB of segments left, want %d", got>>20, tc.want)
			}
			if pool.evicted.Load() != 0 {
				t.Error("the marks evicted a whole file")
			}
		})
	}
}

func TestSweepAfterFilesDisappear(t *testing.T) {
	c := openIndexed(t, 1000<<20)
	pool := attachFiles(c, 0)
	indexMiB(c, 32, 4, 904)
	pool.bytes.Store(10 << 20)
	c.beforeUnlink = func() { pool.bytes.Store(0) }
	c.evictWorkerPass()
	if got := segmentBytes(c); got != 904<<20 {
		t.Fatalf("%d MiB left, want the last 904 MiB segment", got>>20)
	}
}

func TestSweepDuringPublication(t *testing.T) {
	c := openIndexed(t, 1000)
	pool := attachFiles(c, 0)
	for i := range 15 {
		mustPut(t, c, "film", i, make([]byte, 50))
	}
	pool.bytes.Store(200)
	free := int64(125)
	c.SetDiskUsage(func() (int64, int64, error) { return 2000, free, nil })
	c.beforeRename = func(string) {
		free = 100 // the new segment is on disk, leaving exactly the reserve
		c.evictWorkerPass()
	}
	mustPut(t, c, "film", 15, make([]byte, 25))
	c.waitEvict()
	if pool.bytes.Load() != 200 || segmentBytes(c) != 775 {
		t.Fatalf("after publication: files %d, segments %d, want 200 and 775", pool.bytes.Load(), segmentBytes(c))
	}
	// A write that really needs the reserve can still take the idle file.
	c.beforeRename = nil
	mustPut(t, c, "film", 16, make([]byte, 10)) // still below the budget
	if pool.bytes.Load() != 0 {
		t.Error("admission left the oldest file in place")
	}
}

func TestSweepCountsReplacement(t *testing.T) {
	c := openIndexed(t, 1000)
	pool := attachFiles(c, 0)
	pool.recent = true
	for i, size := range []int{100, 450, 200} {
		mustPut(t, c, "film", i, make([]byte, size))
	}
	c.Protect(func() map[string]bool {
		// A replacement publishes after the worker chose its 700 byte goal.
		c.mu.Lock()
		c.insertLocked(c.rels["film"], 2, 20, c.now().UnixNano())
		c.mu.Unlock()
		return nil
	})
	pool.bytes.Store(200)
	c.evictWorkerPass()
	if got := segmentBytes(c); got != 570 {
		t.Fatalf("%d bytes left after replacement, want 570", got)
	}
}

func TestSweepLeavesDeferredFile(t *testing.T) {
	c := openIndexed(t, 1000<<20)
	indexMiB(c, 5, 5, 5, 5)
	// Files alone exceed the high mark. Taking one for the reserve would
	// leave 94% in use, still above the low mark on the pool's retry.
	policy := roomPolicy{watermarked: true, sweep: &sweep{}, disk: diskLimit{valid: true, bytes: 950 << 20}}
	files := func() ([]FileCandidate, error) {
		return []FileCandidate{{LastUsed: time.Unix(0, 0), Deferred: true, Evict: func() (int64, error) { return 40 << 20, nil }}}, nil
	}
	for _, size := range []int64{960, 920, 990} {
		err := c.makeRoom(size<<20, 0, 0, files, policy)
		if err != nil || policy.sweep.going || segmentBytes(c) != 20<<20 {
			t.Errorf("files %d MiB: %v, sweep started %v, %d MiB left", size, err, policy.sweep.going, segmentBytes(c)>>20)
		}
	}
}

func TestSweepMarksAgree(t *testing.T) {
	if start, _ := sweepGoal(math.MaxInt64, math.MaxInt64-1, 2); !start {
		t.Fatal("combined usage overflowed")
	}
	rng := rand.New(rand.NewPCG(1, 2))
	pool := &wholeFiles{}
	for range 200000 {
		budget := 1 + rng.Int64N(1<<rng.IntN(40))
		c := &Cache{budget: budget, used: rng.Int64N(budget + budget/4 + 1), segCount: 1 + rng.IntN(3)}
		var files int64
		switch rng.IntN(3) {
		case 0:
			files = rng.Int64N(budget + 1)
			c.files, c.filesKnown, c.fileAccounted = pool, true, files
		case 1:
			c.files, c.fileAccounted = pool, rng.Int64N(budget+1) // of an earlier pool
		}
		wakes := c.shouldWakeEvictLocked(0)
		trigger, target, limit := c.evictThresholdsLocked(0, false, true)
		if wakes != trigger || limit != budget || target < 0 || trigger && (c.used <= target || files >= highWatermark(budget) && files > 0) {
			t.Fatalf("budget %d, segments %d, files %d: goal %d, limit %d, wakes %v, starts %v", budget, c.used, files, target, limit, wakes, trigger)
		}
		if files != 0 {
			continue
		}
		high, low := highWatermark(budget), lowWatermark(budget)
		if want := c.used >= high && c.used > low && !(c.used <= budget && c.segCount <= 1); wakes != want || target != low {
			t.Fatalf("budget %d, %d segments of %d bytes: starts %v, want %v; goal %d, want %d", budget, c.segCount, c.used, wakes, want, target, low)
		}
	}
}

// Shared sweeps keep their segment marks. The local fallback counts files.
func TestSweepOfASharedCacheWithWholeFiles(t *testing.T) {
	const budget, size = 10000, 500
	for _, tc := range []struct{ files, evicted, left int64 }{
		{400, 1, 9000},
		{2000, 0, 8000},
	} {
		t.Run(fmt.Sprint(tc.files), func(t *testing.T) {
			c, _ := openSharedT(t, t.TempDir(), budget, "node-a")
			pool := attachFiles(c, tc.files)
			for seg := range int((budget - tc.files) / size) {
				mustPut(t, c, "film", seg, make([]byte, size))
				c.waitEvict()
			}
			if pool.evicted.Load() != tc.evicted || segmentBytes(c) != tc.left {
				t.Errorf("%d files evicted, %d bytes left, want %d and %d", pool.evicted.Load(), segmentBytes(c), tc.evicted, tc.left)
			}
		})
	}
	t.Run("local fallback", func(t *testing.T) {
		local := openIndexed(t, budget)
		attachFiles(local, 2000).recent = true
		c := &Cache{shared: &sharedCache{fallback: local}}
		for seg := range 15 { // 95% with the files
			mustPut(t, c, "film", seg, payload("film", seg, 0, size))
		}
		local.waitEvict()
		if got := segmentBytes(local); got != 7000 || c.AdmissibleRoom() != 499 {
			t.Errorf("%d bytes of segments left and room for %d, want 7000 and 499", got, c.AdmissibleRoom())
		}
	})
}

// The first file bounds each step, using the same replay credit as admission.
func TestSweepFileCutoff(t *testing.T) {
	for _, policy := range sweepPolicies {
		t.Run(policy.Mode, func(t *testing.T) {
			c := openIndexed(t, 1000)
			c.SetPolicy(policy)
			at := time.Unix(100, 0)
			c.now = func() time.Time { return at }
			mustPut(t, c, "old", 0, make([]byte, 10))
			mustPut(t, c, "replay", 0, make([]byte, 20))
			for range 2 {
				c.RecordPlay("replay", "Film", 20)
			}
			at = at.Add(time.Minute)
			mustPut(t, c, "new", 0, make([]byte, 720))
			calls := 0
			candidates := func() ([]FileCandidate, error) {
				calls++
				return []FileCandidate{
					{LastUsed: at.Add(-time.Second), Deferred: true},
					{LastUsed: at.Add(2 * time.Hour)},
				}, nil
			}
			p := roomPolicy{watermarked: true, sweep: &sweep{}}
			if err := c.makeRoom(199, 0, 0, candidates, p); err != nil || calls != 0 {
				t.Fatalf("before the mark: err %v, candidate lists %d", err, calls)
			}
			if err := c.makeRoom(200, 0, 0, candidates, p); err != nil || calls != 1 || p.sweep.more {
				t.Fatalf("at the mark: err %v, candidate lists %d, more %v", err, calls, p.sweep.more)
			}
			if err := c.deleteFiles(p.sweep.victims, false); err != nil {
				t.Fatal(err)
			}
			if c.Has("old", 0) || !c.Has("new", 0) || c.Has("replay", 0) != (policy.Mode == "adaptive") {
				t.Fatalf("old %v, replay %v, new %v", c.Has("old", 0), c.Has("replay", 0), c.Has("new", 0))
			}
		})
	}
}

func TestSweepCandidateError(t *testing.T) {
	c := openIndexed(t, 1000<<20)
	indexMiB(c, 750)
	failed := errors.New("cannot list files")
	candidates := func() ([]FileCandidate, error) { return nil, failed }
	p := roomPolicy{watermarked: true, sweep: &sweep{}}
	if err := c.makeRoom(200<<20, 0, 0, candidates, p); err != nil {
		t.Fatalf("listed files for the last segment: %v", err)
	}
	indexMiB(c, 100, 650)
	if err := c.makeRoom(200<<20, 0, 0, candidates, p); !errors.Is(err, failed) || segmentBytes(c) != 750<<20 {
		t.Fatalf("candidate error: %v, %d MiB left", err, segmentBytes(c)>>20)
	}
}
