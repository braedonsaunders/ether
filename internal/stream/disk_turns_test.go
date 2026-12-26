package stream

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/archive/archivetest"
	"github.com/braedonsaunders/ether/internal/core"
)

// oneHeadDisk serves one read at a time.
type oneHeadDisk struct {
	memSegmentCache
	head  chan struct{}
	took  time.Duration
	looks atomic.Int64
}

func (d *oneHeadDisk) Has(id string, seg int) bool {
	d.looks.Add(1)
	return d.Listed(id, seg)
}

func (d *oneHeadDisk) Listed(id string, seg int) bool {
	_, ok := d.memSegmentCache.Get(id, seg)
	return ok
}

func (d *oneHeadDisk) Get(id string, seg int) ([]byte, bool) {
	b, ok := d.memSegmentCache.Get(id, seg)
	if ok {
		d.head <- struct{}{}
		time.Sleep(d.took)
		<-d.head
	}
	return b, ok
}

// A film plays from a hard disk while all lines of a subtitle track are read
// from it. Before, 48 of those reads stood in front of each of the player's.
func TestSubtitleTrackGivesWayToThePlayerAtTheDisk(t *testing.T) {
	const parts, lines = 400, 300
	read := func(t *testing.T, stored bool, player time.Duration) (longest, track time.Duration, atOnce int64) {
		synctest.Test(t, func(t *testing.T) {
			f := newFakeFetcher()
			disk := &oneHeadDisk{head: make(chan struct{}, 1), took: 20 * time.Millisecond}
			e := newTestEngine(t, f, disk, Options{HotBufferBytes: 40 * playPart, ReadAheadMin: 2 * playPart, ReadAheadMax: 4 * playPart})
			doc := post(t, f, playPart, postFile{name: "film.mkv", data: mkvBytes(3, parts*playPart)})
			src := openSource(t, e, "film", doc).(*source)
			if stored {
				if err := e.prefetchRange(t.Context(), src.rel, src.plan, "film", 0, src.plan.size); err != nil {
					t.Fatal(err)
				}
			}
			f.resetCounts()
			f.latency = 100 * time.Millisecond
			f.maxInflight.Store(0)
			began := time.Now()
			next := make(chan int64)
			var wg sync.WaitGroup
			for range 48 {
				wg.Go(func() {
					for off := range next {
						ctx := core.WithSubtitleTrackRead(t.Context())
						if _, err := src.ReadMetadataAtContext(ctx, make([]byte, 100), off); err != nil {
							t.Error(err)
						}
					}
				})
			}
			wg.Go(func() {
				for i := range int64(lines) {
					next <- (parts - lines + i) * playPart
				}
				close(next)
			})
			ended := make(chan struct{})
			go func() { wg.Wait(); track = time.Since(began); close(ended) }()
			if player >= 0 {
				buf := make([]byte, playPart)
				for off := int64(0); off < 80*playPart; off += playPart {
					at := time.Now()
					if _, err := src.ReadAt(buf, off); err != nil {
						t.Fatal(err)
					}
					longest = max(longest, time.Since(at))
					time.Sleep(player)
				}
			}
			<-ended
			atOnce = f.maxInflight.Load()
		})
		return
	}

	longest, track, _ := read(t, true, 100*time.Millisecond)
	t.Logf("player waited at most %v, track read in %v", longest, track)
	if longest > 200*time.Millisecond {
		t.Errorf("the player waited %v for one read", longest)
	}
	_, alone, _ := read(t, true, -1)
	t.Logf("track alone in %v", alone)
	longest, track, _ = read(t, true, 0)
	t.Logf("player at full speed: waited at most %v, track in %v", longest, track)
	if track > 2*alone+2*time.Second {
		t.Errorf("a player that takes all it can get kept the track waiting: %v, alone %v", track, alone)
	}
	if _, _, atOnce := read(t, false, -1); atOnce < 40 {
		t.Errorf("%d lines at once from Usenet, want as before", atOnce)
	}
}

// The reserve of a film that is stored asks the index, not each file.
func TestReserveOfAStoredFilmDoesNotOpenItsFiles(t *testing.T) {
	f := newFakeFetcher()
	disk := &oneHeadDisk{head: make(chan struct{}, 1)}
	e := newTestEngine(t, f, disk, Options{})
	doc := post(t, f, playPart, postFile{name: "film.mkv", data: mkvBytes(3, 20*playPart)})
	src := openSource(t, e, "film", doc).(*source)
	if err := e.prefetchRange(t.Context(), src.rel, src.plan, "film", 0, src.plan.size); err != nil {
		t.Fatal(err)
	}
	f.resetCounts()
	disk.looks.Store(0)
	if err := e.prefetchRange(t.Context(), src.rel, src.plan, "film", 0, src.plan.size); err != nil {
		t.Fatal(err)
	}
	if disk.looks.Load() != 0 || f.totalCalls() != 0 {
		t.Errorf("%d files looked at, %d articles fetched", disk.looks.Load(), f.totalCalls())
	}
}

// A read that also needs an article nobody sends keeps no place at the disk, be it
// one of the range or a volume's header in front of it.
func TestStoredReadsGoOnBesideThoseThatWaitForAProvider(t *testing.T) {
	const part = 64 << 10
	for _, tc := range []struct {
		name    string
		missing func(p *plan) (volume, article int, waiting int64) // and where the waiting reads begin
	}{
		{"half stored", func(p *plan) (int, int, int64) { return 1, 3, p.layout().ext[1].inner }},
		{"volume's place not confirmed", func(p *plan) (int, int, int64) { return 5, 0, p.layout().ext[8].inner }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := &stallFetcher{fakeFetcher: newFakeFetcher(), release: make(chan struct{})}
				vols := buildRAR(t, []archivetest.RARFile{{Name: "film.mkv", Data: mkvBytes(3, 5<<20)}}, archivetest.RAROptions{Version: 5, VolumeSize: 256 << 10, NewNumbering: true})
				doc := postVolumes(t, f.fakeFetcher, part, vols, newStyle("film"))
				disk := &oneHeadDisk{head: make(chan struct{}, 1)}
				filled := openSource(t, newTestEngine(t, f.fakeFetcher, disk, Options{}), "film", doc).(*source)
				if err := filled.e.prefetchRange(t.Context(), filled.rel, filled.plan, "film", 0, filled.plan.size); err != nil {
					t.Fatal(err)
				}
				volume, article, waiting := tc.missing(filled.plan)
				disk.mu.Lock()
				delete(disk.segs, disk.key("film", filled.plan.vols[volume].cacheSlot(article)))
				disk.mu.Unlock()

				src := openSource(t, newTestEngine(t, f, disk, Options{ReadTimeout: time.Hour}), "film", doc).(*source)
				if src.plan.isVerified(8) {
					t.Fatal("volume 8 is confirmed at the start")
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				for range diskAside {
					go func() { _, _ = src.ReadAtPrefetchContext(ctx, make([]byte, 200<<10), waiting) }()
				}
				time.Sleep(time.Second)
				if f.stalled.Load() == 0 {
					t.Fatal("nothing waits for the provider")
				}
				at := time.Now()
				for i := range int64(3) {
					if _, err := src.ReadAtPrefetchContext(t.Context(), make([]byte, 100), i*part); err != nil {
						t.Fatal(err)
					}
				}
				if took := time.Since(at); took > time.Second {
					t.Errorf("reads of what is stored took %v", took)
				}
			})
		})
	}
}

func TestDiskTurnEndsWithItsReader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := newDiskTurns()
		playing, err := d.take(t.Context(), diskPlayer)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		for who, places := range map[diskReader]int{diskTrack: diskTracks, diskOther: diskAside} {
			for range places + 1 { // the last one waits for a place
				go func() {
					if _, err := d.take(ctx, who); err == nil {
						t.Errorf("reader %d went before the player", who)
					}
				}()
			}
		}
		synctest.Wait()
		cancel()
		synctest.Wait()
		playing()
		for range diskAside {
			if _, err := d.take(t.Context(), diskOther); err != nil {
				t.Error(err)
			}
		}
		// A chosen track doesn't wait for work beside playback, that work does.
		var tracks []func()
		for range diskTracks {
			done, err := d.take(t.Context(), diskTrack)
			if err != nil {
				t.Error(err)
			}
			tracks = append(tracks, done)
		}
		<-d.places[diskOther]
		went := false
		go func() { _, _ = d.take(t.Context(), diskOther); went = true }()
		synctest.Wait()
		if went {
			t.Error("work beside playback went before a chosen track")
		}
		for _, done := range tracks {
			done()
		}
		synctest.Wait()
		if !went || len(d.under) != 0 {
			t.Errorf("went %v, %d reads left over", went, len(d.under))
		}
	})
}

// Nobody's picture waits for the lines of a stored track, so they don't make a slow
// disk count as too slow for a player.
func TestStoredTrackIsNotFetchedAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const lines = 100
		f := newFakeFetcher()
		disk := &oneHeadDisk{head: make(chan struct{}, 1), took: 300 * time.Millisecond}
		e := newTestEngine(t, f, disk, Options{})
		doc := post(t, f, 64<<10, postFile{name: "film.mkv", data: mkvBytes(3, lines*64<<10)})
		src := openSource(t, e, "film", doc).(*source)
		if err := e.prefetchRange(t.Context(), src.rel, src.plan, "film", 0, src.plan.size); err != nil {
			t.Fatal(err)
		}
		f.resetCounts()
		var wg sync.WaitGroup
		for i := range int64(lines) {
			wg.Go(func() {
				if _, err := src.ReadMetadataAtContext(core.WithSubtitleTrackRead(t.Context()), make([]byte, 100), i*64<<10); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		if n := f.totalCalls(); n != 0 || e.disk.aside() {
			t.Errorf("%d stored articles fetched again, disk left alone: %v", n, e.disk.aside())
		}
	})
}
