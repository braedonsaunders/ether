package playback

import (
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/stream"
)

type playheadSource struct {
	bufferedSource
	kept func(playID string, from int64) (int64, bool)
}

func (p playheadSource) BufferedFrom(playID string, from int64) (int64, bool) {
	return p.kept(playID, from)
}

// The first half of the file is the first quarter of the film.
func TestAddBufferedMeasuresFromThePlayhead(t *testing.T) {
	index := []core.KeyframePoint{{Offset: 500, Time: 25 * time.Second}}
	at := int64(20_000)
	kept := func(n int64, ok bool) func(string, int64) (int64, bool) {
		return func(playID string, from int64) (int64, bool) {
			if playID != "play" || from != 400 {
				t.Errorf("asked for %q from %d", playID, from)
			}
			return n, ok
		}
	}
	for _, tc := range []struct {
		name     string
		kept     func(string, int64) (int64, bool)
		index    []core.KeyframePoint
		position *int64
		bytes    int64
		until    time.Duration
		measured bool
	}{
		{"kept past the change of rate", kept(200, true), index, &at, 200, 40 * time.Second, true},
		{"nothing kept", kept(0, true), index, &at, 0, 0, true},
		{"the source cannot tell", kept(0, false), index, &at, 100, 30 * time.Second, false},
		{"no index", kept(200, true), nil, &at, 100, 30 * time.Second, false},
		{"no playhead", kept(200, true), index, nil, 100, 10 * time.Second, false},
	} {
		ps := &core.PlaySession{
			ID: "play", Source: playheadSource{bufferedSource{bytes: 100}, tc.kept}, ViewOffset: tc.position,
			Info: core.MediaInfo{Size: 1000, Duration: 100 * time.Second, Keyframes: tc.index},
		}
		if got := new(Manager).addBuffered(ps); got != tc.measured || ps.BufferedBytes != tc.bytes || ps.BufferedUntil != tc.until {
			t.Errorf("%s: %d bytes until %v, measured %v", tc.name, ps.BufferedBytes, ps.BufferedUntil, got)
		}
	}
}

// The points around a position give what the whole index gives.
func TestIndexedPositionMatchesTheTimeMap(t *testing.T) {
	info := core.MediaInfo{Size: 1000, Duration: 100 * time.Second, Keyframes: []core.KeyframePoint{
		{}, {Offset: 40, Time: 10 * time.Second}, {Offset: 500, Time: 25 * time.Second}, {Offset: 900, Time: 80 * time.Second},
	}}
	whole := TimeMap{Size: info.Size, Duration: info.Duration, Points: indexPointsOf(info.Keyframes)}
	for at := time.Duration(0); at <= info.Duration; at += 500 * time.Millisecond {
		if off, ok := indexedOffset(info, at); !ok || off != whole.OffsetAt(at) {
			t.Errorf("%v is at %d, %v; want %d", at, off, ok, whole.OffsetAt(at))
		}
	}
	for off := int64(0); off <= info.Size; off += 5 {
		if at := indexedTime(info, off); at != whole.TimeAt(off) {
			t.Errorf("%d is at %v, want %v", off, at, whole.TimeAt(off))
		}
	}
}

func (c *prefixCache) IndexTells() bool { return true }

func (c *prefixCache) IndexedSegmentSize(_ string, i int) (int64, bool) {
	b, ok := c.Get("", i)
	return int64(len(b)), ok
}

// Two sessions play one Usenet source. The session list shows each what is
// ready ahead of its own playhead, also after the cache dropped some of it.
func TestSessionsShowWhatEachViewerHasReady(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const size, part = 32 << 20, reservePart // 256 articles of 4 s
		const duration = 1024 * time.Second
		f := &reservePosting{name: "movie.mkv", data: decoyMKV(duration, size), calls: map[string]int{}}
		cache := &prefixCache{fakeCache: newFakeCache(), limit: -1}
		e := stream.New(f, cache, stream.Options{PlaybackReadAhead: 80 * time.Second, ReadAheadMin: part, ReadAheadMax: part}, nil)
		defer e.Close()
		src, err := e.Open(t.Context(), "movie", f.nzb())
		if err != nil {
			t.Fatal(err)
		}
		defer src.Close()
		src.(core.PlaybackDurationSetter).SetPlaybackDuration(duration)
		m := &Manager{now: time.Now, log: slog.New(slog.DiscardHandler), deps: Deps{Cache: cache, Engine: e}, sessions: map[string]*session{}}
		info := core.MediaInfo{Size: size, Duration: duration, Keyframes: []core.KeyframePoint{{Offset: size / 2, Time: duration / 2}}}
		watch := func(id string, at time.Duration) {
			s := newSession(id, identity{key: movieKey, clientID: id}, owner, defaultCaps(id), &core.Title{}, "", time.Now())
			t.Cleanup(s.stopCancel)
			s.cur = &generation{
				ctx: t.Context(), sess: s, src: src, tmap: TimeMap{Size: size, Duration: duration}, info: info,
				res: &core.Resolution{Release: core.Release{ID: "movie", Protocol: core.ProtocolUsenet}},
			}
			s.decision, s.viewerState, s.viewerAt, s.viewerPosition = core.DecisionDirectPlay, "playing", time.Now(), at
			m.sessions[id] = s
			ctx := core.WithPlaybackRead(m.withUsenetRead(t.Context(), s.cur), core.PlaybackRead{PlayID: id})
			// The player holds 40 s.
			for i := range int64(10) {
				off := int64(at/(4*time.Second))*part + i*part
				if _, err := src.(core.ContextReaderAt).ReadAtContext(ctx, make([]byte, part), off); err != nil {
					t.Fatal(err)
				}
			}
			synctest.Wait()
		}
		ahead := func() map[string]time.Duration {
			m.Sessions() // has the sources look
			synctest.Wait()
			got := map[string]time.Duration{}
			for _, ps := range m.Sessions() {
				got[ps.ID] = max(0, ps.BufferedUntil-time.Duration(*ps.ViewOffset)*time.Millisecond)
			}
			return got
		}
		watch("a", 100*time.Second)
		time.Sleep(time.Second)
		watch("b", 600*time.Second)
		requests := len(f.calls)
		first := ahead()
		for i := 35; i < 150; i++ {
			cache.parts.Delete(i) // from 140 s to 600 s
		}
		time.Sleep(3 * time.Second)
		then := ahead()
		t.Log(first, then)
		if first["a"] < 80*time.Second || first["b"] < 80*time.Second {
			t.Errorf("ready ahead: %v", first)
		}
		if then["a"] != 40*time.Second || then["b"] != first["b"] {
			t.Errorf("after the first viewer lost articles: %v, before %v", then, first)
		}
		if len(f.calls) != requests {
			t.Error("the list caused requests")
		}
	})
}
