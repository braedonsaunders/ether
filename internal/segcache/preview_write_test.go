package segcache

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// serialPool gives one allocation at a time, as the file store does. Whoever would
// have to wait for it gets an error instead, so a test fails rather than hangs.
type serialPool struct {
	fixedFilePool
	mu sync.Mutex
}

var errPoolWait = errors.New("would have waited for the allocation")

func (pool *serialPool) WithAllocation(ctx context.Context, fn func(int64, int64, FileCandidates) error) error {
	if !pool.mu.TryLock() {
		return errPoolWait
	}
	defer pool.mu.Unlock()
	return pool.fixedFilePool.WithAllocation(ctx, fn)
}

// writtenCtx runs a function once the picture's file is written, before its last check.
type writtenCtx struct {
	context.Context
	asked int
	then  func()
}

func (ctx *writtenCtx) Err() error {
	if ctx.asked++; ctx.asked == 2 {
		ctx.then()
	}
	return ctx.Context.Err()
}

// putPreviewThen is putPreview with a function for a writtenCtx.
func putPreviewThen(c *Cache, id string, seg, size int, then func()) error {
	ctx := &writtenCtx{Context: context.Background(), then: then}
	return previews(c).PutPreviewParts(ctx, id, seg, [8]byte{1}, nil, make([]byte, size))
}

func writeModes(t *testing.T, run func(*testing.T, bool)) {
	t.Helper()
	previewModes(t, func(t *testing.T, pooled bool) {
		synctest.Test(t, func(t *testing.T) { run(t, pooled) })
	})
}

func marginCacheT(t *testing.T, pooled bool, budget, margin int64) *Cache {
	t.Helper()
	c := previewCacheT(t, false, budget)
	c.previewMargin = margin
	if pooled {
		c.SetFilePool(&serialPool{})
	}
	watch(t, c, "film")
	t.Cleanup(func() { checkPreviewsDone(t, c) })
	return c
}

// checkPreviewsDone looks for what a finished write must not leave behind.
func checkPreviewsDone(t *testing.T, c *Cache) {
	t.Helper()
	if n := len(c.segmentLocks.held) + len(c.ownerLocks.held); n+len(c.previewWrites) != 0 || c.roomUnlinkBytes != 0 {
		t.Errorf("left behind: %d writes, %d locks, %d bytes", len(c.previewWrites), n, c.roomUnlinkBytes)
	}
	if tmp := temporaries(c); len(tmp) != 0 {
		t.Errorf("temporary files left: %v", tmp)
	}
}

func temporaries(c *Cache) []string {
	tmp, _ := filepath.Glob(filepath.Join(c.dataDir, "*", "*", "*"+tmpExt))
	return tmp
}

func putPreview(c *Cache, id string, seg, size int) error {
	return previews(c).PutPreviewParts(context.Background(), id, seg, [8]byte{1}, nil, bytes.Repeat([]byte("p"), size))
}

// whileRenaming runs fn while the next write stands in its rename.
func whileRenaming(t *testing.T, c *Cache, fn func()) {
	t.Helper()
	synctest.Wait() // for the sweep of the writes before
	ran := false
	c.beforeRename = func(string) {
		c.beforeRename, ran = nil, true
		mustBeFree(t, c)
		fn()
	}
	t.Cleanup(func() {
		if !ran {
			t.Error("no rename")
		}
	})
}

// play writes a piece and waits for the sweep that it may start.
func play(t *testing.T, c *Cache, id string, seg, size int) {
	t.Helper()
	mustPut(t, c, id, seg, make([]byte, size))
	synctest.Wait()
}

func pin(t *testing.T, c *Cache, pins ...string) {
	t.Helper()
	for i := 0; i < len(pins); i += 2 {
		if err := c.Pin(pins[i], pins[i+1]); err != nil {
			t.Fatal(err)
		}
	}
}

// setBudget changes the budget without the sweep that SetBudget runs.
func setBudget(c *Cache, budget int64) {
	c.mu.Lock()
	c.budget = budget
	c.publishRoomLocked()
	c.mu.Unlock()
}

func allocationFree(c *Cache) bool {
	pool, ok := c.files.(*serialPool)
	if ok && !pool.mu.TryLock() {
		return false
	}
	if ok {
		pool.mu.Unlock()
	}
	return true
}

func mustBeFree(t *testing.T, c *Cache) {
	t.Helper()
	owner := c.ownerLocks.key("film")
	if !allocationFree(c) || !c.evictMu.TryLock() || !owner.TryLock() {
		t.Fatal("the disk work of a picture holds a lock that a play needs")
	}
	owner.Unlock()
	c.evictMu.Unlock()
}

func noFile(t *testing.T, c *Cache, id string, seg int) {
	t.Helper()
	if _, err := os.Lstat(segPath(c, id, seg)); !errors.Is(err, os.ErrNotExist) || c.Has(id, seg) {
		t.Errorf("piece %d of %q is still there: %v", seg, id, err)
	}
}

// The same plays, once with two pictures on their way to the disk and once without:
// every answer, every victim and every figure is the same, also from a full cache on.
func TestPreviewWritesAreInvisibleToPlayback(t *testing.T) {
	plays := func(t *testing.T, pooled, full, pictures bool, seed uint64) (log []string) {
		synctest.Test(t, func(t *testing.T) {
			c := marginCacheT(t, pooled, 1000, 20)
			pin(t, c, "film", livePlaybackPin)
			// The fake disk omits both 10-byte temporaries. At 2000 bytes
			// seed 6 reports 20 more bytes of limit with identical room and
			// pieces. Keep the floor clear and compare every figure exactly.
			// TestPreviewTemporaryDiskSpace covers a binding floor.
			volume := &fakeVolume{total: 2400, cache: func() int64 { used, _ := c.SegmentUsage(); return used }}
			volume.other.Store(700)
			c.SetDiskUsage(volume.usage)
			let, done := make(chan struct{}), make(chan error, maxPreviewWriters)
			c.beforeRename = func(id string) {
				if id == "film" {
					<-let
				}
			}
			if pictures {
				for i := range maxPreviewWriters {
					ctx := t.Context()
					if i == 1 {
						ctx = &writtenCtx{Context: ctx, then: func() { <-let }}
					}
					go func() { done <- previews(c).PutPreviewParts(ctx, "film", i, [8]byte{1}, nil, make([]byte, 10)) }()
					synctest.Wait()
				}
				if n := len(temporaries(c)); n != maxPreviewWriters {
					close(let)
					t.Fatalf("%d pictures under way: %v", n, <-done)
				}
			}
			if full {
				setBudget(c, 2000)
				for i := range 20 {
					mustPut(t, c, "r0", i, make([]byte, 50))
				}
				setBudget(c, 1000)
				if used, limit := c.Usage(); used != limit {
					t.Fatalf("%d of %d bytes used", used, limit)
				}
			}
			rng := rand.New(rand.NewPCG(seed, 1))
			for range 150 {
				id := fmt.Sprint("r", rng.IntN(5))
				var answer any
				switch op := rng.IntN(20); op {
				case 0:
					c.SetBudget(int64(700 + rng.IntN(500)))
				case 1:
					answer = c.Pin(id, []string{"owner", livePlaybackPin}[rng.IntN(2)])
				case 2, 3:
					answer = []any{c.Unpin(id, "owner"), c.Unpin(id, livePlaybackPin)}
				case 4:
					answer = c.Remove(id)
				case 5:
					volume.other.Store(int64(600 + rng.IntN(300)))
				case 6:
					// Another release is being removed all the while.
					c.evictMu.Lock()
					answer = c.Put(id, rng.IntN(20), make([]byte, 1+rng.IntN(60)))
					c.evictMu.Unlock()
				case 7, 8:
					_, answer = c.Get(id, rng.IntN(20))
				default:
					answer = c.Put(id, rng.IntN(20), make([]byte, 1+rng.IntN(60)))
				}
				if pictures && c.PreviewRoom("film", [8]byte{1}, 25) == nil {
					t.Fatal("room for more than the share")
				}
				synctest.Wait()
				var have []string
				c.mu.Lock()
				for id, r := range c.rels {
					for seg, e := range r.segs {
						have = append(have, fmt.Sprint(id, "/", seg, "/", e.size))
					}
				}
				c.mu.Unlock()
				slices.Sort(have)
				log = append(log, fmt.Sprint(answer, c.AdmissibleRoom(), c.UsageLimit(), c.Metrics(), have))
			}
			close(let)
			if pictures {
				for range maxPreviewWriters {
					<-done
				}
			}
		})
		return log
	}
	previewModes(t, func(t *testing.T, pooled bool) {
		refused := 0
		for seed := range uint64(20) {
			full := seed%2 == 1
			want, got := plays(t, pooled, full, false, seed), plays(t, pooled, full, true, seed)
			for i := range want {
				if got[i] != want[i] {
					t.Fatalf("seed %d, play %d:\nwith pictures %s\nwithout       %s", seed, i, got[i], want[i])
				}
				if bytes.Contains([]byte(want[i]), []byte(ErrPoolFull.Error())) {
					refused++
				}
			}
		}
		if pooled && refused == 0 {
			t.Error("no play met a full pool")
		}
	})
}

func TestPreviewRenameAllowsPlayback(t *testing.T) {
	writeModes(t, func(t *testing.T, pooled bool) {
		c := marginCacheT(t, pooled, 1000, 0)
		mustPut(t, c, "old", 0, make([]byte, 10))
		mustPut(t, c, "held", 0, make([]byte, 920))
		pin(t, c, "held", "owner", "film", livePlaybackPin)
		whileRenaming(t, c, func() {
			if len(c.writers) != 0 || c.Has("film", 1) {
				t.Error("a picture has the place of a play, or is there before its file is")
			}
			play(t, c, "film", 0, 50) // the sweep for it takes the ordinary piece
			if c.Has("old", 0) {
				t.Error("no room was needed")
			}
		})
		if err := putPreview(c, "film", 1, 10); !errors.Is(err, core.ErrPreviewBusy) {
			t.Fatal(err)
		}
		noFile(t, c, "film", 1)
		if used, _ := c.Usage(); used != 970 || !c.Has("film", 0) {
			t.Fatalf("%d bytes used", used)
		}
	})
}

// A full cache with a budget, a play that goes on writing and the worker that sweeps
// from 95 to 90% behind it. One picture is tried after each round of the play until it
// is in. It is the scale of 3 GiB and pieces of 512 KiB: one byte stands for a piece.
func TestPreviewsInAFullCache(t *testing.T) {
	const (
		budget   = 6144
		margin   = 16
		pictures = 100
	)
	mark := int(highWatermark(budget))
	for _, tc := range []struct {
		name         string
		fill, burst  int
		tries, worst int // for all pictures, and the most for one
	}{
		{"full", budget, 1, 100, 1},
		{"full, bursts", budget, 4, 104, 5},
		{"before the sweep", mark - 1 - margin, 1, 116, 17},
		{"before the sweep, bursts", mark - 1 - margin, 4, 108, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeModes(t, func(t *testing.T, pooled bool) {
				c := marginCacheT(t, pooled, budget, margin)
				pin(t, c, "film", livePlaybackPin)
				c.mu.Lock()
				for i := range tc.fill {
					c.insertLocked(c.releaseLocked("old"), i, 1, int64(i+1))
				}
				c.mu.Unlock()
				tries, worst, tried, piece := 0, 0, 0, 0
				for in := 0; in < pictures; {
					for range tc.burst {
						play(t, c, "film", piece, 1)
						piece++
					}
					evicted, asked := c.Metrics().EvictedBytes, c.evictReq.Load()
					err := putPreview(c, "film", 1<<20+in, 1)
					synctest.Wait()
					if c.Metrics().EvictedBytes != evicted || c.evictReq.Load() != asked || c.roomUnlinkBytes != 0 {
						t.Fatal("a picture dropped something or woke the sweep")
					}
					tries++
					tried++
					if err == nil {
						worst, tried = max(worst, tried), 0
						in++
					} else if !errors.Is(err, core.ErrPreviewBusy) || tried > budget {
						t.Fatalf("picture %d, try %d: %v", in, tried, err)
					}
				}
				if tries != tc.tries || worst != tc.worst {
					t.Errorf("%d pictures in after %d tries, at most %d for one; want %d and %d", pictures, tries, worst, tc.tries, tc.worst)
				}
				if c.previewUsed.Load() != pictures || c.ReleaseBytes("film") != int64(pictures+piece) {
					t.Error("a piece of the film went")
				}
			})
		})
	}
}

// Whole files that fill the cache, or a volume at its reserve, never let the room come
// back. The pictures are refused for now, and leave everything alone.
func TestPreviewsWithoutRoom(t *testing.T) {
	for _, tc := range []struct {
		name   string
		pooled bool
		files  int64
		disk   bool
	}{
		{"whole files", true, 200, false}, {"reserve", false, 0, true}, {"pool reserve", true, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := marginCacheT(t, false, 1000, 0)
				if tc.pooled {
					c.SetFilePool(&fixedFilePool{accounted: tc.files})
				}
				if tc.disk {
					c.SetBudget(100000)
					v := &fakeVolume{total: 2000, cache: func() int64 { used, _ := c.SegmentUsage(); return used }}
					v.other.Store(900) // and 100 are the reserve
					c.SetDiskUsage(v.usage)
				}
				pin(t, c, "film", livePlaybackPin)
				for i := range 200 - tc.files/10 {
					play(t, c, "old", int(i), 10)
				}
				if used, _ := c.Usage(); used != 1000 {
					t.Fatalf("%d bytes used", used)
				}
				for i := range 50 {
					play(t, c, "film", i, 10)
					evicted, asked := c.Metrics().EvictedBytes, c.evictReq.Load()
					err := putPreview(c, "film", 100+i, 10)
					synctest.Wait()
					if !errors.Is(err, core.ErrPreviewBusy) || previews(c).PreviewRoom("film", [8]byte{1}, 10) == nil {
						t.Fatalf("no room, and got %v", err)
					}
					if c.Metrics().EvictedBytes != evicted || c.evictReq.Load() != asked || c.roomUnlinkBytes != 0 {
						t.Fatal("a refused picture dropped something or woke the sweep")
					}
				}
			})
		})
	}
}

// A picture begins with the margin beside it and may be placed without. So a play can
// use the margin up meanwhile, but not more.
func TestPreviewMarginIsForPlayback(t *testing.T) {
	for over, want := range []error{nil, core.ErrPreviewBusy} {
		t.Run(fmt.Sprint("over ", over), func(t *testing.T) {
			writeModes(t, func(t *testing.T, pooled bool) {
				c := marginCacheT(t, pooled, 1000, 20)
				mustPut(t, c, "held", 0, make([]byte, 914)) // 35 below the mark
				if err := putPreview(c, "film", 0, 16); !errors.Is(err, core.ErrPreviewBusy) {
					t.Fatalf("a picture on the margin: %v", err)
				}
				err := putPreviewThen(c, "film", 0, 15, func() { play(t, c, "play", 0, 20+over) })
				if !errors.Is(err, want) || c.Has("film", 0) != (want == nil) {
					t.Fatal(err)
				}
				if !c.Has("play", 0) || c.Metrics().EvictedBytes != 0 {
					t.Fatal("something went")
				}
			})
		})
	}
}

// Playback finishes even if the picture never finishes its disk operation.
func TestPreviewSamePieceIsPlaybacks(t *testing.T) {
	writeModes(t, func(t *testing.T, pooled bool) {
		c := marginCacheT(t, pooled, 1000, 20)
		whileRenaming(t, c, func() {
			st := c.segmentLock("film", 1)
			if !st.TryLock() {
				t.Fatal("picture blocks playback")
			}
			st.Unlock()
			mustPut(t, c, "film", 1, []byte("play"))
		})
		if err := putPreview(c, "film", 1, 20); !errors.Is(err, core.ErrPreviewTaken) {
			t.Fatal(err)
		}
		if got, ok := c.Get("film", 1); !ok || string(got) != "play" || c.ReleaseBytes("film") != 4 || c.previewUsed.Load() != 0 {
			t.Fatalf("the play's piece is lost: %q", got)
		}
	})
}

func TestPreviewsUnderWayCountForPictures(t *testing.T) {
	const film = 400 << 20
	for _, tc := range []struct {
		name         string
		held, budget int64
		fits         int64 // beside one picture of 10 bytes
		id           string
		want         error
	}{
		{"share", 0, 1000, 10, "other", core.ErrPreviewBusy},
		{"room", 914, 1000, 5, "other", core.ErrPreviewBusy},
		{"film", 0, 32 << 30, film - 10, "film", core.ErrPreviewFull},
		{"other film", 0, 32 << 30, film, "other", core.ErrPreviewFull},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeModes(t, func(t *testing.T, pooled bool) {
				c := marginCacheT(t, pooled, tc.budget, 20)
				watch(t, c, "other")
				if tc.held > 0 {
					mustPut(t, c, "held", 0, make([]byte, tc.held))
				}
				room := func(size int64) error {
					c.mu.Lock()
					defer c.mu.Unlock()
					return c.previewRoomLocked(&previewWrite{key: previewKey{tc.id, [8]byte{1}}, size: size}, c.previewMargin)
				}
				whileRenaming(t, c, func() {
					if fits, over := room(tc.fits), room(tc.fits+1); fits != nil || !errors.Is(over, tc.want) {
						t.Errorf("the first picture's bytes don't count: %v, %v", fits, over)
					}
					if tc.budget > 1000 {
						return
					}
					if err := putPreview(c, tc.id, 2, int(tc.fits)); err != nil {
						t.Error(err)
					}
				})
				if err := putPreview(c, "film", 1, 10); err != nil {
					t.Fatal(err)
				}
				if tc.budget == 1000 && c.previewUsed.Load() != 10+tc.fits || !c.Has("film", 1) {
					t.Fatalf("%d bytes of pictures", c.previewUsed.Load())
				}
			})
		})
	}
}

// With all the places of pictures taken the next one is refused. A play is not.
func TestPreviewWritersLeavePlaybackItsPlaces(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := marginCacheT(t, true, 1000, 20)
		let, done := make(chan struct{}), make(chan error, maxPreviewWriters)
		c.beforeRename = func(id string) {
			if id == "film" {
				<-let
			}
		}
		for i := range maxPreviewWriters {
			go func() { done <- putPreview(c, "film", i, 1) }()
			synctest.Wait()
		}
		if err := c.PreviewRoom("film", [8]byte{1}, 10); !errors.Is(err, core.ErrPreviewBusy) {
			t.Errorf("room before write: %v", err)
		}
		if err := putPreview(c, "film", 9, 1); !errors.Is(err, core.ErrPreviewBusy) {
			t.Error(err)
		}
		for i := range 2 * maxWriters {
			mustPut(t, c, "play", i, []byte{1})
		}
		close(let)
		for range maxPreviewWriters {
			if err := <-done; err != nil {
				t.Error(err)
			}
		}
	})
}

// A failed write leaves nothing behind and costs nothing.
func TestPreviewWriteFailure(t *testing.T) {
	for _, step := range []string{"write", "rename"} {
		t.Run(step, func(t *testing.T) {
			writeModes(t, func(t *testing.T, pooled bool) {
				c := marginCacheT(t, pooled, 1000, 20)
				mustPut(t, c, "old", 0, make([]byte, 910))
				path := segPath(c, "film", 1)
				if step == "write" {
					if err := os.RemoveAll(filepath.Dir(path)); err != nil {
						t.Fatal(err)
					}
				} else if err := os.MkdirAll(filepath.Join(path, "x"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := putPreview(c, "film", 1, 10); err == nil || errors.Is(err, core.ErrPreviewBusy) || errors.Is(err, core.ErrPreviewFull) {
					t.Fatalf("no failure of the disk: %v", err)
				}
				if used, _ := c.Usage(); used != 910 || c.AdmissibleRoom() != 39 || !c.Has("old", 0) {
					t.Errorf("%d bytes left", used)
				}
			})
		})
	}
}

// Only a play makes the folder of a release.
func TestPreviewMakesNoFolder(t *testing.T) {
	c := previewCacheT(t, false, 1000)
	pin(t, c, "film", livePlaybackPin)
	for _, known := range []bool{false, true} {
		if known { // as while its first play begins
			c.mu.Lock()
			c.releaseLocked("film")
			c.mu.Unlock()
		}
		if err := c.PreviewRoom("film", [8]byte{1}, 10); !errors.Is(err, core.ErrPreviewBusy) {
			t.Errorf("room before write: %v", err)
		}
		if err := putPreview(c, "film", 0, 10); !errors.Is(err, core.ErrPreviewBusy) {
			t.Fatal(err)
		}
		if _, err := os.Lstat(filepath.Dir(segPath(c, "film", 0))); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("a picture made a folder: %v", err)
		}
	}
	mustPut(t, c, "film", 1, []byte("play"))
	if err := putPreview(c, "film", 0, 10); err != nil {
		t.Fatal(err)
	}
}

// What changes while the file is written is seen by the last check.
func TestPreviewLastCheck(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*Cache) error
		want   error
	}{
		"piece":     {func(c *Cache) error { return c.Put("film", 0, []byte("play")) }, core.ErrPreviewTaken},
		"limit":     {func(c *Cache) error { return c.Put("play", 0, make([]byte, 940)) }, core.ErrPreviewBusy},
		"budget":    {func(c *Cache) error { c.SetBudget(400); return nil }, core.ErrPreviewFull},
		"off":       {func(c *Cache) error { c.SetPolicy(Policy{Mode: "off"}); return nil }, core.ErrPreviewFull},
		"pool":      {func(c *Cache) error { c.SetFilePool(&serialPool{}); return nil }, core.ErrPreviewBusy},
		"admission": {func(c *Cache) error { c.publishFileUsage(0); return nil }, core.ErrPreviewBusy},
		"ended":     {func(c *Cache) error { return c.Unpin("film", livePlaybackPin) }, core.ErrPreviewBusy},
		"deleting": {func(c *Cache) error {
			c.mu.Lock()
			defer c.mu.Unlock()
			c.rels["film"].deleting = map[int]int{0: 1}
			return nil
		}, core.ErrPreviewBusy},
		"removed": {func(c *Cache) error { return c.Remove("film") }, core.ErrPreviewBusy},
		"cleared": {func(c *Cache) error { // and played again
			err := errors.Join(c.Unpin("film", livePlaybackPin), c.ClearUnpinned("film"))
			watch(t, c, "film")
			return err
		}, core.ErrPreviewBusy},
		"blocked": {func(c *Cache) error { c.SetBlockCheck(func(string) bool { return true }); return nil }, core.ErrPreviewFull},
		"closed":  {(*Cache).Close, core.ErrPreviewFull},
	} {
		t.Run(name, func(t *testing.T) {
			c := marginCacheT(t, true, 1000, 0)
			asked, changed := 0, 0
			c.SetBlockCheck(func(string) bool { asked++; return false })
			err := putPreviewThen(c, "film", 0, 10, func() {
				if err := tc.change(c); err != nil {
					t.Error(err)
				}
				changed = asked
			})
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if gone := name == "removed" || name == "cleared" || name == "closed"; gone && asked != changed {
				t.Error("a picture that is gone still asks whether its release is blocked")
			}
			if name != "piece" {
				noFile(t, c, "film", 0)
			} else if got, ok := c.Get("film", 0); !ok || string(got) != "play" {
				t.Fatalf("the play's piece is lost: %q", got)
			}
		})
	}
	c := marginCacheT(t, true, 1000, 0)
	ctx, cancel := context.WithCancel(t.Context())
	if err := previews(c).PutPreviewParts(&writtenCtx{Context: ctx, then: cancel}, "film", 0, [8]byte{1}, nil, []byte{1}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	noFile(t, c, "film", 0)
}

func TestPreviewRechecksRoomAfterRename(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := marginCacheT(t, true, 100, 8)
		c.files.(*serialPool).accounted = 80
		c.trimPool()
		whileRenaming(t, c, func() { play(t, c, "film", 1, 20) })
		if err := putPreview(c, "film", 0, 1); !errors.Is(err, core.ErrPreviewBusy) {
			t.Errorf("picture took playback room: %v", err)
		}
		noFile(t, c, "film", 0)
		if used, _ := c.Usage(); used != 100 || !c.Has("film", 1) {
			t.Fatalf("%d bytes used", used)
		}
	})
}

func TestPreviewRechecksLimitsAfterRename(t *testing.T) {
	for name, change := range map[string]func(*Cache){
		"budget": func(c *Cache) { c.SetBudget(400) },
		"floor":  func(c *Cache) { c.SetDiskUsage(func() (int64, int64, error) { return 1000, 60, nil }) },
		"pool":   func(c *Cache) { c.SetFilePool(&fixedFilePool{}) },
		"off":    func(c *Cache) { c.SetPolicy(Policy{Mode: "off"}) },
	} {
		t.Run(name, func(t *testing.T) {
			writeModes(t, func(t *testing.T, pooled bool) {
				c := marginCacheT(t, pooled, 1000, 0)
				whileRenaming(t, c, func() { change(c) })
				if err := putPreview(c, "film", 0, 10); err == nil {
					t.Error("picture admitted after limit changed")
				}
				noFile(t, c, "film", 0)
			})
		})
	}
}

func TestPreviewCloseDuringRename(t *testing.T) {
	writeModes(t, func(t *testing.T, pooled bool) {
		c := marginCacheT(t, pooled, 1000, 0)
		var next *Cache
		whileRenaming(t, c, func() {
			if err := c.Close(); err != nil {
				t.Fatal(err)
			}
			next = openT(t, c.dir, 1000)
			mustPut(t, next, "film", 0, []byte("play"))
		})
		if err := putPreview(c, "film", 0, 10); !errors.Is(err, core.ErrPreviewFull) {
			t.Fatal(err)
		}
		if got, ok := next.Get("film", 0); !ok || string(got) != "play" {
			t.Fatalf("the play's piece is lost: %q", got)
		}
	})
}

// The cache is closed while the file is written. The folder's next cache writes the same
// piece, and the picture doesn't come after it.
func TestPreviewCloseDuringWrite(t *testing.T) {
	c := marginCacheT(t, true, 1000, 0)
	var next *Cache
	err := putPreviewThen(c, "film", 0, 10, func() {
		if err := c.Close(); err != nil {
			t.Error(err)
		}
		next = openT(t, c.dir, 1000)
		mustPut(t, next, "film", 0, []byte("play"))
	})
	if !errors.Is(err, core.ErrPreviewFull) {
		t.Fatal(err)
	}
	if got, ok := next.Get("film", 0); !ok || string(got) != "play" {
		t.Fatalf("the play's piece is lost: %q", got)
	}
}

func TestPreviewRemoveDuringRename(t *testing.T) {
	for name, remove := range map[string]func(*Cache, string) error{
		"remove": (*Cache).Remove,
		"clear": func(c *Cache, id string) error {
			return errors.Join(c.Unpin(id, livePlaybackPin), c.ClearUnpinned(id))
		},
	} {
		t.Run(name, func(t *testing.T) {
			writeModes(t, func(t *testing.T, pooled bool) {
				c := marginCacheT(t, pooled, 1000, 0)
				mustPut(t, c, "film", 5, make([]byte, 10))
				whileRenaming(t, c, func() {
					if err := remove(c, "other"); err != nil {
						t.Error(err)
					}
					if err := remove(c, "film"); err != nil {
						t.Fatal(err)
					}
					synctest.Wait() // for the sweep that letting go of a pin wakes
					if !c.evictMu.TryLock() || !allocationFree(c) {
						t.Fatal("a removal waits with a lock that a play needs")
					}
					c.evictMu.Unlock()
					play(t, c, "play", 0, 10)
				})
				if err := putPreview(c, "film", 0, 10); !errors.Is(err, core.ErrPreviewBusy) {
					t.Fatal(err)
				}
				noFile(t, c, "film", 0)
				noFile(t, c, "film", 5)
				if c.ReleaseBytes("film") != 0 || !c.Has("play", 0) || len(c.previewBars) != 0 {
					t.Fatal("the wrong bytes went")
				}
				watch(t, c, "film")
				if err := putPreview(c, "film", 0, 10); err != nil {
					t.Fatalf("after the removal: %v", err)
				}
			})
		})
	}
}

// The removal begins when nothing is known of the release. Then a play makes it.
func TestPreviewRemoveBeforeTheRelease(t *testing.T) {
	previewModes(t, func(t *testing.T, pooled bool) {
		c := marginCacheT(t, pooled, 1000, 0)
		pin(t, c, "new", livePlaybackPin)
		removed := make(chan error, 1)
		c.evictMu.Lock() // the removal waits for a sweep
		go func() { removed <- c.Remove("new") }()
		for barred := false; !barred; { // until the removal has begun
			c.mu.Lock()
			barred = c.previewBars["new"] > 0
			c.mu.Unlock()
		}
		played := c.Put("new", 0, []byte("play"))
		picture := putPreview(c, "new", 1, 10)
		c.evictMu.Unlock()
		if err := errors.Join(played, <-removed); err != nil || !errors.Is(picture, core.ErrPreviewBusy) {
			t.Fatal(err, picture)
		}
		noFile(t, c, "new", 0)
		noFile(t, c, "new", 1)
		mustPut(t, c, "new", 0, []byte("play"))
		if err := putPreview(c, "new", 1, 10); err != nil {
			t.Fatalf("after the removal: %v", err)
		}
	})
}

// Only a film that is played gets pictures. Those of films that nobody plays or keeps
// don't count for it, for every sweep takes them first. The last viewer's end trims them.
func TestPreviewIdleFilms(t *testing.T) {
	writeModes(t, func(t *testing.T, pooled bool) {
		c := previewCacheT(t, pooled, 1000)
		p, tag := previews(c), [8]byte{1}
		pin(t, c, "idle", "playback:inprogress")
		putPicture(t, c, "idle", 0, 1)
		putPicture(t, c, "idle", 1, 1)
		mustPut(t, c, "kept", 0, []byte{1})
		pin(t, c, "kept", "owner")
		for _, id := range []string{"idle", "kept"} {
			if err := putPreview(c, id, 2, 1); !errors.Is(err, core.ErrPreviewBusy) || p.PreviewRoom(id, tag, 1) == nil {
				t.Errorf("a picture for %q, which nobody plays: %v", id, err)
			}
		}
		watch(t, c, "film")
		if p.PreviewRoom("film", tag, 20) != nil || p.PreviewRoom("film", tag, 21) == nil {
			t.Fatal("idle pictures take from the share")
		}
		pin(t, c, "idle", "owner")
		if p.PreviewRoom("film", tag, 1) == nil {
			t.Fatal("pinned pictures don't count")
		}
		err := c.Unpin("idle", "owner")
		c.waitEvict()
		synctest.Wait() // for the count of the pool's room
		if err != nil || c.previewUsed.Load() != 20 {
			t.Fatalf("%d bytes after the last pin: %v", c.previewUsed.Load(), err)
		}
		putPicture(t, c, "film", 0, 1)
		putPicture(t, c, "film", 1, 1)
		if n := c.previewUsed.Load(); n != 40 {
			t.Fatalf("%d bytes, want two shares", n)
		}
		err = c.Unpin("film", livePlaybackPin)
		c.waitEvict()
		synctest.Wait() // for the count of the pool's room
		if err != nil || c.previewUsed.Load() != 20 {
			t.Fatalf("%d bytes after the last viewer: %v", c.previewUsed.Load(), err)
		}
	})
}

// No picture is placed while an admission works out its room. So however many come
// meanwhile, they can't go by figures that are out of date.
func TestPreviewsDuringAdmission(t *testing.T) {
	c := marginCacheT(t, true, 1000, 0)
	mustPut(t, c, "held", 0, make([]byte, 900))
	pin(t, c, "held", "owner")
	asked := false
	if err := c.MakeFileRoom(40, 0, 61, func() ([]FileCandidate, error) {
		asked = true
		for i := range 5 {
			if err := putPreview(c, "film", i, 1); !errors.Is(err, core.ErrPreviewBusy) || c.PreviewRoom("film", [8]byte{1}, 1) == nil {
				t.Errorf("picture %d: %v", i, err)
			}
		}
		return nil, nil
	}); err != nil && !errors.Is(err, ErrPoolFull) {
		t.Fatal(err)
	}
	if used, _ := c.SegmentUsage(); !asked || used != 900 {
		t.Fatalf("%d bytes of pieces", used)
	}
	if err := c.MakeFileRoom(0, 0, 0, nil); err != nil {
		t.Fatal(err)
	}
	if err := putPreview(c, "film", 0, 1); err != nil {
		t.Fatalf("after the admission: %v", err)
	}
}

// A picture that is entered counts as one that is there, and no longer as under way.
func TestPreviewCountsOnce(t *testing.T) {
	c := marginCacheT(t, false, 1000, 0)
	p := &previewWrite{key: previewKey{"film", [8]byte{1}}, size: 10}
	if err := c.beginPreview(p); err != nil {
		t.Fatal(err)
	}
	defer c.endPreview(p)
	tmp, err := c.writeTemp(p.rel.dir, 0, nil, make([]byte, 10))
	if err == nil {
		err = c.placePreview(p, tmp, nil)
	}
	if err != nil || c.PreviewRoom("film", [8]byte{1}, 10) != nil || c.PreviewRoom("film", [8]byte{1}, 11) == nil {
		t.Fatalf("the share is not half used: %v", err)
	}
}

// retryPool holds a whole file whose deletion fails. As in the file store, it is
// charged again and the allocation is asked once more without it.
type retryPool struct{ size int64 }

func (pool *retryPool) FileUsage() (int64, int64, error) { return pool.size, 0, nil }

func (pool *retryPool) WithAllocation(_ context.Context, fn func(int64, int64, FileCandidates) error) error {
	err := fn(pool.size, 0, func() ([]FileCandidate, error) {
		return []FileCandidate{{LastUsed: time.Unix(1, 0), Deferred: true, Evict: func() (int64, error) { return pool.size, nil }}}, nil
	})
	if errors.Is(err, ErrFileUnlinkPending) {
		err = fn(pool.size, 0, nil)
	}
	return err
}

// Without any picture: a sweep that has begun goes on to the low watermark when it is
// asked again after a whole file could not be deleted.
func TestSweepGoesOnAfterFileRetry(t *testing.T) {
	c := previewCacheT(t, false, 2000)
	for i := range 95 {
		mustPut(t, c, "old", i, make([]byte, 10))
	}
	setBudget(c, 1000)
	c.SetFilePool(&retryPool{size: 40}) // and no sweep, for this is below the budget
	if used, _ := c.SegmentUsage(); used != 950 {
		t.Fatalf("%d bytes before the sweep", used)
	}
	c.trimPoolWatermarked(true)
	if used, _ := c.SegmentUsage(); used != 860 {
		t.Fatalf("the sweep left %d bytes of pieces, want 860 beside the file", used)
	}
}

// The idle pictures are within the share, so they go for the room alone.
func TestPreviewIdleFilmsGoFirst(t *testing.T) {
	for name, need := range map[string]func(*Cache, bool) error{ // 115 of 10,000 bytes
		"budget": func(c *Cache, _ bool) error { c.SetBudget(9885); return nil },
		"reserve": func(c *Cache, _ bool) error {
			c.SetDiskUsage(func() (int64, int64, error) { return 100000, 4885, nil })
			return nil
		},
		"file": func(c *Cache, pooled bool) error {
			if !pooled {
				c.SetFilePool(&fixedFilePool{})
			}
			setBudget(c, 10000)
			return c.MakeFileRoom(0, 0, 115, nil)
		},
		"play": func(c *Cache, pooled bool) error {
			setBudget(c, 10000)
			if !pooled { // over the hard limit a write makes the room itself
				return c.Put("film", 1, make([]byte, 1001))
			}
			_, err := c.reserveSegment(c.files, 115)
			c.endReservation("", 115)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			writeModes(t, func(t *testing.T, pooled bool) {
				c := marginCacheT(t, pooled, 40000, 0)
				pin(t, c, "film", livePlaybackPin)
				for i := range 10 {
					mustPut(t, c, "old", i, make([]byte, 987))
				}
				putPicture(t, c, "film", 0, 1)
				for i := range 12 {
					putPicture(t, c, "idle", i, 1)
				}
				before, want := c.Metrics().EvictedBytes, int64(120)
				keepLive := name != "play" || pooled
				if !keepLive {
					want += 10 + 987 // even the live picture goes before the ordinary piece
					c.evictMu.Lock() // the sweep comes later
					defer func() { c.evictMu.Unlock(); synctest.Wait() }()
				}
				if err := need(c, pooled); err != nil {
					t.Fatal(err)
				}
				went := c.Metrics().EvictedBytes - before
				if went != want || c.ReleaseBytes("idle") != 0 || c.Has("film", 0) != keepLive {
					t.Errorf("%d bytes went, %d idle and %d ordinary are left", went, c.ReleaseBytes("idle"), c.ReleaseBytes("old"))
				}
			})
		})
	}
}

// The share shrinks by much more than one step.
func TestPreviewShareTrimmedInSteps(t *testing.T) {
	const piece = 4 << 20
	fill := func(t *testing.T, budget int64) *Cache {
		c := marginCacheT(t, true, 100<<30, 0)
		pin(t, c, "film", livePlaybackPin, "kept", "owner")
		c.mu.Lock()
		for i := range 40 {
			id := []string{"film", "idle", "kept", "film"}[i%4]
			r := c.releaseLocked(id)
			c.markPreviewLocked(c.indexEntryLocked(r, i, piece, int64(i+1)), previewKey{id: id})
		}
		c.insertLocked(c.releaseLocked("old"), 0, piece, 1)
		c.budget = budget
		c.mu.Unlock()
		return c
	}
	t.Run("sweep", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			// The share is 60 MiB of the 160. With the rest the cache is above its
			// low watermark, but below the one at which a sweep begins.
			c := fill(t, 50*(60<<20))
			c.mu.Lock()
			c.insertLocked(c.releaseLocked("film"), 100, 2650<<20, 2)
			c.mu.Unlock()
			var steps []int64
			before := c.used
			c.beforeUnlink = func() {
				if before != c.used {
					steps = append(steps, before-c.used)
				}
				before = c.used
			}
			c.trimPoolWatermarked(true)
			c.beforeUnlink = nil
			if want := []int64{trimStep, trimStep, trimStep, piece}; !slices.Equal(steps, want) {
				t.Errorf("%v bytes went, want %v", steps, want)
			}
			if c.rels["old"].bytes != piece || c.rels["kept"].bytes != 10*piece || c.previewExcessLocked() > 0 {
				t.Error("the wrong pieces went")
			}
			// What is left over the share is the owner's. The sweep ends.
			c.mu.Lock()
			c.budget = 50 * (30 << 20)
			c.mu.Unlock()
			c.trimPool()
			if c.rels["kept"].bytes != 10*piece || c.previewUsed.Load() != 10*piece {
				t.Error("trimmed the owner's pictures or not all others")
			}
		})
	})
	t.Run("play", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c := fill(t, 164<<20) // full
			if err := c.MakeFileRoom(0, 0, 1, nil); err != nil {
				t.Fatal(err)
			}
			if n := c.Metrics().EvictedBytes; n != piece || c.rels["idle"].bytes != 9*piece {
				t.Errorf("%d bytes went for one", n)
			}
		})
	})
}

func TestPreviewTrimSkipsBusyEviction(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := marginCacheT(t, true, 1000, 0)
		if err := putPreview(c, "film", 0, 20); err != nil {
			t.Fatal(err)
		}
		setBudget(c, 500)
		c.evictMu.Lock()
		c.trimPool()
		c.evictMu.Unlock()
		if !c.Has("film", 0) || !allocationFree(c) {
			t.Fatal("optional trim did not yield")
		}
		c.trimPool()
		noFile(t, c, "film", 0)
	})
}
