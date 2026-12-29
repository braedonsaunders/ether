package segcache

import (
	"bytes"
	"context"
	"errors"
	"math/rand/v2"
	"os"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func previews(c *Cache) core.SegmentPreviewCache { return c }

func previewCacheT(t *testing.T, pooled bool, budget int64) *Cache {
	t.Helper()
	c := openT(t, t.TempDir(), budget)
	c.previewMargin = 0 // for figures in bytes; marginCacheT has one
	if pooled {
		c.SetFilePool(&fixedFilePool{})
	}
	if err := c.Account(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { checkInvariants(t, c) })
	return c
}

// watch pins releases and makes their folders, as their first play does.
func watch(t *testing.T, c *Cache, ids ...string) {
	t.Helper()
	for _, id := range ids {
		pin(t, c, id, livePlaybackPin)
		c.mu.Lock()
		r := c.releaseLocked(id)
		c.mu.Unlock()
		if err := c.ensureReleaseDir(r, false); err != nil {
			t.Fatal(err)
		}
	}
}

// putPicture leaves a film that nobody plays as it was, without the sweep at the end
// of its last viewer.
func putPicture(t *testing.T, c *Cache, id string, seg int, tag byte) {
	t.Helper()
	c.mu.Lock()
	_, live := c.pins[id][livePlaybackPin]
	c.mu.Unlock()
	watch(t, c, id)
	head := [8]byte{tag}
	err := previews(c).PutPreviewParts(t.Context(), id, seg, head, head[:], []byte{1, 2})
	if !live {
		err = errors.Join(err, c.unpin(id, livePlaybackPin, false))
	}
	if err != nil {
		t.Fatal(err)
	}
}

func TestPreviewLimits(t *testing.T) {
	c := previewCacheT(t, false, 1000)
	watch(t, c, "a", "b")
	p := previews(c)
	tag := [8]byte{1}
	if p.PreviewRoom("a", tag, 20) != nil || p.PreviewRoom("a", tag, 21) != core.ErrPreviewFull || p.PreviewRoom("a", tag, 0) != core.ErrPreviewFull || p.PreviewRoom("", tag, 1) != core.ErrPreviewFull {
		t.Fatal("wrong share")
	}
	putPicture(t, c, "a", 0, 1)
	if p.PreviewRoom("b", tag, 10) != nil || p.PreviewRoom("b", tag, 11) != core.ErrPreviewBusy {
		t.Fatal("head or another release not counted")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := p.PutPreviewParts(ctx, "a", 1, tag, nil, []byte{1}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled write: %v", err)
	}
	putPicture(t, c, "b", 1, 1)
	if err := p.PutPreviewParts(t.Context(), "b", 2, tag, nil, []byte{1}); !errors.Is(err, core.ErrPreviewBusy) || c.Has("b", 2) || !c.Has("b", 1) || !c.Has("a", 0) {
		t.Fatalf("full share: %v", err)
	}
	c.SetBudget(32 << 30)
	const film = 400 << 20
	if p.PreviewRoom("a", tag, film-10) != nil || p.PreviewRoom("a", tag, film-9) != core.ErrPreviewFull || p.PreviewRoom("a", [8]byte{2}, film) != nil || p.PreviewRoom("a", [8]byte{2}, film+1) != core.ErrPreviewFull {
		t.Fatal("film limit must follow both release and tag")
	}
	other := previewCacheT(t, false, 1000)
	watch(t, other, "a")
	if previews(other).PreviewRoom("a", tag, 20) != nil {
		t.Fatal("another cache lost room")
	}
}

func TestPreviewPlaybackReadPromotesPiece(t *testing.T) {
	c := previewCacheT(t, true, 1000)
	now := time.Unix(1000, 0)
	c.now = func() time.Time { return now }
	mustPut(t, c, "a", 0, []byte{1})
	pin(t, c, "a", livePlaybackPin)
	old := now.UnixNano()
	now = now.Add(time.Hour)
	putPicture(t, c, "a", 1, 1)
	putPicture(t, c, "a", 2, 1)
	path := segPath(c, "a", 1)
	if err := os.Chtimes(path, now, now); err != nil {
		t.Fatal(err)
	}
	written := now
	now = now.Add(time.Hour)
	data, ok := c.GetContext(t.Context(), "a", 1)
	if !ok || len(data) != 10 || data[9] != 2 {
		t.Fatal("missing payload")
	}
	if _, size, ok := c.Peek("a", 1, 8); !ok || size != 10 || !c.Has("a", 1) {
		t.Fatal("missing prefix")
	}
	info, err := os.Stat(path)
	if err != nil || !info.ModTime().Equal(written) {
		t.Fatalf("read touched the file: %v %v", info, err)
	}
	c.mu.Lock()
	r := c.rels["a"]
	unchanged := r.lastUsed == old && r.head == r.tail && r.head.seg == 0 && c.lru.n == 1
	c.mu.Unlock()
	if !unchanged {
		t.Fatal("preview changed ordinary recency")
	}
	p := previews(c)
	tag := [8]byte{1}
	if [8]byte(data) != tag {
		t.Fatal("wrong file tag")
	}
	if p.PromotePreview("a", 1, [8]byte{2}) || p.PreviewRoom("a", tag, 1) == nil {
		t.Fatal("read or wrong tag promoted a piece")
	}
	if !p.PromotePreview("a", 1, tag) || p.PromotePreview("a", 1, tag) || p.PreviewRoom("a", tag, 10) != nil || p.PreviewRoom("a", tag, 11) == nil {
		t.Fatal("promotion did not give back exactly ten bytes once")
	}
	c.mu.Lock()
	recent := r.lastUsed == now.UnixNano() && r.head.seg == 1 && c.lru.head == r.head
	c.mu.Unlock()
	info, err = os.Stat(path)
	if err != nil || !info.ModTime().Equal(written) {
		t.Fatalf("promotion touched the file: %v %v", info, err)
	}
	if !recent {
		t.Fatal("promotion did not update recency")
	}
	if _, ok := c.GetContext(t.Context(), "a", 1); !ok {
		t.Fatal("missing payload after promotion")
	}
	if info, err = os.Stat(path); err != nil || !info.ModTime().Equal(now) {
		t.Fatalf("an ordinary read left the stale time: %v %v", info, err)
	}
	mustPut(t, c, "a", 2, []byte{3})
	if p.PromotePreview("a", 2, tag) || p.PreviewRoom("a", tag, 20) != nil || c.ReleaseBytes("a") != 12 {
		t.Fatal("ordinary replacement miscounted")
	}
}

func TestPreviewRestart(t *testing.T) {
	c := previewCacheT(t, false, 1000)
	putPicture(t, c, "a", 1, 1)
	putPicture(t, c, "a", 2, 1)
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	next := openT(t, c.dir, 1000)
	next.previewMargin = 0
	if !next.Has("a", 1) {
		t.Fatal("lazy miss")
	}
	if err := next.Account(t.Context()); err != nil {
		t.Fatal(err)
	}
	pin(t, next, "a", livePlaybackPin)
	p := previews(next)
	if next.ReleaseBytes("a") != 20 || p.PreviewRoom("a", [8]byte{}, 20) != nil || p.PromotePreview("a", 1, [8]byte{1}) || p.PromotePreview("a", 2, [8]byte{1}) {
		t.Fatal("marks survived or bytes counted twice")
	}
	checkInvariants(t, next)
}

func TestPreviewTrim(t *testing.T) {
	for _, tc := range []struct {
		name          string
		pooled, floor bool
	}{
		{"budget", false, false}, {"pool budget", true, false}, {"floor", false, true}, {"pool floor", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := previewCacheT(t, tc.pooled, 2000)
			mustPut(t, c, "a", 0, make([]byte, 10))
			for id, reason := range map[string]string{"a": livePlaybackPin, "b": "playback:inprogress"} {
				if err := c.Pin(id, reason); err != nil {
					t.Fatal(err)
				}
			}
			c.Protect(func() map[string]bool { return map[string]bool{"a": true} })
			putPicture(t, c, "b", 1, 2)
			putPicture(t, c, "a", 1, 1)
			putPicture(t, c, "a", 2, 1)
			space, err := c.SegmentDiskSpace(false)
			if err != nil || space.Protected != 10 || space.Retained != 40 {
				t.Errorf("space %+v: %v", space, err)
			}
			if tc.floor {
				c.SetDiskUsage(func() (int64, int64, error) { return 2000, 1060, nil })
			} else {
				c.SetBudget(1000)
			}
			if c.Has("b", 1) || !c.Has("a", 2) {
				t.Fatal("idle film must go first")
			}
			c.SetBudget(500)
			if !c.Has("a", 0) || !c.Has("a", 1) || c.Has("a", 2) {
				t.Fatal("newest unused piece must go next")
			}
		})
	}
}

func TestPreviewPins(t *testing.T) {
	for _, reason := range []string{"owner", "shelf:1"} {
		t.Run(reason, func(t *testing.T) {
			c := previewCacheT(t, false, 1000)
			putPicture(t, c, "a", 0, 1)
			if err := c.Pin("a", reason); err != nil {
				t.Fatal(err)
			}
			if err := c.Pin("a", livePlaybackPin); err != nil {
				t.Fatal(err)
			}
			c.SetBudget(400)
			space, err := c.SegmentDiskSpace(false)
			if err != nil || space.Protected != 10 || !c.Has("a", 0) || previews(c).PreviewRoom("a", [8]byte{}, 1) == nil {
				t.Fatal("retention pin ignored")
			}
			err = c.Unpin("a", reason)
			c.waitEvict()
			if err != nil || c.Has("a", 0) {
				t.Fatalf("left over share: %v", err)
			}
		})
	}
}

func TestPreviewFullCacheEvictsMarkedPiecesFirst(t *testing.T) {
	for _, mode := range []string{"segments", "whole file"} {
		t.Run(mode, func(t *testing.T) {
			c := previewCacheT(t, false, 2000)
			mustPut(t, c, "ordinary", 0, make([]byte, 10))
			if mode == "segments" {
				mustPut(t, c, "ordinary", 1, make([]byte, 970))
			} else {
				c.SetFilePool(&fixedFilePool{accounted: 970})
			}
			putPicture(t, c, "a", 1, 1)
			putPicture(t, c, "b", 1, 2)
			c.SetBudget(1000)
			if used, budget := c.Usage(); used != budget || used != 1000 {
				t.Fatalf("expected a full cache, got %d/%d", used, budget)
			}
			if mode == "segments" {
				c.SetBudget(980)
				if !c.Has("ordinary", 1) {
					t.Fatal("lost ordinary segment")
				}
			} else {
				err := c.MakeFileRoom(970, 0, 20, func() ([]FileCandidate, error) {
					return []FileCandidate{{
						LastUsed: time.Unix(1, 0),
						Evict:    func() (int64, error) { t.Fatal("older whole file evicted first"); return 0, nil },
					}}, nil
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			if c.Has("a", 1) || c.Has("b", 1) || !c.Has("ordinary", 0) || c.Metrics().EvictedBytes != 20 {
				t.Fatal("expected only marked pieces to go")
			}
		})
	}
}

func TestPreviewHardBudget(t *testing.T) {
	c := previewCacheT(t, false, 2000)
	mustPut(t, c, "old", 0, make([]byte, 130))
	mustPut(t, c, "pinned", 0, make([]byte, 980))
	if err := c.Pin("pinned", "owner"); err != nil {
		t.Fatal(err)
	}
	putPicture(t, c, "a", 1, 1)
	c.mu.Lock()
	c.budget = 1000
	c.mu.Unlock()
	c.dropOverHardBudget()
	c.evictMu.Lock()
	c.drainPendingUnlinks()
	c.evictMu.Unlock()
	if c.Has("a", 1) || c.Has("old", 0) {
		t.Fatal("hard limit left unprotected entries")
	}
}

func TestPreviewUnavailable(t *testing.T) {
	full, busy := core.ErrPreviewFull, core.ErrPreviewBusy
	for _, tc := range []struct {
		name  string
		want  error
		setup func(*Cache)
	}{
		{"off", full, func(c *Cache) { c.SetPolicy(Policy{Mode: "off"}) }},
		{"no limit", busy, func(c *Cache) { c.SetBudget(0) }},
		{"no limit yet", busy, func(c *Cache) {
			c.SetBudget(0)
			c.SetDiskUsage(func() (int64, int64, error) { return 0, 0, os.ErrPermission })
		}},
		{"reserve", busy, func(c *Cache) { c.SetDiskUsage(func() (int64, int64, error) { return 2000, 0, nil }) }},
		{"small", full, func(c *Cache) { c.SetBudget(499) }},
		{"blocked", full, func(c *Cache) { c.SetBlockCheck(func(string) bool { return true }) }},
		{"closed", full, func(c *Cache) { _ = c.Close() }},
		{"unmeasured", busy, func(c *Cache) { c.mu.Lock(); c.floorEnabled = true; c.mu.Unlock() }},
		{"failed", busy, func(c *Cache) { c.SetDiskUsage(func() (int64, int64, error) { return 0, 0, os.ErrPermission }) }},
		{"failed pool", busy, func(c *Cache) {
			c.SetFilePool(&fixedFilePool{})
			c.SetDiskUsage(func() (int64, int64, error) { return 0, 0, os.ErrPermission })
		}},
		{"full pool", busy, func(c *Cache) { c.SetFilePool(&fixedFilePool{accounted: 1000}) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := previewCacheT(t, false, 1000)
			watch(t, c, "a")
			tc.setup(c)
			checkPreviewUnavailable(t, c, tc.want)
		})
	}
	unmeasured := openT(t, t.TempDir(), 1000)
	watch(t, unmeasured, "a")
	checkPreviewUnavailable(t, unmeasured, busy)
	checkPreviewUnavailable(t, OpenPassThrough("", nil), full)
	shared, _ := openSharedT(t, t.TempDir(), 1000, "a")
	checkPreviewUnavailable(t, shared, full)
}

func checkPreviewUnavailable(t *testing.T, c *Cache, want error) {
	t.Helper()
	if err := putPreview(c, "a", 0, 10); !errors.Is(err, want) || !errors.Is(previews(c).PreviewRoom("a", [8]byte{1}, 10), want) {
		t.Fatalf("got %v, want %v", err, want)
	}
}

func TestPreviewWriteRace(t *testing.T) {
	c := previewCacheT(t, false, 1000)
	data := []byte("ordinary")
	mustPut(t, c, "a", 1, data)
	pin(t, c, "a", livePlaybackPin)
	p := previews(c)
	if err := p.PutPreviewParts(t.Context(), "a", 1, [8]byte{}, nil, []byte{1}); !errors.Is(err, core.ErrPreviewTaken) {
		t.Fatalf("occupied slot: %v", err)
	}
	// Either write may reach the segment first. Playback owns the result.
	done := make(chan error, 1)
	go func() { done <- p.PutPreviewParts(t.Context(), "a", 3, [8]byte{}, nil, []byte{1}) }()
	mustPut(t, c, "a", 3, data)
	if err := <-done; err != nil && !errors.Is(err, core.ErrPreviewTaken) && !errors.Is(err, core.ErrPreviewBusy) {
		t.Fatal(err)
	}
	putPicture(t, c, "a", 2, 1)
	c.beforeUnlink = func() { mustPut(t, c, "a", 2, data) }
	c.SetBudget(400)
	for _, seg := range []int{1, 2, 3} {
		if got, ok := c.Get("a", seg); !ok || !bytes.Equal(got, data) {
			t.Fatalf("ordinary write lost at %d", seg)
		}
	}
}

func TestPreviewExpiry(t *testing.T) {
	c := previewCacheT(t, false, 1000)
	now := time.Unix(100000, 0)
	c.now = func() time.Time { return now }
	c.SetPolicy(Policy{Retention: time.Hour})
	putPicture(t, c, "a", 1, 1)
	c.Sweep()
	if !c.Has("a", 1) {
		t.Fatal("fresh piece expired with no ordinary reads")
	}
	now = now.Add(2 * time.Hour)
	c.Sweep()
	if c.Has("a", 1) {
		t.Fatal("expired piece retained")
	}
}

func previewModes(t *testing.T, run func(*testing.T, bool)) {
	t.Helper()
	t.Run("local", func(t *testing.T) { run(t, false) })
	t.Run("pool", func(t *testing.T) { run(t, true) })
}

func TestPreviewPlayingFilmSurvivesWrites(t *testing.T) {
	previewModes(t, func(t *testing.T, pooled bool) {
		synctest.Test(t, func(t *testing.T) {
			c := previewCacheT(t, pooled, 2000)
			// Leave room for the first write. Later sweeps are optional.
			for i := range 97 {
				mustPut(t, c, "old", i, make([]byte, 10))
			}
			if err := c.Pin("film", livePlaybackPin); err != nil {
				t.Fatal(err)
			}
			putPicture(t, c, "film", 0, 1)
			putPicture(t, c, "film", 1, 1)
			c.SetBudget(1000)
			for i := range 200 {
				mustPut(t, c, "film", i+2, make([]byte, 4))
				synctest.Wait()
				if c.previewUsed.Load() != 20 || !c.Has("film", 0) || !c.Has("film", 1) || previews(c).PreviewRoom("film", [8]byte{1}, 1) == nil {
					t.Fatalf("after %d writes: %d marked bytes, want 20", i+1, c.previewUsed.Load())
				}
			}
		})
	})
}

func TestPreviewBeforeWholeFile(t *testing.T) {
	c := previewCacheT(t, false, 1000)
	if err := c.Pin("film", livePlaybackPin); err != nil {
		t.Fatal(err)
	}
	putPicture(t, c, "film", 0, 1)
	mustPut(t, c, "film", 1, make([]byte, 10))
	c.SetFilePool(&fixedFilePool{accounted: 980})
	evicted := false
	if err := c.MakeFileRoom(980, 0, 1, func() ([]FileCandidate, error) {
		return []FileCandidate{{LastUsed: time.Unix(1, 0), Evict: func() (int64, error) { evicted = true; return 980, nil }}}, nil
	}); err != nil || evicted || c.Has("film", 0) || !c.Has("film", 1) {
		t.Fatalf("file eviction %v: %v", evicted, err)
	}
}

func TestPreviewTrimCannotRefuseWrite(t *testing.T) {
	c := previewCacheT(t, true, 1000)
	putPicture(t, c, "film", 0, 1)
	if err := c.Pin("film", "owner"); err != nil {
		t.Fatal(err)
	}
	c.SetBudget(400)
	c.evictMu.Lock()
	defer c.evictMu.Unlock()
	mustPut(t, c, "film", 1, []byte{1})
	if err := c.MakeFileRoom(0, 0, 1, nil); err != nil {
		t.Fatal(err)
	}
}

func TestPreviewAnswers(t *testing.T) {
	c := previewCacheT(t, true, 500)
	p := previews(c)
	put := func(seg int) error {
		return p.PutPreviewParts(t.Context(), "film", seg, [8]byte{1}, nil, make([]byte, 10))
	}
	pin(t, c, "film", livePlaybackPin)
	putPicture(t, c, "film", 0, 1)
	taken, share := put(0), put(1)
	full := p.PutPreviewParts(t.Context(), "film", 1, [8]byte{1}, nil, make([]byte, 11))
	p.PromotePreview("film", 0, [8]byte{1})
	st := c.segmentLock("film", 1)
	st.Lock()
	busy := put(1)
	st.Unlock()
	if !errors.Is(taken, core.ErrPreviewTaken) || !errors.Is(share, core.ErrPreviewBusy) || !errors.Is(full, core.ErrPreviewFull) || !errors.Is(busy, core.ErrPreviewBusy) {
		t.Fatalf("taken=%v share=%v full=%v busy=%v", taken, share, full, busy)
	}
	if err := put(1); err != nil {
		t.Fatal(err)
	}
	for name, setup := range map[string]func(*Cache){
		"off":    func(c *Cache) { c.mu.Lock(); c.policy.Mode = "off"; c.mu.Unlock() },
		"closed": func(c *Cache) { _ = c.Close() },
	} {
		c := previewCacheT(t, true, 500)
		putPicture(t, c, "film", 0, 1)
		setup(c)
		if err := putPreview(c, "film", 0, 10); !errors.Is(err, core.ErrPreviewFull) {
			t.Errorf("a piece that is there, in a cache that is %s: %v", name, err)
		}
	}
}

func TestPreviewMixedWrites(t *testing.T) {
	previewModes(t, func(t *testing.T, pooled bool) {
		synctest.Test(t, func(t *testing.T) {
			c := previewCacheT(t, pooled, 1000)
			p := previews(c)
			rng := rand.New(rand.NewPCG(9, 7))
			watch(t, c, "live")
			for i := range 300 {
				seg := rng.IntN(32)
				tag := [8]byte{byte(seg % 2)}
				switch rng.IntN(5) {
				case 0:
					p.PromotePreview("live", seg, tag)
				case 1, 2:
					err := p.PutPreviewParts(t.Context(), "live", seg, tag, nil, make([]byte, 1+rng.IntN(12)))
					if err != nil && !errors.Is(err, core.ErrPreviewTaken) && !errors.Is(err, core.ErrPreviewBusy) {
						t.Fatal(err)
					}
				default:
					mustPut(t, c, "old", seg, make([]byte, 1+rng.IntN(96)))
				}
				synctest.Wait()
				checkInvariants(t, c)
				disk, n := diskUsage(t, c)
				if used, limit := c.Usage(); used != disk || used > limit || c.previewUsed.Load() > 20 || n != c.segCount {
					t.Fatalf("step %d: used %d, disk %d, marks %d, files %d", i, used, disk, c.previewUsed.Load(), n)
				}
			}
		})
	})
}

// Whoever has the piece, a play that writes it or a removal, goes first.
func TestPreviewSegmentLock(t *testing.T) {
	previewModes(t, func(t *testing.T, pooled bool) {
		c := previewCacheT(t, pooled, 1000)
		watch(t, c, "film")
		st := c.segmentLock("film", 0)
		st.Lock()
		err := putPreview(c, "film", 0, 1)
		st.Unlock()
		if !errors.Is(err, core.ErrPreviewBusy) {
			t.Fatal(err)
		}
		if err := putPreview(c, "film", 0, 1); err != nil {
			t.Fatal(err)
		}
	})
}

// A play gives a piece back on the way to the viewer. Whatever holds the piece on the
// disk meanwhile, it does not wait for that.
func TestPreviewPromotionDoesNotWaitForTheDisk(t *testing.T) {
	c := previewCacheT(t, false, 1000)
	watch(t, c, "film")
	if err := putPreview(c, "film", 0, 1); err != nil {
		t.Fatal(err)
	}
	st := c.segmentLock("film", 0)
	st.Lock()
	defer st.Unlock()
	promoted := make(chan bool)
	go func() { promoted <- previews(c).PromotePreview("film", 0, [8]byte{1}) }()
	if !<-promoted {
		t.Fatal("the piece is still a preview")
	}
}

func TestPreviewLiveShareAtWatermark(t *testing.T) {
	previewModes(t, func(t *testing.T, pooled bool) {
		for _, reason := range []string{"owner", livePlaybackPin} {
			// The share holds four pictures. At 99%, only one fits
			// alongside the playback byte and its replacement reservation.
			// They came while there was room, and the sweeps leave them.
			for _, tc := range []struct{ percent, pictures int }{{90, 4}, {94, 4}, {96, 4}, {99, 1}} {
				t.Run(reason+"/"+strconv.Itoa(tc.percent), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						c := previewCacheT(t, pooled, 4000)
						if err := c.Pin("held", reason); err != nil {
							t.Fatal(err)
						}
						if err := c.Pin("film", livePlaybackPin); err != nil {
							t.Fatal(err)
						}
						mustPut(t, c, "held", 0, make([]byte, 20*tc.percent))
						mustPut(t, c, "old", 0, make([]byte, 1998-20*tc.percent-10*tc.pictures))
						for i := range tc.pictures {
							putPicture(t, c, "film", i+1, 1)
						}
						c.SetBudget(2000)
						for i := range 100 {
							mustPut(t, c, "film", 0, []byte{byte(i)})
							synctest.Wait()
							if !c.Has("film", 0) || !c.Has("film", tc.pictures) || c.previewUsed.Load() != int64(10*tc.pictures) {
								t.Fatalf("round %d: kept %d of %d bytes", i+1, c.previewUsed.Load(), 10*tc.pictures)
							}
						}
						if c.Has("old", 0) {
							t.Fatal("no sweep")
						}
					})
				})
			}
		}
	})
}

func TestPreviewPlaybackTakesOnlyWhatItNeeds(t *testing.T) {
	previewModes(t, func(t *testing.T, pooled bool) {
		synctest.Test(t, func(t *testing.T) {
			c := previewCacheT(t, pooled, 2000)
			if err := c.Pin("film", livePlaybackPin); err != nil {
				t.Fatal(err)
			}
			mustPut(t, c, "film", 0, make([]byte, 980))
			putPicture(t, c, "film", 1, 1)
			putPicture(t, c, "film", 2, 1)
			c.SetBudget(1000)
			mustPut(t, c, "film", 3, make([]byte, 4))
			synctest.Wait()
			if !c.Has("film", 0) || !c.Has("film", 1) || c.Has("film", 2) || !c.Has("film", 3) || c.previewUsed.Load() != 10 {
				t.Fatalf("playback should take just the newest picture, %d marked bytes left", c.previewUsed.Load())
			}
		})
	})
}

func TestPreviewOwnerKeepsIdleFilm(t *testing.T) {
	c := previewCacheT(t, false, 500)
	putPicture(t, c, "idle", 0, 1)
	watch(t, c, "film")
	pin(t, c, "idle", "owner")
	p := previews(c)
	if p.PreviewRoom("film", [8]byte{}, 10) == nil || !errors.Is(p.PutPreviewParts(t.Context(), "film", 0, [8]byte{}, nil, make([]byte, 10)), core.ErrPreviewBusy) {
		t.Fatal("counted the owner's picture as replaceable")
	}
	c.SetBudget(400)
	if !c.Has("idle", 0) {
		t.Fatal("trim removed the owner's picture")
	}
}

// Pictures need real space. Playback can reclaim a picture until promotion.
func TestPreviewOutstandingBytes(t *testing.T) {
	previewModes(t, func(t *testing.T, pooled bool) {
		c := previewCacheT(t, pooled, 1000)
		watch(t, c, "film")
		mustPut(t, c, "held", 0, make([]byte, 929))
		c.mu.Lock()
		c.segmentReserved, c.roomUnlinkBytes = 5, 6
		c.publishRoomLocked()
		c.mu.Unlock()
		p := previews(c)
		if room := c.AdmissibleRoom(); room != 9 || p.PreviewRoom("film", [8]byte{}, 9) != nil || p.PreviewRoom("film", [8]byte{}, 10) == nil || !errors.Is(putPreview(c, "film", 0, 10), core.ErrPreviewBusy) {
			t.Fatalf("expected nine bytes, and there are %d", room)
		}
		if err := putPreview(c, "film", 0, 9); err != nil || c.AdmissibleRoom() != 9 || p.PreviewRoom("film", [8]byte{}, 1) == nil {
			t.Fatal(err)
		}
	})
}

func TestPreviewLastPieceAboveLowWatermark(t *testing.T) {
	c := previewCacheT(t, false, 2000)
	mustPut(t, c, "old", 0, make([]byte, 940))
	putPicture(t, c, "idle", 0, 1)
	c.SetBudget(1000)
	c.evictLocal(true)
	if !c.Has("old", 0) || c.Has("idle", 0) {
		t.Fatal("sweep should keep the last ordinary piece if it fits")
	}
}

func TestPreviewEmptyPromotion(t *testing.T) {
	// With no marks, not even the index need be initialized.
	if previews(new(Cache)).PromotePreview("film", 0, [8]byte{}) {
		t.Fatal("promoted a missing piece")
	}
}
