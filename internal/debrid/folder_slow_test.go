package debrid

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// farCache keeps what identifies a block of a farService's film, not its bytes, so
// that a test can play for minutes.
type farCache struct {
	previewTestCache
	mu   sync.Mutex
	held map[int]farBlock
}

type farBlock struct {
	tag  [8]byte
	from byte // the first one, which the others follow from
	size int
}

func (c *farCache) Has(_ string, seg int) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.held[seg]
	return ok
}

func (c *farCache) HasIndexedSegment(id string, seg int) bool { return c.Has(id, seg) }

func (c *farCache) Get(_ string, seg int) ([]byte, bool) {
	c.mu.Lock()
	b, ok := c.held[seg]
	c.mu.Unlock()
	if !ok {
		return nil, false
	}
	data := make([]byte, 8+b.size)
	copy(data, b.tag[:])
	_, _ = (&patterned{size: farSize, off: int64(b.from)}).Read(data[8:])
	return data, true
}

func (c *farCache) ReadIndexedSegment(id string, seg int) ([]byte, bool) { return c.Get(id, seg) }

func (c *farCache) Put(_ string, seg int, data []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.held[seg] = farBlock{tag: [8]byte(data), from: data[8], size: len(data) - 8}
	return nil
}

func (c *farCache) PutPreviewParts(_ context.Context, id string, seg int, tag [8]byte, _, data []byte) error {
	return c.Put(id, seg, append(tag[:], data...))
}

// farFile is the film in the folder, with its size.
type farFile int64

func (f farFile) Size() int64     { return int64(f) }
func (farFile) Name() string      { return "far.mkv" }
func (farFile) ReleaseID() string { return "local:1:7" }
func (farFile) Close() error      { return nil }
func (f farFile) ReadAt(p []byte, off int64) (int, error) {
	return (&patterned{size: int64(f), off: off}).Read(p)
}

// A service that takes long to answer each request keeps a film of a high rate going,
// with all that Ether reads beside the player.
func TestFolderFilmOfASlowServiceGoesOn(t *testing.T) {
	const (
		rate  = 47_000_000 / 8
		peak  = 2 * rate
		start = 1000 << 20
		play  = 5 * time.Minute
	)
	for name, tc := range map[string]struct {
		buffer time.Duration // of the player
	}{
		"a player that holds 10 s": {buffer: 10 * time.Second},
		"a player that holds 4 s":  {buffer: 4 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newFarService(t, &farCache{held: map[int]farBlock{}})
				r.takes, r.mib, r.size = 2200*time.Millisecond, 52*time.Millisecond, 8<<30
				r.gives, r.file.Size = r.size, r.size
				r.engine.previewLinks = true
				r.file.Open = func(context.Context) (core.MediaSource, error) { return farFile(r.size), nil }
				src := r.play()
				src.SetPlaybackRate(peak)
				ctx, stop := context.WithCancel(t.Context())
				var beside sync.WaitGroup
				end := sync.OnceFunc(func() {
					stop()
					_ = src.Close()
					beside.Wait()
				})
				defer end()
				var window core.WarmReadWindow
				window.Observe(start)
				var read, reads, thumbs, asked int64 // bytes of the player, and what the others got
				var mu sync.Mutex
				beside.Go(func() { // the text and the index
					for at := int64(3 << 20); at < 23<<20 && ctx.Err() == nil; {
						if n, _ := src.ReadAtPrefetchContext(ctx, make([]byte, 1<<20), at); n == 1<<20 {
							mu.Lock()
							reads++
							mu.Unlock()
							at += 1 << 20
						}
						time.Sleep(10 * time.Millisecond)
					}
				})
				beside.Go(func() {
					for at := int64(4 << 30); at < r.size && ctx.Err() == nil; {
						cost, err := src.FillPreview(ctx, at, 1<<20)
						if asked += int64(cost.Requests); err == nil && cost.Received > 0 {
							thumbs++
							at += 50 << 20
						}
						time.Sleep(time.Second)
					}
				})
				beside.Go(func() { // the reserve
					time.Sleep(1600 * time.Millisecond)
					for ctx.Err() == nil {
						mu.Lock()
						at := start + read
						mu.Unlock()
						_, _, _ = src.PrefetchPlaybackRange(ctx, &window, at, 256<<20)
						time.Sleep(10 * time.Second)
					}
				})
				began := time.Now()
				var shown time.Time // the first picture
				var stalls int
				var lost time.Duration
				got, want := make([]byte, 1<<20), farBytes(0, 1<<20+251)
				for {
					// The player reads until it holds enough, and shows it from half of that on.
					played := time.Duration(0)
					if !shown.IsZero() {
						played = time.Since(shown) - lost
						if played >= play {
							break
						}
					}
					if time.Duration(float64(read)/rate*float64(time.Second))-played >= tc.buffer {
						time.Sleep(50 * time.Millisecond)
						continue
					}
					off := start + read
					rctx, done := context.WithCancel(core.WithDirectSeekRead(ctx, core.DirectSeekRead{Length: 1 << 20}))
					window.Observe(off)
					_, err := src.ReadAtConcurrentContext(rctx, got, off)
					done()
					if at := off % 251; err != nil || !bytes.Equal(got, want[at:at+1<<20]) {
						t.Fatalf("at %d: %v", off, err)
					}
					if !shown.IsZero() {
						if late := time.Since(shown) - lost - time.Duration(float64(read)/rate*float64(time.Second)); late > 0 {
							stalls++
							lost += late
							t.Logf("%v after the first picture: %v late", time.Since(shown).Round(time.Millisecond), late.Round(time.Millisecond))
						}
					}
					mu.Lock()
					read += 1 << 20
					mu.Unlock()
					if shown.IsZero() && float64(read)/rate >= tc.buffer.Seconds()/2 {
						shown = time.Now()
					}
				}
				stays := src.ReadsAddress()
				end()
				if stalls > 0 || !stays {
					t.Errorf("%d stalls, %v; reads the address: %v", stalls, lost, stays)
				}
				all, most := r.requests()
				if most > folderRequests {
					t.Errorf("%d requests at a time", most)
				}
				if reads != 20 || thumbs == 0 {
					t.Errorf("%d other reads and %d thumbnails", reads, thumbs)
				}
				t.Logf("first picture after %v; %d requests; %d other reads, %d of %d thumbnails", shown.Sub(began), len(all), reads, thumbs, asked)
				longest := int64(0)
				for _, a := range all {
					longest = max(longest, a.mib)
				}
				if longest < 64 {
					t.Errorf("asked for %d MiB at most", longest)
				}
			})
		})
	}
}
