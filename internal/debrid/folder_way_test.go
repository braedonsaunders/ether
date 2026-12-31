package debrid

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/webfolder"
)

var wayFilm = func() []byte {
	film := make([]byte, 4<<20)
	for i := range film {
		film[i] = byte(i % 251)
	}
	return film
}()

const (
	wayPiece = 100 << 10 // of a read
	never    = 24 * time.Hour
)

// wayRig is a play from an address, for a test in a synctest bubble.
type wayRig struct {
	*testing.T
	way       folderWay
	web       folderRead
	address   context.CancelFunc // ends its requests
	mountOpen time.Duration
	mountRead time.Duration
	mountFail error

	asked, opened, closed, finished, stayed atomic.Int64

	mu     sync.Mutex
	left   []error
	places []int64 // read from the folder's file
}

// wayFile is the folder's file.
type wayFile struct {
	core.MediaSource
	rig  *wayRig
	once sync.Once
}

func (f *wayFile) Close() error { f.once.Do(func() { f.rig.closed.Add(1) }); return nil }
func (f *wayFile) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	f.rig.mu.Lock()
	f.rig.places = append(f.rig.places, off)
	f.rig.mu.Unlock()
	select {
	case <-time.After(f.rig.mountRead):
	case <-ctx.Done():
		return 0, ctx.Err()
	}
	n := copy(p, wayFilm[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func newWayRig(t *testing.T) *wayRig {
	r := &wayRig{T: t}
	r.web = r.delivers(0)
	return r
}

func (r *wayRig) begin(valid context.Context) {
	web, end := context.WithCancel(r.Context())
	r.address, r.way.stop = end, end
	r.way.finish = sync.OnceValue(func() error { <-web.Done(); r.finished.Add(1); return nil })
	inner := r.web
	r.web = func(ctx context.Context, p []byte, off int64) (int, error) {
		r.asked.Add(1)
		ctx, stop := context.WithCancel(ctx)
		defer stop()
		defer context.AfterFunc(web, stop)()
		return inner(ctx, p, off)
	}
	r.way.begin(r.Context(), webfolder.File{
		Grant: webfolder.Grant{Until: valid},
		Size:  int64(len(wayFilm)),
		Open: func(ctx context.Context) (core.MediaSource, error) {
			r.opened.Add(1)
			time.Sleep(r.mountOpen)
			if r.mountFail != nil {
				return nil, r.mountFail
			}
			return &wayFile{rig: r}, nil
		},
		Left:   func(why error) { r.mu.Lock(); defer r.mu.Unlock(); r.left = append(r.left, why) },
		Stayed: func() { r.stayed.Add(1) },
	})
}

// delivers answers a read after a time.
func (r *wayRig) delivers(after time.Duration) folderRead {
	return func(ctx context.Context, p []byte, off int64) (int, error) {
		select {
		case <-time.After(after):
			return copy(p, wayFilm[off:]), nil
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
}

// steady sends n bytes at a time, and the read gets them when all are here. After
// the byte at stops nothing comes any more, and the read gets what it has.
func (r *wayRig) steady(n int, every time.Duration, stops int) folderRead {
	return func(ctx context.Context, p []byte, off int64) (int, error) {
		transfer := new(core.SourceTransfer)
		defer transfer.Watch(ctx)()
		for at := 0; at < len(p); at += n {
			wait := every
			if at >= stops {
				wait = never
			}
			select {
			case <-time.After(wait):
				transfer.Receive(n)
			case <-ctx.Done():
				return copy(p[:at], wayFilm[off:]), ctx.Err()
			}
		}
		return copy(p, wayFilm[off:]), nil
	}
}

// read reads a piece as the player does and returns how long that took.
func (r *wayRig) read(ctx context.Context, off int64) (time.Duration, error) {
	p, began := make([]byte, wayPiece), time.Now()
	n, err := r.way.read(ctx, p, off, true, r.web)
	if !bytes.Equal(p[:n], wayFilm[off:][:n]) || err == nil && n != len(p) {
		r.Errorf("read at %d: %d other bytes", off, n)
	}
	return time.Since(began), err
}

func shown(ctx context.Context, d time.Duration) context.Context {
	return core.WithAddressPatience(ctx, func() time.Duration { return d })
}

// A play leaves the address once, for good: when a read that the player waits for
// gets no new byte for the known time, or when the address fails. The folder's file
// is opened once and goes on at the first byte that is missing. Whatever the folder
// does then is as in a play without an address.
func TestFolderWayLeavesForGood(t *testing.T) {
	const at = 1 << 20
	broken := errors.New("connection reset")
	for _, tc := range []struct {
		name     string
		web      func(*wayRig) folderRead
		patience time.Duration // of a film that has shown a picture
		open     time.Duration
		read     time.Duration
		fail     error
		limit    time.Duration // of the player's read
		took     time.Duration
		left     bool
		from     int64 // where the folder's file is read, if it is
		err      error
	}{
		{name: "it answers", web: func(r *wayRig) folderRead { return r.delivers(400 * time.Millisecond) }, took: 400 * time.Millisecond},
		{name: "slow at the start", web: func(r *wayRig) folderRead { return r.delivers(2400 * time.Millisecond) }, took: 2400 * time.Millisecond},
		{name: "slow after a jump", web: func(r *wayRig) folderRead { return r.delivers(2900 * time.Millisecond) }, patience: 3 * time.Second, took: 2900 * time.Millisecond},
		{name: "slow but steady, 10 Mbit/s", web: func(r *wayRig) folderRead { return r.steady(12500, 10*time.Millisecond, wayPiece) }, took: 90 * time.Millisecond},
		{name: "a trickle", web: func(r *wayRig) folderRead { return r.steady(12500, time.Second, wayPiece) }, took: 9 * time.Second},

		{name: "stalls", web: func(r *wayRig) folderRead { return r.delivers(never) }, open: 100 * time.Millisecond, read: 50 * time.Millisecond, took: folderWait + 150*time.Millisecond, left: true, from: at, err: nil},
		{name: "stalls after a picture", web: func(r *wayRig) folderRead { return r.delivers(never) }, patience: 5 * time.Second, took: 5 * time.Second, left: true, from: at},
		{name: "stalls after a part", web: func(r *wayRig) folderRead { return r.steady(12500, time.Second, 50000) }, took: 4*time.Second + folderWait, left: true, from: at + 50000},
		{name: "fails", web: func(r *wayRig) folderRead {
			return func(context.Context, []byte, int64) (int, error) { return 0, broken }
		}, took: 0, left: true, from: at},
		{name: "fails after a part", web: func(r *wayRig) folderRead {
			return func(_ context.Context, p []byte, off int64) (int, error) { return copy(p[:777], wayFilm[off:]), broken }
		}, left: true, from: at + 777},

		{name: "the folder is slow too", web: func(r *wayRig) folderRead { return r.delivers(never) }, open: 20 * time.Second, read: time.Second, took: folderWait + 21*time.Second, left: true, from: at},
		{name: "the folder can't open", web: func(r *wayRig) folderRead { return r.delivers(never) }, open: time.Second, fail: io.ErrUnexpectedEOF, took: folderWait + time.Second, left: true, from: -1, err: core.ErrSourceUnavailable},
		{name: "the folder hangs", web: func(r *wayRig) folderRead { return r.delivers(never) }, open: time.Hour, limit: 9 * time.Second, took: 9 * time.Second, left: true, from: -1, err: context.DeadlineExceeded},
		{name: "a place in the folder hangs", web: func(r *wayRig) folderRead { return r.delivers(never) }, read: time.Hour, limit: 9 * time.Second, took: 9 * time.Second, left: true, from: at, err: context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newWayRig(t)
				r.web, r.mountOpen, r.mountRead, r.mountFail = tc.web(r), tc.open, tc.read, tc.fail
				r.begin(t.Context())
				ctx, done := shown(t.Context(), tc.patience), func() {}
				if tc.limit > 0 {
					ctx, done = context.WithTimeout(ctx, tc.limit)
				}
				defer done()
				took, err := r.read(ctx, at)
				if took != tc.took || !errors.Is(err, tc.err) {
					t.Errorf("after %v: %v, want %v: %v", took, err, tc.took, tc.err)
				}
				asked := r.asked.Load()
				time.Sleep(2 * time.Hour) // what hangs has returned
				if _, err := r.read(t.Context(), 2<<20); (err != nil) != (tc.fail != nil) {
					t.Errorf("the next read: %v", err)
				}
				want, times := []int64(nil), int64(0)
				if tc.left {
					times = 1
					if tc.from >= 0 {
						want = append(want, tc.from)
					}
					if tc.fail == nil {
						want = append(want, 2<<20)
					}
				}
				if !slices.Equal(r.places, want) || r.opened.Load() != times {
					t.Errorf("the folder's file was opened %d times and read at %v, want %v", r.opened.Load(), r.places, want)
				}
				if r.way.left.Load() != tc.left || int64(len(r.left)) != times || r.finished.Load() != times || tc.left && r.asked.Load() != asked {
					t.Errorf("left %v, told %v, the address ended %d times and was asked %d times after that", r.way.left.Load(), r.left, r.finished.Load(), r.asked.Load()-asked)
				}
				r.address()
				_ = r.way.close()
				_ = r.way.close()
				if tc.fail == nil && r.closed.Load() != times {
					t.Errorf("the folder's file was closed %d times", r.closed.Load())
				}
			})
		})
	}
}

// All reads go to the folder together, those that run and those that nobody waits for
// as well. Reads beside the play don't lead there by themselves.
func TestFolderWayTakesAllReadsAlong(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newWayRig(t)
		r.web, r.mountOpen = r.delivers(never), time.Second
		r.begin(t.Context())
		var wg sync.WaitGroup
		wg.Go(func() {
			if n, err := r.way.read(t.Context(), make([]byte, 100), 3<<20, false, r.web); n != 100 || err != nil || time.Since(time.Now()) > 0 {
				t.Errorf("beside the play: %d bytes, %v", n, err)
			}
		})
		time.Sleep(time.Minute)
		if r.way.left.Load() {
			t.Error("a read beside the play has left the address")
		}
		for i := range 3 {
			wg.Go(func() {
				if took, err := r.read(t.Context(), int64(i)<<20); err != nil || took != folderWait+time.Second {
					t.Errorf("read %d after %v: %v", i, took, err)
				}
			})
		}
		wg.Wait()
		if r.opened.Load() != 1 || len(r.left) != 1 {
			t.Errorf("opened %d times, told %v", r.opened.Load(), r.left)
		}
		_ = r.way.close()
	})
}

// The owner takes the address away: nothing asks it any more, and it isn't counted as
// a failure.
func TestFolderWayWithoutTheAddress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newWayRig(t)
		valid, end := context.WithCancel(t.Context())
		r.mountOpen = time.Second
		r.begin(valid)
		if _, err := r.read(t.Context(), 0); err != nil {
			t.Fatal(err)
		}
		end()
		if took, err := r.read(t.Context(), 1<<20); err != nil || took != time.Second || r.asked.Load() != 1 || r.opened.Load() != 1 || len(r.left) != 0 {
			t.Errorf("after %v: %v, asked %d times, opened %d times, told %v", took, err, r.asked.Load(), r.opened.Load(), r.left)
		}
		_ = r.way.close()
	})
}

func TestFolderWayEndsWithThePlay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newWayRig(t)
		r.begin(t.Context())
		r.way.end()
		r.address()
		if _, err := r.read(t.Context(), 0); err != nil && r.opened.Load() != 0 {
			t.Errorf("after the play: %v, opened %d times", err, r.opened.Load())
		}
	})
	synctest.Test(t, func(t *testing.T) { // the play ends while the folder opens
		r := newWayRig(t)
		r.web, r.mountOpen = r.delivers(never), time.Minute
		r.begin(t.Context())
		time.AfterFunc(5*time.Second, func() { _ = r.way.close() })
		if took, err := r.read(t.Context(), 0); !errors.Is(err, core.ErrSourceUnavailable) || took != 5*time.Second {
			t.Errorf("after %v: %v", took, err)
		}
		time.Sleep(time.Hour)
		if r.opened.Load() != 1 || r.closed.Load() != 1 || r.way.folder() != nil {
			t.Errorf("opened %d, closed %d", r.opened.Load(), r.closed.Load())
		}
	})
}

// Only the film's own end is one. A body that breaks off may look like it.
func TestFolderWayKnowsTheEndOfTheFilm(t *testing.T) {
	last := int64(len(wayFilm)) - 50<<10 // the read reaches beyond the end
	for _, tc := range []struct {
		name  string
		bytes int
		off   int64
		left  bool
	}{
		{"breaks off", 777, 1 << 20, true},
		{"breaks off near the end", 777, last, true},
		{"nothing", 0, last, true},
		{"the end", 50 << 10, last, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newWayRig(t)
				r.web = func(_ context.Context, p []byte, off int64) (int, error) {
					return copy(p[:tc.bytes], wayFilm[off:]), io.EOF
				}
				r.begin(t.Context())
				p := make([]byte, wayPiece)
				n, err := r.way.read(t.Context(), p, tc.off, true, r.web)
				if want := min(len(p), len(wayFilm)-int(tc.off)); n != want || !bytes.Equal(p[:n], wayFilm[tc.off:][:n]) || (err == nil) != (n == len(p)) || err != nil && !errors.Is(err, io.EOF) {
					t.Errorf("%d of %d bytes, %v", n, want, err)
				}
				if r.way.left.Load() != tc.left {
					t.Errorf("left the address: %v", !tc.left)
				}
				r.address()
				_ = r.way.close()
			})
		})
	}
}
