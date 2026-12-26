package stream

import (
	"errors"
	"runtime/debug"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const slowDiskPart = 700 << 10

// slowDisk stores one article after the other at a given speed.
type slowDisk struct {
	speed float64 // bytes per second
	fails bool
	stop  chan struct{} // set: nothing is written until it closes
	turn  chan struct{}

	mu     sync.Mutex
	stored map[int][]byte
}

func newSlowDisk(speed float64) *slowDisk {
	return &slowDisk{speed: speed, turn: make(chan struct{}, 1), stored: map[int][]byte{}}
}

func (d *slowDisk) Put(_ string, seg int, data []byte) error {
	d.turn <- struct{}{}
	defer func() { <-d.turn }()
	if d.stop != nil {
		<-d.stop
	}
	if d.fails {
		return errors.New("disk error")
	}
	time.Sleep(time.Duration(float64(len(data)) / d.speed * float64(time.Second)))
	d.mu.Lock()
	defer d.mu.Unlock()
	d.stored[seg] = data
	return nil
}

func (d *slowDisk) Get(_ string, seg int) ([]byte, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	data, ok := d.stored[seg]
	return data, ok
}

func (d *slowDisk) Has(id string, seg int) bool { _, ok := d.Get(id, seg); return ok }

func (d *slowDisk) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.stored)
}

func (*slowDisk) Pin(string, string) error   { return nil }
func (*slowDisk) Unpin(string, string) error { return nil }
func (*slowDisk) Usage() (int64, int64)      { return 0, 0 }

// slowDiskFilm opens a film of n articles, each 200 ms away, with room for
// 16 MB waiting for the disk.
func slowDiskFilm(t *testing.T, disk *slowDisk, n int) (*Engine, *fakeFetcher, *source, []byte) {
	old := debug.SetMemoryLimit(512 << 20)
	t.Cleanup(func() { debug.SetMemoryLimit(old) })
	f := newFakeFetcher()
	doc := post(t, f, slowDiskPart, postFile{name: "film.mkv", data: mkvBytes(1, n*slowDiskPart)})
	f.latency = 200 * time.Millisecond
	e := New(f, disk, Options{}, nil)
	src, err := e.Open(t.Context(), "film", doc)
	if err != nil {
		t.Fatal(err)
	}
	return e, f, src.(*source), doc
}

// playThrough reads all of src and returns the longest a read took.
func playThrough(t *testing.T, src *source) (longest time.Duration) {
	buf := make([]byte, 256<<10)
	for off := int64(0); off < src.plan.size; {
		at := time.Now()
		n, err := src.ReadAt(buf, off)
		longest = max(longest, time.Since(at))
		off += int64(n)
		if err != nil && off < src.plan.size {
			t.Fatalf("read at %d: %v", off, err)
		}
	}
	return longest
}

func fetchedOnce(t *testing.T, f *fakeFetcher) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for id, n := range f.bodyCalls {
		if n != 1 {
			t.Errorf("article %s was fetched %d times", id, n)
		}
	}
}

// A player gets what was fetched whether the cache disk keeps up, is slow,
// fails or hangs, and no article is fetched a second time for it.
func TestThePlayerNeverWaitsForTheCacheDisk(t *testing.T) {
	const parts = 150
	for _, tc := range []struct {
		name string
		disk func(*slowDisk)
		all  bool // the disk has time for every article
	}{
		{"fast", func(d *slowDisk) { d.speed = 100e6 }, true},
		{"slow", func(d *slowDisk) { d.speed = 1e6 }, false},
		{"hanging", func(d *slowDisk) { d.stop = make(chan struct{}) }, false},
		{"failing", func(d *slowDisk) { d.fails = true }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				disk := newSlowDisk(100e6)
				tc.disk(disk)
				e, f, src, _ := slowDiskFilm(t, disk, parts)
				longest := playThrough(t, src)
				if longest > 2*f.latency {
					t.Errorf("a read waited %v with Usenet %v away", longest, f.latency)
				}
				fetchedOnce(t, f)
				e.mu.Lock()
				waiting := e.persistBytes
				e.mu.Unlock()
				if waiting > 16<<20 {
					t.Errorf("%d bytes wait for the disk", waiting)
				}
				if disk.stop != nil {
					close(disk.stop)
				}
				_ = src.Close()
				_ = e.Close()
				if n := disk.count(); tc.all && n != parts {
					t.Errorf("%d of %d articles were kept", n, parts)
				} else if !tc.all && n == parts {
					t.Error("the disk kept up: the test shows nothing")
				}
			})
		})
	}
}

// What is fetched only to be kept goes at the disk's pace and leaves half of
// the room to what is played. A reader takes such an article while it waits.
func TestAPrefetchWaitsForTheCacheDisk(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const parts = 60
		disk := newSlowDisk(1e6)
		disk.stop = make(chan struct{})
		e, f, src, doc := slowDiskFilm(t, disk, parts)
		e.UpdateParallelism(0, 0, 30)
		done := make(chan error, 1)
		go func() { done <- e.DurablePrefetch(t.Context(), "film", doc, 0, src.plan.size) }()
		time.Sleep(time.Minute)
		synctest.Wait()
		e.mu.Lock()
		waiting := e.persistBytes
		e.mu.Unlock()
		if waiting == 0 || waiting > 8<<20 {
			t.Errorf("%d bytes of a prefetch wait for the disk, want at most half of 16 MiB", waiting)
		}
		if n := len(f.bodyCalls); n >= parts {
			t.Errorf("all %d articles were fetched while the disk stood still", n)
		}
		if longest := playThrough(t, src); longest > 2*f.latency {
			t.Errorf("a read waited %v", longest)
		}
		fetchedOnce(t, f)
		close(disk.stop)
		if err := <-done; err != nil {
			t.Error(err)
		}
		if n := disk.count(); n != parts {
			t.Errorf("%d of %d articles were kept", n, parts)
		}
		_ = src.Close()
		_ = e.Close()
	})
}

// The same with the read-ahead to the disk beside the reader, at the pace of a
// film of 75 Mbit/s and with one jump.
func TestAFilmPlaysOnBesideTheReadAheadToASlowDisk(t *testing.T) {
	for _, tc := range []struct {
		name  string
		speed float64
		hangs bool
	}{{"fast", 100e6, false}, {"slow", 1e6, false}, {"hanging", 1e6, true}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const rate = 75e6 / 8
				disk := newSlowDisk(tc.speed)
				if tc.hangs {
					disk.stop = make(chan struct{})
				}
				e, f, src, _ := slowDiskFilm(t, disk, 200)
				e.UpdatePlaybackReadAhead(5 * time.Minute)
				src.SetPlaybackRate(rate)
				buf := make([]byte, 256<<10)
				var longest time.Duration
				play := func(from, to int64) {
					began, start := time.Now(), from
					for from < to {
						at := time.Now()
						n, err := src.ReadAt(buf, from)
						if err != nil && from+int64(n) < src.plan.size {
							t.Fatalf("read at %d: %v", from, err)
						}
						longest = max(longest, time.Since(at))
						from += int64(n)
						time.Sleep(time.Until(began.Add(time.Duration(float64(from-start) / rate * float64(time.Second)))))
					}
				}
				play(0, src.plan.size*4/10)
				play(src.plan.size*6/10, src.plan.size)
				if longest > 2*f.latency {
					t.Errorf("a read waited %v", longest)
				}
				fetched, twice := 0, 0
				f.mu.Lock()
				for _, n := range f.bodyCalls {
					fetched += n
					twice += n - 1
				}
				f.mu.Unlock()
				// Around a start and a jump the two read-aheads may meet once.
				if twice > 25 {
					t.Errorf("%d articles were fetched a second time", twice)
				}
				t.Logf("longest wait %v, %d articles fetched, %d of them a second time, %d kept", longest, fetched, twice, disk.count())
				if disk.stop != nil {
					close(disk.stop)
				}
				_ = src.Close()
				_ = e.Close()
			})
		})
	}
}

var _ core.SegmentCache = (*slowDisk)(nil)
