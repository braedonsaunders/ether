package stream

import (
	"context"
	"io"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// sleepyDisk answers no read before awake, or never.
type sleepyDisk struct {
	*slowDisk
	second  *slowDisk // of everything but "film"
	shared  bool      // between servers: its index doesn't tell
	awake   time.Time
	never   chan struct{}
	missing int
	reading int
	most    int
}

func (d *sleepyDisk) film(id string) *slowDisk {
	if id == "film" {
		return d.slowDisk
	}
	return d.second
}

func (d *sleepyDisk) Put(id string, seg int, data []byte) error {
	return d.film(id).Put(id, seg, data)
}
func (d *sleepyDisk) Has(id string, seg int) bool { return d.film(id).Has(id, seg) }

func (d *sleepyDisk) Get(id string, seg int) ([]byte, bool) {
	if !d.Has(id, seg) {
		return nil, false // the index or its database knows
	}
	d.mu.Lock()
	d.reading++
	d.most = max(d.most, d.reading)
	awake := d.awake
	d.mu.Unlock()
	if d.never != nil {
		<-d.never
	}
	time.Sleep(time.Until(awake))
	d.mu.Lock()
	d.reading--
	d.mu.Unlock()
	return d.film(id).Get(id, seg)
}

// Listed is the cache's index: it tells without the disk.
func (d *sleepyDisk) Listed(id string, seg int) bool { return !d.shared && d.Has(id, seg) }
func (d *sleepyDisk) IndexTells() bool               { return !d.shared }

// aside reports whether the disk is left alone until it has answered again.
func (d *diskWait) aside() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return !d.until.IsZero()
}

const storedParts, storedRate = 600, 4e6

// storedFilm opens a film that lies on the disk as a whole and has a player at its
// beginning. nothing of it has been read.
func storedFilm(t *testing.T) (*sleepyDisk, *Engine, *fakeFetcher, *source) {
	disk := &sleepyDisk{slowDisk: newSlowDisk(1e9), second: newSlowDisk(1e9)}
	f := newFakeFetcher()
	doc := post(t, f, slowDiskPart, postFile{name: "film.mkv", data: mkvBytes(1, storedParts*slowDiskPart)})
	f.latency = 200 * time.Millisecond
	opts := Options{HotBufferBytes: 16 << 20}
	opts.OnMissing = func(string, string) { disk.missing++ }
	filler := New(f, disk, opts, nil)
	if err := filler.DurablePrefetch(t.Context(), "film", doc, 0, storedParts*slowDiskPart); err != nil {
		t.Fatal(err)
	}
	_ = filler.Close()
	e := New(f, disk, opts, nil)
	src, err := e.Open(t.Context(), "film", doc)
	if err != nil {
		t.Fatal(err)
	}
	s := src.(*source)
	s.SetPlaybackRate(storedRate)
	return disk, e, f, s
}

// playPaced reads [from, to) at the pace of the film for a player that has ahead ready.
func playPaced(t *testing.T, src *source, from, to int64, ahead time.Duration) (longest time.Duration) {
	buf := make([]byte, 256<<10)
	for off, next := from, time.Now(); off < to; {
		src.SetReadAheadLead(max(0, off-int64(ahead.Seconds()*storedRate)), 1<<20)
		at := time.Now()
		n, err := src.ReadAt(buf, off)
		if err != nil && off+int64(n) < src.plan.size {
			t.Fatalf("read at %d: %v", off, err)
		}
		longest = max(longest, time.Since(at))
		off += int64(n)
		next = next.Add(time.Duration(float64(n) / storedRate * float64(time.Second)))
		time.Sleep(time.Until(next))
	}
	return longest
}

func (f *fakeFetcher) total() (n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.bodyCalls {
		n += c
	}
	return n
}

func TestAStoredFilmOnASleepingDisk(t *testing.T) {
	half := int64(storedParts / 2 * slowDiskPart)
	for _, tc := range []struct {
		name  string
		ahead time.Duration
	}{{"plenty ready", 50 * time.Second}, {"nothing ready", 0}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				disk, e, f, src := storedFilm(t)
				playPaced(t, src, half/2, half, tc.ahead)
				before := f.total()
				disk.mu.Lock()
				disk.awake = time.Now().Add(8 * time.Second)
				disk.mu.Unlock()
				longest := playPaced(t, src, half, half*3/2, tc.ahead)
				fetched := f.total() - before
				t.Logf("longest wait %v, %d articles fetched although they are stored", longest, fetched)
				if tc.ahead > 0 {
					if fetched != 0 {
						t.Errorf("%d stored articles were fetched for a player that had enough", fetched)
					}
				} else if longest > 2*time.Second {
					t.Errorf("a player with nothing ready waited %v", longest)
				}
				// It is used again once it answers.
				hits, before := e.cacheHits.Load(), f.total()
				playPaced(t, src, half*3/2, src.plan.size, tc.ahead)
				if e.cacheHits.Load() == hits || f.total()-before > storedParts/4 {
					t.Errorf("after it woke: %d articles from the disk, %d fetched", e.cacheHits.Load()-hits, f.total()-before)
				}
				if disk.count() != storedParts {
					t.Errorf("%d articles on the disk", disk.count())
				}
				_ = src.Close()
				_ = e.Close()
			})
		})
	}
}

func TestAStoredFilmOnADiskThatNoLongerAnswers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		disk, e, f, src := storedFilm(t)
		playPaced(t, src, 0, 20*slowDiskPart, 0)
		before := f.total()
		disk.never = make(chan struct{})
		longest := playPaced(t, src, 20*slowDiskPart, src.plan.size, 0)
		if longest > 2*time.Second {
			t.Errorf("a read waited %v", longest)
		}
		if n := f.total() - before; n > storedParts*11/10 {
			t.Errorf("%d articles were fetched for %d", n, storedParts)
		}
		if disk.most > diskHanging+defaultPrefetchParallel {
			t.Errorf("%d reads hang in the disk", disk.most)
		}
		close(disk.never)
		_ = src.Close()
		_ = e.Close()
	})
}

// A player reads many pieces at once. That each of them took a while is one wait, and a
// disk that is only slow isn't left alone for it. The same waits one after the other are.
func TestWaitsSideBySideCountOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const took = 400 * time.Millisecond
		for name, tc := range map[string]struct {
			beside, times int
			aside         bool
		}{"at once": {8, 1, false}, "at once, twice": {8, 2, false}, "one after the other": {1, 8, true}} {
			d := newDiskWait(func() {})
			for range tc.times {
				time.Sleep(took)
				for range tc.beside {
					d.noteWait(took, 0, diskStep)
				}
			}
			if d.aside() != tc.aside {
				t.Errorf("%s: left alone %v", name, d.aside())
			}
		}
	})
}

// A player that doesn't tell where its picture is meets a disk that sleeps for ten seconds.
// The piece that wakes it is late, and right after it the disk brings what is stored.
func TestADiskThatWokeUpIsReadFromAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		disk, e, f, src := storedFilm(t)
		playPaced(t, src, 0, 20*slowDiskPart, 0)
		disk.mu.Lock()
		disk.awake = time.Now().Add(10 * time.Second)
		awake := disk.awake
		disk.mu.Unlock()
		at := int64(20)
		for ; time.Now().Before(awake); at++ {
			if took := playPaced(t, src, at*slowDiskPart, (at+1)*slowDiskPart, 0); took > 2*time.Second {
				t.Errorf("a read waited %v", took)
			}
		}
		before := f.total()
		playPaced(t, src, at*slowDiskPart, src.plan.size, 0)
		if n, most := f.total()-before, int(2*diskRestFirst.Seconds()*storedRate/slowDiskPart); n > most {
			t.Errorf("%d of %d stored articles fetched after the disk was awake, at most %d", n, storedParts-at, most)
		}
		_ = src.Close()
		_ = e.Close()
	})
}

// A trial whose reader leaves at once says nothing about the disk. One that has no
// answer in time does, also when the fetch beside it came first and ended it.
func TestATrialWhoseReaderLeavesBeginsNoRest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, tc := range []struct {
			took time.Duration
			left bool
			rest bool
		}{{10 * time.Millisecond, true, false}, {10 * time.Millisecond, false, true}, {time.Second, true, true}} {
			d := newDiskWait(func() {})
			d.noteWait(diskWaitSum, 0, diskStep)
			time.Sleep(diskRest)
			ctx, cancel := context.WithCancel(t.Context())
			d.begin(func() bool { return true })
			d.read(ctx, true, true, func() *segData {
				time.Sleep(tc.took)
				if tc.left {
					cancel()
				}
				return nil
			})
			cancel()
			if d.rests() != tc.rest || !d.aside() {
				t.Errorf("%+v: rests %v, left alone %v", tc, d.rests(), d.aside())
			}
		}
	})
}

// The index knows without the disk that a piece isn't stored. While somebody plays a
// new film, such answers neither hide a disk that hangs nor end its rest.
func TestWhatIsNotStoredIsNoAnswerOfTheDisk(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, brings := range []bool{false, true} {
			d := newDiskWait(func() {})
			_, _, answered, _ := d.begin(func() bool { return true })
			for range 100 {
				d.read(t.Context(), false, false, func() (seg *segData) {
					time.Sleep(10 * time.Millisecond)
					if brings {
						seg = &segData{}
					}
					return seg
				})
			}
			if left := d.noteWait(diskWaitSum, answered, diskStep); left == brings {
				t.Errorf("pieces brought %v: left alone %v", brings, left)
			}
			if brings {
				continue
			}
			for _, seg := range []*segData{nil, {}} {
				time.Sleep(diskRest)
				if _, ask, _, _ := d.begin(func() bool { return true }); !ask {
					t.Fatal("not asked again")
				}
				d.read(t.Context(), true, true, func() *segData { return seg })
				if d.aside() != (seg == nil) {
					t.Errorf("answer %v: left alone %v", seg != nil, d.aside())
				}
			}
		}
	})
}

// The disk was too slow once and is well again. Then somebody plays a film of which
// nothing is stored, or has begun it just then: its read-ahead to the disk fills as if
// nothing had happened, also while the app reads nothing for a minute.
func TestReadAheadOfANewFilmGoesOnAfterADiskWasLeftAlone(t *testing.T) {
	for _, tc := range []struct{ quiet, shared bool }{{false, false}, {true, false}, {false, true}, {true, true}} {
		quiet := tc.quiet
		stored := func(t *testing.T, slept bool) (n int) {
			synctest.Test(t, func(t *testing.T) {
				disk, e, f, src := storedFilm(t)
				e.UpdatePlaybackReadAhead(5 * time.Minute)
				disk.shared = tc.shared
				if slept {
					playPaced(t, src, 0, 20*slowDiskPart, 0)
					disk.mu.Lock()
					disk.awake = time.Now().Add(12 * time.Second)
					disk.mu.Unlock()
					for i := int64(20); !e.disk.aside(); i++ {
						if i == storedParts {
							t.Fatal("the disk was not left alone")
						}
						playPaced(t, src, i*slowDiskPart, (i+1)*slowDiskPart, 0)
					}
				}
				_ = src.Close()
				if !quiet {
					time.Sleep(time.Minute)
				}
				doc := post(t, f, slowDiskPart, postFile{name: "new.mkv", data: mkvBytes(2, 600*slowDiskPart)})
				opened, err := e.Open(t.Context(), "new", doc)
				if err != nil {
					t.Fatal(err)
				}
				film := opened.(*source)
				film.SetPlaybackRate(storedRate)
				if quiet {
					if _, err := film.ReadAt(make([]byte, 60*slowDiskPart), 0); err != nil {
						t.Fatal(err)
					}
					time.Sleep(time.Minute)
				} else {
					playPaced(t, film, 0, 100*slowDiskPart, 0)
				}
				n = disk.second.count()
				_ = film.Close()
				_ = e.Close()
			})
			return n
		}
		before, after := stored(t, false), stored(t, true)
		if before < 300 {
			t.Fatalf("%+v: only %d articles read ahead without trouble", tc, before)
		}
		if after < before*8/10 {
			t.Errorf("%+v: %d articles on the disk, without the trouble %d", tc, after, before)
		}
		t.Logf("%+v: %d articles on the disk, without the trouble %d", tc, after, before)
	}
}

// A disk that is well again is read from again, also where servers share it and the
// index can't say what is stored, and also for a film stored under another listing.
func TestAStoredFilmIsReadAgainAfterADiskWasLeftAlone(t *testing.T) {
	for _, tc := range []struct {
		name, id string
		shared   bool
	}{{"own disk", "film", false}, {"shared between servers", "film", true}, {"another listing", "listed elsewhere", false}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				disk, e, f, src := storedFilm(t)
				disk.shared = tc.shared
				doc := post(t, f, slowDiskPart, postFile{name: "film.mkv", data: mkvBytes(1, storedParts*slowDiskPart)})
				again, err := e.Open(t.Context(), tc.id, doc)
				if err != nil {
					t.Fatal(err)
				}
				disk.mu.Lock()
				disk.awake = time.Now().Add(12 * time.Second)
				disk.mu.Unlock()
				for i := int64(0); !e.disk.aside(); i++ {
					if i == storedParts {
						t.Fatal("the disk was not left alone")
					}
					playPaced(t, src, i*slowDiskPart, (i+1)*slowDiskPart, 0)
				}
				_ = src.Close()
				time.Sleep(time.Minute)
				before := f.total()
				playPaced(t, again.(*source), 200*slowDiskPart, 400*slowDiskPart, 0)
				if n := f.total() - before; n > 30 || e.disk.aside() {
					t.Errorf("%d of 200 stored articles fetched, left alone %v", n, e.disk.aside())
				}
				_ = again.Close()
				_ = e.Close()
			})
		})
	}
}

// An article that no provider has any more is waited for, and counts as missing only
// when the disk hasn't got it either.
func TestADiskThatIsLateStillGivesWhatNobodyElseHas(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		disk, e, f, src := storedFilm(t)
		f.mu.Lock()
		for id := range f.articles {
			f.missing[id] = true
		}
		f.mu.Unlock()
		disk.awake = time.Now().Add(6 * time.Second)
		buf := make([]byte, 64<<10)
		if _, err := src.ReadAt(buf, 50*slowDiskPart); err != nil {
			t.Fatal(err)
		}
		if disk.missing != 0 {
			t.Errorf("%d stored articles were called missing", disk.missing)
		}
		_ = src.Close()
		_ = e.Close()
	})
}

var _ core.SegmentCache = (*sleepyDisk)(nil)

// A disk that works is never left alone, however many read from it at once: nothing
// that is stored is fetched again.
func TestAWorkingDiskIsNotLeftAlone(t *testing.T) {
	ms := time.Millisecond
	for _, tc := range []struct {
		name           string
		took           time.Duration
		heads          int
		parts          int
		lines, players int // small reads all over the file, four at a time; players at full speed
		rate           int64
	}{
		{"small reads", 10 * ms, 1, 480, 400, 0, 0},
		{"small reads beside a player", 10 * ms, 1, 480, 400, 1, 0},
		{"one player on a slow hard disk", 40 * ms, 1, 480, 0, 1, 0},
		{"five players", 5 * ms, 1, 480, 0, 5, 0},
		{"five players wait in a line", 10 * ms, 1, 1200, 0, 5, 0},
		{"five films of 75 Mbit/s", 10 * ms, 1, 1200, 0, 5, 75e6 / 8},
		{"eight players on a NAS", 15 * ms, 64, 480, 0, 8, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFakeFetcher()
				disk := &oneHeadDisk{head: make(chan struct{}, tc.heads), took: tc.took}
				doc := post(t, f, slowDiskPart, postFile{name: "film.mkv", data: mkvBytes(3, tc.parts*slowDiskPart)})
				if err := newTestEngine(t, f, disk, Options{}).DurablePrefetch(t.Context(), "film", doc, 0, int64(tc.parts*slowDiskPart)); err != nil {
					t.Fatal(err)
				}
				e := newTestEngine(t, f, disk, Options{HotBufferBytes: 256 << 20})
				src := openSource(t, e, "film", doc).(*source)
				f.resetCounts()
				f.latency = 200 * ms
				lines := make(chan int64)
				var wg sync.WaitGroup
				for range 4 {
					wg.Go(func() {
						for off := range lines {
							_, _ = src.ReadMetadataAtContext(t.Context(), make([]byte, 100), off)
						}
					})
				}
				wg.Go(func() {
					for i := range int64(tc.lines) {
						lines <- i * slowDiskPart
					}
					close(lines)
				})
				for v := range tc.players {
					wg.Go(func() {
						player := openSource(t, e, "film", doc).(*source)
						player.SetPlaybackRate(tc.rate)
						share := int64(tc.parts / tc.players * slowDiskPart)
						_, _ = io.CopyBuffer(struct{ io.Writer }{io.Discard}, io.NewSectionReader(player, int64(v)*share, share), make([]byte, 256<<10))
					})
				}
				wg.Wait()
				if n := f.totalCalls(); n != 0 {
					t.Errorf("%d of %d stored articles fetched again", n, tc.parts)
				}
			})
		})
	}
}

// A disk that works but brings less than what is played is left alone for a while:
// waiting for it would stop the films that Usenet could play.
func TestADiskThatCannotKeepUpIsLeftAlone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const players, parts, rate = 5, 1200, 5e6 // 90 ms an article are enough for one of them
		f := newFakeFetcher()
		disk := &oneHeadDisk{head: make(chan struct{}, 1), took: 90 * time.Millisecond}
		doc := post(t, f, slowDiskPart, postFile{name: "film.mkv", data: mkvBytes(3, parts*slowDiskPart)})
		if err := newTestEngine(t, f, disk, Options{}).DurablePrefetch(t.Context(), "film", doc, 0, parts*slowDiskPart); err != nil {
			t.Fatal(err)
		}
		e := newTestEngine(t, f, disk, Options{HotBufferBytes: 256 << 20})
		f.latency = 200 * time.Millisecond
		var still, longest [players]time.Duration
		var wg sync.WaitGroup
		for v := range players {
			wg.Go(func() {
				player := openSource(t, e, "film", doc).(*source)
				player.SetPlaybackRate(rate)
				buf, from := make([]byte, 256<<10), int64(v*parts/players*slowDiskPart)
				due := time.Now().Add(2 * time.Second)
				for off := from; off < from+200*slowDiskPart; off += int64(len(buf)) {
					_, _ = player.ReadAt(buf, off)
					if late := time.Since(due); late > 0 {
						still[v], longest[v] = still[v]+late, max(longest[v], late)
						due = due.Add(late)
					}
					due = due.Add(time.Duration(float64(len(buf)) / rate * float64(time.Second)))
					time.Sleep(time.Until(due) - 5*time.Second)
				}
			})
		}
		wg.Wait()
		// Players wait diskWaitSum together before the disk is left alone, and which of them
		// is a matter of the order: one can have nearly all of it, and the read it is in.
		for v, d := range still {
			if d > diskWaitSum+diskWaitRead || longest[v] > 2*time.Second {
				t.Errorf("film %d stood still for %v, at most %v at once", v, d, longest[v])
			}
		}
	})
}
