package stream

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/archive/archivetest"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/segcache"
)

// quietEngine reads no article that a test did not ask for.
func quietEngine(t *testing.T, f core.ArticleFetcher, cache core.SegmentCache) *Engine {
	t.Helper()
	return newTestEngine(t, f, cache, Options{HotBufferBytes: 1 << 20, ReadAheadMin: 1, ReadAheadMax: 1})
}

type heldCheck struct {
	t    *testing.T
	disk *segcache.Cache
	f    *fakeFetcher
	src  *source
	data []byte
}

func (c heldCheck) fetch(off, n int64) {
	c.t.Helper()
	buf := make([]byte, n)
	if got, err := c.src.ReadAtPrefetchContext(c.t.Context(), buf, off); int64(got) != n || err != nil {
		c.t.Fatalf("fetch %d at %d: %d, %v", n, off, got, err)
	}
}

func (c heldCheck) held(what string, off, length, want int64) {
	c.t.Helper()
	before, used := c.f.totalCalls(), c.disk.Metrics()
	if got := c.src.HeldFrom(off, length); got != want {
		c.t.Errorf("%s: %d bytes held from %d, want %d", what, got, off, want)
	}
	buf := make([]byte, length)
	n, err := c.src.ReadHeldAtContext(c.t.Context(), buf, off)
	if int64(n) != want || !bytes.Equal(buf[:n], c.data[off:off+want]) {
		c.t.Errorf("%s: read %d bytes at %d, want %d", what, n, off, want)
	}
	if want < length != (err != nil) {
		c.t.Errorf("%s: error %v", what, err)
	}
	if n := c.f.totalCalls() - before; n != 0 {
		c.t.Errorf("%s: %d articles asked for", what, n)
	}
	if now := c.disk.Metrics(); now != used {
		c.t.Errorf("%s: counts as use of the disk cache: %+v, was %+v", what, now, used)
	}
}

// A held read gives what is in the disk cache and never asks a Usenet server,
// whatever is missing.
func TestHeldReadNeverAsksUsenet(t *testing.T) {
	const part = 100_000
	f := newFakeFetcher()
	data := mkvBytes(7, 40*part+123)
	doc := post(t, f, part, postFile{name: "film.mkv", data: data})
	disk := openCache(t, 1<<30)
	stall := &stallFetcher{fakeFetcher: f, release: make(chan struct{})}
	open := make(chan struct{})
	close(open)
	blocked := stall.release
	stall.release = open
	index := &forgetfulCache{Cache: disk}
	c := heldCheck{t, disk, f, openSource(t, quietEngine(t, stall, index), "film", doc).(*source), data}

	parts := c.src.HeldParts()
	c.fetch(10*part, 4*part)
	waitFor(t, "articles on disk", func() bool { return onDisk(c.src, disk, 10*part, 4*part) })
	if now := c.src.HeldParts(); now == parts {
		t.Error("four new articles do not show")
	}
	c.held("whole articles", 10*part, 4*part, 4*part)
	c.held("inside articles", 11*part+7, part, part)
	c.held("part of it", 12*part+7, 4*part, 2*part-7)
	c.held("nothing", 20*part, part, 0)
	c.fetch(39*part, part+123)
	waitFor(t, "the last articles on disk", func() bool { return onDisk(c.src, disk, 39*part, part+123) })
	c.held("end of the file", 40*part, 200, 123)

	// Articles on their way do not count, and nobody waits for them.
	stall.release = blocked
	done := make(chan error, 1)
	go func() {
		_, err := c.src.ReadAtPrefetchContext(t.Context(), make([]byte, 2*part), 24*part)
		done <- err
	}()
	waitFor(t, "the read to wait", func() bool { return stall.stalled.Load() == 2 })
	c.held("on its way", 24*part, 2*part, 0)
	close(blocked)
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	// Thrown out between the look and the read.
	if got := c.src.HeldFrom(10*part, 4*part); got != 4*part {
		t.Fatalf("%d bytes held before they are thrown out", got)
	}
	if err := disk.Remove("film"); err != nil {
		t.Fatal(err)
	}
	c.held("thrown out", 10*part, 4*part, 0)
	c.fetch(26*part, 13*part) // pushes it out of memory as well
	calls := f.totalCalls()
	index.stale.Store(true)
	if n, err := c.src.ReadHeldAtContext(t.Context(), make([]byte, part), 10*part); n != 0 || !errors.Is(err, core.ErrNotAvailable) || f.totalCalls() != calls {
		t.Errorf("article gone after the index was asked: %d, %v, %d articles", n, err, f.totalCalls()-calls)
	}
}

// forgetfulCache has thrown out what its index still names, once it is stale.
type forgetfulCache struct {
	*segcache.Cache
	stale atomic.Bool
}

func (c *forgetfulCache) HasIndexedSegment(id string, slot int) bool {
	return c.stale.Load() || c.Cache.HasIndexedSegment(id, slot)
}

// A held read lets the player's read under way go first at the cache disk.
func TestHeldReadGivesWayToThePlayerAtTheDisk(t *testing.T) {
	const part = 100_000
	f := newFakeFetcher()
	data := mkvBytes(7, 4*part)
	disk := openCache(t, 1<<30)
	c := heldCheck{t, disk, f, openSource(t, quietEngine(t, f, disk), "film", post(t, f, part, postFile{name: "film.mkv", data: data})).(*source), data}
	c.fetch(0, 2*part)
	waitFor(t, "articles on disk", func() bool { return onDisk(c.src, disk, 0, 2*part) })
	turns := c.src.e.diskTurns
	played, err := turns.take(t.Context(), diskPlayer)
	if err != nil {
		t.Fatal(err)
	}
	buf, done := make([]byte, 2*part), make(chan error, 1)
	go func() {
		_, err := c.src.ReadHeldAtContext(t.Context(), buf, 0)
		done <- err
	}()
	waitFor(t, "the read to wait its turn", func() bool { return len(turns.places[diskOther]) == 1 || len(done) == 1 })
	if len(done) == 1 {
		t.Error("it did not wait for the player")
	}
	played()
	if err := <-done; err != nil || !bytes.Equal(buf, data[:2*part]) {
		t.Errorf("after the player: %v", err)
	}
	if len(turns.places[diskOther]) != 0 {
		t.Error("it keeps its place")
	}
}

// diskReads counts what is read from the disk cache for thumbnails ahead of time.
type diskReads struct {
	*segcache.Cache
	reads  atomic.Int32
	before func()
}

func (c *diskReads) ReadIndexedSegment(id string, slot int) ([]byte, bool) {
	c.reads.Add(1)
	if c.before != nil {
		c.before()
	}
	return c.Cache.ReadIndexedSegment(id, slot)
}

// While playback leaves a slow disk alone, a held read leaves it alone too:
// nothing counts as here, and it takes no turn. Afterwards all is here again,
// and shows as new to somebody who only watches the number of parts.
func TestHeldReadLeavesASlowDiskAlone(t *testing.T) {
	const part = 100_000
	f := newFakeFetcher()
	data := mkvBytes(7, 4*part)
	disk := &diskReads{Cache: openCache(t, 1<<30)}
	c := heldCheck{t, disk.Cache, f, openSource(t, quietEngine(t, f, disk), "film", post(t, f, part, postFile{name: "film.mkv", data: data})).(*source), data}
	c.fetch(0, 4*part)
	waitFor(t, "articles on disk", func() bool { return onDisk(c.src, disk.Cache, 0, 4*part) })
	e, parts := c.src.e, c.src.HeldParts()
	rest := func(d time.Duration) {
		e.disk.mu.Lock()
		defer e.disk.mu.Unlock()
		if e.disk.until = time.Now().Add(d); d == 0 {
			e.disk.until = time.Time{}
		}
	}
	read := func(ctx context.Context) error {
		n, err := c.src.ReadHeldAtContext(ctx, make([]byte, 4*part), 0)
		if err != nil && !errors.Is(err, core.ErrNotAvailable) || err == nil && n != 4*part {
			t.Errorf("%d bytes, %v", n, err)
		}
		return err
	}
	brief := func() context.Context {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		t.Cleanup(cancel)
		return ctx
	}

	rest(time.Hour)
	c.held("while the disk rests", 0, part, 0)
	if now := c.src.HeldParts(); now == parts {
		t.Error("the parts do not tell that the disk rests")
	}
	for range diskAside { // checks that wait for this disk have every place
		done, err := e.diskTurns.take(t.Context(), diskOther)
		if err != nil {
			t.Fatal(err)
		}
		defer done()
	}
	if read(brief()) == nil || disk.reads.Load() != 0 {
		t.Errorf("%d reads of a disk that rests", disk.reads.Load())
	}
	rest(-time.Second) // over, but it has answered no player yet
	if read(brief()) == nil || disk.reads.Load() != 0 {
		t.Errorf("%d reads of a disk that has yet to answer", disk.reads.Load())
	}
	rest(0)
	if now := c.src.HeldParts(); now != parts {
		t.Errorf("%d parts after the rest, %d before", now, parts)
	}
}

func TestHeldReadStopsWhenTheDiskBeginsToRest(t *testing.T) {
	const part = 100_000
	f := newFakeFetcher()
	data := mkvBytes(7, 4*part)
	disk := &diskReads{Cache: openCache(t, 1<<30)}
	c := heldCheck{t, disk.Cache, f, openSource(t, quietEngine(t, f, disk), "film", post(t, f, part, postFile{name: "film.mkv", data: data})).(*source), data}
	c.fetch(0, 4*part)
	waitFor(t, "articles on disk", func() bool { return onDisk(c.src, disk.Cache, 0, 4*part) })
	e := c.src.e
	rest := func() {
		e.disk.mu.Lock()
		defer e.disk.mu.Unlock()
		e.disk.until = time.Now().Add(time.Hour)
	}
	disk.before = rest // the first article is slow
	if n, err := c.src.ReadHeldAtContext(t.Context(), make([]byte, 4*part), 0); n != part || !errors.Is(err, core.ErrNotAvailable) || disk.reads.Load() != 1 {
		t.Errorf("%d bytes, %v, %d reads", n, err, disk.reads.Load())
	}
	// It begins while the read waits behind the player.
	e.disk.mu.Lock()
	e.disk.until = time.Time{}
	e.disk.mu.Unlock()
	disk.reads.Store(0)
	played, err := e.diskTurns.take(t.Context(), diskPlayer)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := c.src.ReadHeldAtContext(t.Context(), make([]byte, 4*part), 0)
		done <- err
	}()
	waitFor(t, "the read to wait its turn", func() bool { return len(e.diskTurns.places[diskOther]) == 1 })
	rest()
	played()
	if err := <-done; !errors.Is(err, core.ErrNotAvailable) || disk.reads.Load() != 0 {
		t.Errorf("%v, %d reads", err, disk.reads.Load())
	}
}

// A cache that cannot tell what it holds is no reason to stand in the line.
func TestHeldReadTakesNoTurnWithoutSuchACache(t *testing.T) {
	const part = 100_000
	f := newFakeFetcher()
	disk := struct{ core.SegmentCache }{openCache(t, 1<<30)}
	src := openSource(t, quietEngine(t, f, disk), "film", post(t, f, part, postFile{name: "film.mkv", data: mkvBytes(7, 4*part)})).(*source)
	for range diskAside {
		done, err := src.e.diskTurns.take(t.Context(), diskOther)
		if err != nil {
			t.Fatal(err)
		}
		defer done()
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := src.ReadHeldAtContext(ctx, make([]byte, part), 0); !errors.Is(err, core.ErrNotAvailable) {
		t.Error(err)
	}
}

func TestHeldReadInArchives(t *testing.T) {
	t.Run("stored RAR", func(t *testing.T) {
		f := newFakeFetcher()
		video := mkvBytes(21, 3_000_000)
		vols := buildRAR(t, []archivetest.RARFile{{Name: "Film/Film.mkv", Data: video}}, archivetest.RAROptions{Version: 5, VolumeSize: 400_000, NewNumbering: true})
		doc := postVolumes(t, f, 70_001, vols, newStyle("Film"))
		disk := openCache(t, 1<<30)
		c := heldCheck{t, disk, f, openSource(t, quietEngine(t, f, disk), "rar", doc).(*source), video}
		// Volumes that no read has checked are not taken for what they seem.
		c.held("before any read", 1_500_000, 100_000, 0)
		for off := int64(0); off < 1_000_000; off += 100_000 {
			c.fetch(off, 100_000)
		}
		waitFor(t, "articles on disk", func() bool { return onDisk(c.src, disk, 0, 1_000_000) })
		c.held("across volumes", 300_000, 600_000, 600_000)
	})
	t.Run("encrypted", func(t *testing.T) {
		f := newFakeFetcher()
		doc := passwordNZB(postVolumes(t, f, 1009, [][]byte{readFixture(t, "7z-crypto/content.7z")}, func(int) string { return "video.7z" }), "Secret")
		disk := openCache(t, 1<<30)
		c := heldCheck{t, disk, f, openSource(t, quietEngine(t, f, disk), "7z", doc).(*source), readFixture(t, "7z-crypto/video.mkv")}
		c.fetch(0, 5000)
		waitFor(t, "articles on disk", func() bool { return c.src.HeldFrom(0, 5000) == 5000 }) // written after the read
		c.held("an encrypted archive", 0, 5000, 5000)
	})
}

// While the volumes between the first and the last are still unknown, the
// layout holds a marker for them, or a guess where their bytes are. Finding
// them out replaces the layout, takes the gap away and makes them checked, in
// one step.
func TestHeldReadWhileAnArchiveIsResolved(t *testing.T) {
	f := newFakeFetcher()
	video := mkvBytes(21, 3_000_000)
	vols := buildRAR(t, []archivetest.RARFile{{Name: "Film/Film.mkv", Data: video}}, archivetest.RAROptions{Version: 5, VolumeSize: 400_000, NewNumbering: true})
	src := openSource(t, quietEngine(t, f, openCache(t, 1<<30)), "rar", postVolumes(t, f, 70_001, vols, newStyle("Film"))).(*source)
	if _, err := src.ReadAtPrefetchContext(t.Context(), make([]byte, len(video)), 0); err != nil {
		t.Fatal(err)
	}
	p := src.plan
	p.mu.Lock()
	known := p.lay
	if !p.initRARAnchors() {
		p.mu.Unlock()
		t.Fatal("no gap to resolve")
	}
	marked := p.lay
	guess := &layout{version: known.version, size: known.size, ext: slices.Clone(known.ext)}
	for i := range guess.ext {
		guess.ext[i].off++
	}
	checked, open := p.verified, make([]bool, len(p.verified))
	p.uniformRAR = false
	p.mu.Unlock()
	want := known.pieces(1_200_000, 100_000)
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for step := 0; ; step = (step + 1) % 4 {
			select {
			case <-stop:
				return
			default:
			}
			p.mu.Lock()
			p.rarGap, p.lay, p.verified = false, known, checked
			switch step {
			case 0:
				p.rarGap, p.lay = true, marked
			case 2:
				p.lay, p.verified = guess, open
			}
			p.mu.Unlock()
		}
	}()
	defer func() {
		close(stop)
		<-stopped
	}()
	for range 50_000 {
		if got := p.heldPieces(1_200_000, 1_300_000); len(got) != 0 && !slices.Equal(got, want) {
			t.Fatalf("a guess or a marker was taken for the video: %+v, want %+v", got, want)
		}
		if got, _, _ := p.previewPieces(1_200_000, 1_300_000); len(got) != 0 && !slices.Equal(got, want) {
			t.Fatalf("for a preview: %+v, want %+v", got, want)
		}
	}
}
