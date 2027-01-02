package stream

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// While somebody waits for a picture, a running film orders only what it needs
// soon, and goes on by itself afterwards.
func TestARunningFilmLetsAnotherTitleOpen(t *testing.T) {
	const article = 50 << 10 // five seconds of film
	for _, tc := range []struct {
		name  string
		setup func(e *Engine, film, other *source)
		held  bool
	}{
		{"nobody waits", func(*Engine, *source, *source) {}, false},
		{"another waits", func(_ *Engine, _, other *source) {
			other.waitsUntil.Store(time.Now().Add(letOpenAtMost).UnixNano())
		}, true},
		{"another has waited for long enough", func(_ *Engine, _, other *source) {
			other.waitsUntil.Store(time.Now().Add(-time.Second).UnixNano())
		}, false},
		{"it waits itself", func(_ *Engine, film, _ *source) {
			film.waitsUntil.Store(time.Now().Add(letOpenAtMost).UnixNano())
		}, false},
		{"the other is paused", func(_ *Engine, _, other *source) {
			other.waitsUntil.Store(time.Now().Add(letOpenAtMost).UnixNano())
			other.playPaused.Store(true)
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFakeFetcher()
				e := newTestEngine(t, f, &memSegmentCache{}, Options{})
				film := openSource(t, e, "film", post(t, f, article, postFile{name: "film.mkv", data: mkvBytes(9, 40*article)})).(*source)
				other := openSource(t, e, "other", post(t, f, article, postFile{name: "other.mkv", data: mkvBytes(5, 10*article)})).(*source)
				film.SetPlaybackDuration(200 * time.Second)
				tc.setup(e, film, other)
				c := &cursor{window: 6 * article, used: time.Now()}
				film.mu.Lock()
				film.cursors = append(film.cursors, c)
				film.mu.Unlock()
				film.kickReadAhead()
				synctest.Wait()
				frontier := func() int64 {
					film.mu.Lock()
					defer film.mu.Unlock()
					return c.frontier
				}
				if got := frontier(); (got < c.window) != tc.held || got < 3*article {
					t.Errorf("ordered %d of %d articles, held back: want %v", got/article, c.window/article, tc.held)
				}
				hold := film.playAheadFetchOpts(t.Context(), c, 1).hold
				if hold(2*article) || hold(4*article) != tc.held {
					t.Errorf("its reserve: 10 s ahead held %v, 20 s ahead held %v, want %v", hold(2*article), hold(4*article), tc.held)
				}
				time.Sleep(letOpenAtMost + letOpenCheck)
				synctest.Wait()
				if got := frontier(); got < c.window {
					t.Errorf("afterwards only %d of %d articles are ordered", got/article, c.window/article)
				}
			})
		})
	}
}

// Whoever has film in hand no longer waits, however little he may hold at all.
func TestAViewerWaitsUntilFilmIsInHand(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const rate = 100 << 10
		f := newFakeFetcher()
		e := newTestEngine(t, f, nil, Options{})
		s := openSource(t, e, "film", post(t, f, 50<<10, postFile{name: "film.mkv", data: mkvBytes(9, 200*rate)})).(*source)
		s.SetPlaybackDuration(200 * time.Second)
		ctx := core.WithUsenetPlaybackDemand(playbackContext(t, "viewer"), core.UsenetPlaybackDemand{
			EncoderSpeed: func() float64 { return 40 }, // more than fits in hand
			Report:       func(core.UsenetThroughputEvent) {},
		})
		read := func(at int64) {
			t.Helper()
			if _, err := s.ReadAtContext(ctx, make([]byte, rate), at); err != nil {
				t.Fatal(err)
			}
		}
		waits := func() bool { return s.waitsUntil.Load() > time.Now().UnixNano() }
		f.latency = time.Second
		read(0)
		if !waits() {
			t.Error("nobody waits right after Play")
		}
		for i := range int64(8) {
			time.Sleep(time.Second)
			read((i + 1) * rate)
		}
		if waits() {
			t.Error("still waits with film in hand")
		}
		read(120 * rate)
		if !waits() {
			t.Error("nobody waits after a jump")
		}
		time.Sleep(letOpenAtMost)
		if waits() {
			t.Error("the wait has no end")
		}
	})
}

// A title that is being opened has no reads of its player yet.
func TestAnOpeningTitleCountsAsWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeFetcher()
		e := newTestEngine(t, f, &memSegmentCache{}, Options{})
		rel, err := e.acquire(post(t, f, 50<<10, postFile{name: "other.mkv", data: mkvBytes(5, 500<<10)}))
		if err != nil {
			t.Fatal(err)
		}
		defer e.release(rel)
		var wg sync.WaitGroup
		for i, tc := range []struct {
			name string
			ctx  context.Context
			took time.Duration
			want bool
		}{
			{"opening", core.WithStartupArticle(t.Context()), 2 * time.Second, true},
			{"it does not come", core.WithStartupArticle(t.Context()), 2 * letOpenAtMost, false},
			{"filling the store", core.WithStartupArticle(core.WithUsenetCacheFill(t.Context())), 2 * time.Second, false},
			{"an ordinary read", t.Context(), 2 * time.Second, false},
		} {
			f.latency = tc.took
			wg.Go(func() {
				if _, err := e.segment(tc.ctx, rel, rel.files[0], i, core.PriorityLive, fetchOpts{cacheID: "other"}); err != nil {
					t.Error(tc.name, err)
				}
			})
			time.Sleep(tc.took - time.Second)
			if got := e.anotherWaits(nil); got != tc.want {
				t.Errorf("%s: somebody waits: %v, want %v", tc.name, got, tc.want)
			}
			wg.Wait()
			if e.anotherWaits(nil) || e.openings.Load() != 0 {
				t.Errorf("%s: still waiting afterwards", tc.name)
			}
		}
	})
}

// A title that goes through one slow copy after the other holds a running film
// back once and not for the whole search. The next Play counts anew.
func TestALongSearchHoldsAFilmBackOnlyOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const article = 50 << 10
		f := newFakeFetcher()
		e := newTestEngine(t, f, &memSegmentCache{}, Options{})
		film := openSource(t, e, "film", post(t, f, article, postFile{name: "film.mkv", data: mkvBytes(9, 40*article)})).(*source)
		film.SetPlaybackDuration(200 * time.Second)
		held := func(d time.Duration) (held time.Duration) {
			for ; d > 0; d -= letOpenCheck {
				if film.holdsBack(&cursor{}, 10*article) {
					held += letOpenCheck
				}
				time.Sleep(letOpenCheck)
			}
			return held
		}
		search := func() (all time.Duration) {
			for range 5 {
				done := e.noteOpening()
				all += held(12 * time.Second)
				done()
				all += held(time.Second)
			}
			return all
		}
		for i := range 2 {
			if got := search(); got < letOpenAtMost-time.Second || got > letOpenAtMost+time.Second {
				t.Errorf("search %d held the film back for %v, want about %v", i+1, got, letOpenAtMost)
			}
			time.Sleep(letOpenAtMost)
		}
	})
}
