package stream

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// arrivingFetcher sends the reserve's copy of an article as reserve says and
// every other one within half a second.
type arrivingFetcher struct {
	*fakeFetcher
	reserve func(ctx context.Context, receive func(int)) error
	live    time.Duration // the player's own copy takes this long, if not half a second
	slow    core.Priority // the order that reserve is for, if not the reserve's

	mu    sync.Mutex
	asked []core.Priority
}

func (f *arrivingFetcher) BodyPart(ctx context.Context, id string, groups []string, prio core.Priority) ([]byte, core.ArticlePart, error) {
	f.mu.Lock()
	f.asked = append(f.asked, prio)
	f.mu.Unlock()
	send := func(ctx context.Context, receive func(int)) error {
		return receiveFor(ctx, receive, 500*time.Millisecond)
	}
	switch {
	case prio == cmp.Or(f.slow, core.PriorityPrefetch):
		send = f.reserve
	case prio == core.PriorityLive && f.live > 0:
		send = func(ctx context.Context, receive func(int)) error { return receiveFor(ctx, receive, f.live) }
	}
	if err := send(ctx, core.SourceProgressFrom(ctx).Received); err != nil {
		return nil, core.ArticlePart{}, err
	}
	return f.fakeFetcher.BodyPart(ctx, id, groups, prio)
}

// receiveFor receives a little every 100 ms for so long.
func receiveFor(ctx context.Context, receive func(int), d time.Duration) error {
	for ; d > 0; d -= 100 * time.Millisecond {
		if err := quietFor(ctx, 100*time.Millisecond); err != nil {
			return err
		}
		receive(1 << 10)
	}
	return nil
}

func quietFor(ctx context.Context, d time.Duration) error {
	select {
	case <-time.After(d):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// The near read-ahead takes over an article of the reserve that arrives before
// the player reads it. It orders its own when that one comes too late or not at
// all, and the player's own read waits for neither.
func TestNearReadAheadTakesOverWhatIsArriving(t *testing.T) {
	const (
		reserve = core.PriorityPrefetch
		near    = core.PriorityReadahead
		live    = core.PriorityLive
	)
	const ahead = 20 * time.Second // of the player, when the near read-ahead asks
	arrives := func(ctx context.Context, receive func(int)) error { return receiveFor(ctx, receive, 5*time.Second) }
	for _, tc := range []struct {
		name    string
		reserve func(context.Context, func(int)) error
		// The reserve, the near read-ahead that asks after a second, or the
		// player, who then reads after two, gives up at a time.
		reserveLeaves, nearLeaves time.Duration
		plays                     bool
		live                      time.Duration // the player's own order takes, if not half a second
		ahead                     time.Duration // of the player, if not the usual

		asked     []core.Priority
		nearBy    time.Duration // the near read-ahead has the article
		reserveBy time.Duration // the reserve's worker is free
		liveBy    time.Duration // the player has it
	}{
		{name: "arriving", reserve: arrives, asked: []core.Priority{reserve}, nearBy: 5 * time.Second, reserveBy: 5 * time.Second},
		{
			name: "waiting for a connection",
			reserve: func(ctx context.Context, receive func(int)) error {
				return errors.Join(quietFor(ctx, 10*time.Second), receiveFor(ctx, receive, time.Second))
			},
			asked: []core.Priority{reserve, near}, nearBy: 4500 * time.Millisecond, reserveBy: 11 * time.Second,
		},
		{
			name: "only just ordered",
			reserve: func(ctx context.Context, receive func(int)) error {
				return errors.Join(quietFor(ctx, 3*time.Second), receiveFor(ctx, receive, 2*time.Second))
			},
			asked: []core.Priority{reserve}, nearBy: 5 * time.Second, reserveBy: 5 * time.Second,
		},
		{
			name: "only just ordered, and the player reads it soon", ahead: 9 * time.Second,
			reserve: func(ctx context.Context, receive func(int)) error {
				return errors.Join(quietFor(ctx, 3*time.Second), receiveFor(ctx, receive, 2*time.Second))
			},
			asked: []core.Priority{reserve, near}, nearBy: 1500 * time.Millisecond, reserveBy: 5 * time.Second,
		},
		{
			name: "asked of the next provider after an answer without the article",
			reserve: func(ctx context.Context, receive func(int)) error {
				receive(40)
				return errors.Join(quietFor(ctx, 10*time.Second), receiveFor(ctx, receive, time.Second))
			},
			asked: []core.Priority{reserve, near}, nearBy: 4500 * time.Millisecond, reserveBy: 11 * time.Second,
		},
		{
			name: "standing still",
			reserve: func(ctx context.Context, receive func(int)) error {
				return errors.Join(receiveFor(ctx, receive, 1500*time.Millisecond), quietFor(ctx, time.Minute))
			},
			asked: []core.Priority{reserve, near}, nearBy: 4 * time.Second, reserveBy: 62 * time.Second,
		},
		{
			name: "arriving too late for the player", ahead: 2 * time.Second,
			reserve: func(ctx context.Context, receive func(int)) error { return receiveFor(ctx, receive, 5*time.Second) },
			asked:   []core.Priority{reserve, near}, nearBy: 1500 * time.Millisecond, reserveBy: 5 * time.Second,
		},
		{
			name: "coming slower and slower", ahead: 8 * time.Second,
			reserve: func(ctx context.Context, receive func(int)) error {
				if err := receiveFor(ctx, receive, 1500*time.Millisecond); err != nil {
					return err
				}
				for range 20 {
					if err := quietFor(ctx, 2*time.Second); err != nil {
						return err
					}
					receive(1 << 10)
				}
				return nil
			},
			asked: []core.Priority{reserve, near}, nearBy: 6 * time.Second, reserveBy: 42 * time.Second,
		},
		{
			name: "read by a player of unknown pace", ahead: -1, reserve: arrives,
			asked: []core.Priority{reserve, near}, nearBy: 1500 * time.Millisecond, reserveBy: 5 * time.Second,
		},
		{
			name:    "sent a second time after most of the first",
			reserve: func(ctx context.Context, receive func(int)) error { return receiveFor(ctx, receive, 9*time.Second) },
			asked:   []core.Priority{reserve, near}, nearBy: 6500 * time.Millisecond, reserveBy: 9 * time.Second,
		},
		{
			name: "one the reserve can't have",
			reserve: func(ctx context.Context, receive func(int)) error {
				return errors.Join(receiveFor(ctx, receive, 3*time.Second), core.ErrUnmeteredArticleUnavailable)
			},
			asked: []core.Priority{reserve, near}, nearBy: 3500 * time.Millisecond, reserveBy: 3 * time.Second,
		},
		{
			name: "the reserve is stopped", reserve: arrives, reserveLeaves: 2 * time.Second,
			asked: []core.Priority{reserve}, nearBy: 5 * time.Second, reserveBy: 2 * time.Second,
		},
		{
			name: "the near read-ahead is stopped", reserve: arrives, nearLeaves: 2 * time.Second,
			asked: []core.Priority{reserve}, reserveBy: 5 * time.Second,
		},
		{
			name: "the player reads it", reserve: arrives, plays: true,
			asked: []core.Priority{reserve, live}, nearBy: 5 * time.Second, reserveBy: 5 * time.Second,
			liveBy: 2*time.Second + liveHedgeDelay + 500*time.Millisecond,
		},
		{
			name: "the player's own order creeps", reserve: arrives, plays: true, live: time.Minute,
			asked: []core.Priority{reserve, live}, nearBy: 5 * time.Second, reserveBy: 5 * time.Second, liveBy: 5 * time.Second,
		},
		{
			name: "the player's own order creeps and the reserve is stopped", reserve: arrives, reserveLeaves: 3 * time.Second, plays: true, live: time.Minute,
			asked: []core.Priority{reserve, live}, nearBy: 5 * time.Second, reserveBy: 3 * time.Second, liveBy: 5 * time.Second,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := &arrivingFetcher{fakeFetcher: newFakeFetcher(), reserve: tc.reserve, live: tc.live}
				want := mkvBytes(9, 50<<10)
				doc := post(t, f.fakeFetcher, 50<<10, postFile{name: "film.mkv", data: want})
				disk := &memSegmentCache{}
				e := newTestEngine(t, f, disk, Options{Retries: -1})
				rel, err := e.acquire(doc)
				if err != nil {
					t.Fatal(err)
				}
				defer e.release(rel)
				rel.files[0].learn(0, 0, int64(len(want)), int64(len(want)), 1)
				start := time.Now()
				ask := func(at, leaves time.Duration, prio core.Priority, fo fetchOpts) (took func() (time.Duration, error)) {
					ctx, cancel := context.WithCancel(t.Context())
					var after time.Duration
					var err error
					done := make(chan struct{})
					go func() {
						defer close(done)
						defer cancel()
						time.Sleep(at)
						var seg *segData
						seg, err = e.segment(ctx, rel, rel.files[0], 0, prio, fo)
						after = time.Since(start)
						if err == nil && !bytes.Equal(seg.data, want) {
							err = errors.New("another article")
						}
					}()
					if leaves > 0 {
						time.AfterFunc(leaves, cancel)
					}
					return func() (time.Duration, error) { <-done; return after, err }
				}
				reserveDone := ask(0, tc.reserveLeaves, reserve, fetchOpts{cacheID: "film", noHot: true, drain: true})
				read := start.Add(time.Second + ahead)
				if tc.ahead != 0 {
					read = start.Add(time.Second + max(tc.ahead, 0))
				}
				nearDone := ask(time.Second, tc.nearLeaves, near, fetchOpts{cacheID: "film", near: func() time.Duration { return time.Until(read) }})
				if tc.plays {
					viewers := []func() (time.Duration, error){
						ask(2*time.Second, 0, live, fetchOpts{cacheID: "film"}),
						ask(2500*time.Millisecond, 0, live, fetchOpts{cacheID: "film"}),
					}
					for _, liveDone := range viewers {
						if took, err := liveDone(); err != nil || took > tc.liveBy {
							t.Errorf("the player: %v after %v, want it by %v", err, took, tc.liveBy)
						}
					}
				}
				took, err := nearDone()
				if tc.nearLeaves > 0 {
					if !errors.Is(err, context.Canceled) || took > tc.nearLeaves {
						t.Errorf("the near read-ahead: %v after %v", err, took)
					}
				} else if err != nil || took > tc.nearBy {
					t.Errorf("the near read-ahead: %v after %v, want it by %v", err, took, tc.nearBy)
				} else if !e.hot.has(segKey{rel.digest, rel.files[0].cacheSlot(0)}) {
					t.Error("the article isn't in memory for the player")
				}
				if took, _ := reserveDone(); took > tc.reserveBy {
					t.Errorf("the reserve's worker was held for %v, want %v", took, tc.reserveBy)
				}
				synctest.Wait()
				if _, kept := disk.Get("film", rel.files[0].cacheSlot(0)); !kept && tc.nearLeaves == 0 {
					t.Error("the article isn't on disk")
				}
				f.mu.Lock()
				defer f.mu.Unlock()
				if !slices.Equal(f.asked, tc.asked) {
					t.Errorf("asked %v, want %v", f.asked, tc.asked)
				}
			})
		})
	}
}

// The player's own read orders an article after the hedge delay, but not again
// one that is about to arrive, and only while the film has been playing at this
// place for a while.
func TestPlayersReadWaitsForWhatIsAboutToArrive(t *testing.T) {
	const near, live = core.PriorityReadahead, core.PriorityLive
	arrives := func(ctx context.Context, receive func(int)) error { return receiveFor(ctx, receive, 5*time.Second) }
	for _, tc := range []struct {
		name    string
		near    func(context.Context, func(int)) error
		at      time.Duration // the player reads
		playing bool
		asked   []core.Priority
		by      time.Duration
	}{
		{"about to arrive", arrives, 4200 * time.Millisecond, true, []core.Priority{near}, 5 * time.Second},
		{"at the start or after a jump", arrives, 4200 * time.Millisecond, false, []core.Priority{near, live}, 4200*time.Millisecond + liveHedgeDelay + 500*time.Millisecond},
		{"arriving later", arrives, time.Second, true, []core.Priority{near, live}, time.Second + liveHedgeDelay + 500*time.Millisecond},
		{
			"waiting for a connection",
			func(ctx context.Context, receive func(int)) error {
				return errors.Join(quietFor(ctx, 10*time.Second), receiveFor(ctx, receive, time.Second))
			},
			time.Second, true, []core.Priority{near, live}, time.Second + liveHedgeDelay + 500*time.Millisecond,
		},
		{
			"standing still just before its end",
			func(ctx context.Context, receive func(int)) error {
				return errors.Join(receiveFor(ctx, receive, 4400*time.Millisecond), quietFor(ctx, time.Minute))
			},
			4200 * time.Millisecond, true, []core.Priority{near, live}, 4200*time.Millisecond + liveHedgeDelay + arrivingStall + 2*arrivingCheck + 500*time.Millisecond,
		},
		{
			"failing just before its end",
			func(ctx context.Context, receive func(int)) error {
				return errors.Join(receiveFor(ctx, receive, 4600*time.Millisecond), core.ErrArticleMissing)
			},
			4200 * time.Millisecond, true, []core.Priority{near, live}, 5200 * time.Millisecond,
		},
		{
			"trickling just before its end",
			func(ctx context.Context, receive func(int)) error {
				err := receiveFor(ctx, receive, 4600*time.Millisecond)
				for range 120 {
					err = errors.Join(err, quietFor(ctx, 500*time.Millisecond))
					receive(1)
				}
				return err
			},
			4200 * time.Millisecond, true, []core.Priority{near, live}, 4200*time.Millisecond + liveHedgeDelay + arrivingEnd + 500*time.Millisecond,
		},
		{
			"sent a second time after most of the first",
			func(ctx context.Context, receive func(int)) error { return receiveFor(ctx, receive, 9*time.Second) },
			4200 * time.Millisecond, true, []core.Priority{near, live}, 4200*time.Millisecond + liveHedgeDelay + arrivingEnd + 500*time.Millisecond,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := &arrivingFetcher{fakeFetcher: newFakeFetcher(), reserve: tc.near, slow: near}
				want := mkvBytes(9, 50<<10)
				doc := post(t, f.fakeFetcher, 50<<10, postFile{name: "film.mkv", data: want})
				e := newTestEngine(t, f, &memSegmentCache{}, Options{Retries: -1})
				rel, err := e.acquire(doc)
				if err != nil {
					t.Fatal(err)
				}
				defer e.release(rel)
				pf := rel.files[0]
				pf.learn(0, 0, int64(len(want)), int64(len(want)), 1)
				start := time.Now()
				done := make(chan struct{})
				go func() {
					defer close(done)
					_, _ = e.segment(t.Context(), rel, pf, 0, near, fetchOpts{cacheID: "film"})
				}()
				time.Sleep(tc.at)
				seg, err := e.segment(t.Context(), rel, pf, 0, live, fetchOpts{cacheID: "film", playing: tc.playing})
				if took := time.Since(start); err != nil || !bytes.Equal(seg.data, want) || took > tc.by {
					t.Errorf("the player: %v after %v, want it by %v", err, took, tc.by)
				}
				<-done
				f.mu.Lock()
				defer f.mu.Unlock()
				if !slices.Equal(f.asked, tc.asked) {
					t.Errorf("asked %v, want %v", f.asked, tc.asked)
				}
			})
		})
	}
}

// Playing at a place begins once enough of it was read in order, anew after a
// jump, and also when the viewer comes back to where they were.
func TestPlayingAtAPlace(t *testing.T) {
	const part = 64 << 10
	f := newFakeFetcher()
	doc := post(t, f, part, postFile{name: "film.mkv", data: mkvBytes(7, 512*part)})
	src := openSource(t, newTestEngine(t, f, &memSegmentCache{}, Options{ReadAheadMin: 4 * part, ReadAheadMax: 4 * part}), "film", doc).(*source)
	ctx := playbackContext(t, "viewer")
	read := func(from, parts int) *cursor {
		t.Helper()
		buf := make([]byte, part)
		for i := range parts {
			if _, err := src.ReadAtContext(ctx, buf, int64(from+i)*part); err != nil {
				t.Fatal(err)
			}
		}
		src.mu.Lock()
		defer src.mu.Unlock()
		// By the place, not by the time: a coarse clock gives two reads the same one.
		at := slices.IndexFunc(src.cursors, func(c *cursor) bool { return c.next == int64(from+parts)*part })
		if at < 0 {
			t.Fatalf("no reader ends at article %d", from+parts)
		}
		return src.cursors[at]
	}
	expect := func(when string, c *cursor, want bool) {
		t.Helper()
		if got := src.playsAt(c); got != want {
			t.Errorf("%s: playing %v, want %v", when, got, want)
		}
	}
	expect("the pace isn't known", read(0, 3), false)
	src.SetPlaybackRate(2 * part) // 15 s are 30 articles
	expect("the start", read(3, 5), false)
	expect("half a minute on", read(8, 60), true)
	expect("a short jump forward", read(70, 5), false)
	before := read(75, 300)
	expect("a while later", before, true)
	expect("a jump back", read(8, 5), false)
	after := read(13, 60)
	expect("half a minute on from there", after, true)
	src.mu.Lock()
	before.used = after.used // Both places were read in one clock tick.
	src.mu.Unlock()
	expect("back at the place before", read(375, 5), false)
}
