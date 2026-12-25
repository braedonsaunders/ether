package playback

import (
	"context"
	"runtime"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/core"
)

type usageCache struct {
	*fakeCache
	limit int64
}

func (c *usageCache) PlaybackUsageLimit() int64 { return c.limit }

func newWatchedRig(t *testing.T, limit int64, minutes int) *harness {
	return newReserveRig(t, func(h *harness, _ *Options) {
		h.testCache = &usageCache{h.cache, limit}
		h.cfg.Cache.PlaybackReadAheadMinutes = &minutes
	})
}

const (
	bigCache    = int64(100 << 30)
	reserveSpan = time.Duration(maxReserve) * time.Second / mbps64 // one reserve in time
)

// watch plays n reports from at on. Every request stays within the ordinary
// reserve or the smaller of the time watched and most, and the stored stretch
// follows that within a reserve, a report and the two reports it takes to
// confirm the picture.
func (v *reserveViewer) watch(at, watched, most time.Duration, n int) (time.Duration, time.Duration) {
	v.t.Helper()
	for range n {
		calls := v.say(at, "playing")
		bound := min(watched, most)
		for _, c := range calls {
			end := offsetOf(at) + max(maxReserve, offsetOf(bound))
			if c.Offset+c.Length > min(end, 7200*mbps64) || c.Length > maxReserve {
				v.t.Fatalf("at %v with %v watched: request of %d MiB to %v ahead, want at most %v", at, watched, c.Length/mib,
					time.Duration((c.Offset+c.Length-offsetOf(at))/mbps64)*time.Second, max(bound, reserveSpan))
			}
		}
		if got, least := v.ahead(at), min(bound-reserveSpan-3*reserveTick, 2*time.Hour-at-reserveSpan); got < least {
			v.t.Fatalf("at %v with %v watched: %v stored ahead, want at least %v", at, watched, got, least)
		}
		at, watched = at+reserveTick, watched+reserveTick
	}
	return at, watched
}

// ordinary fails when a report asks for more than the ordinary reserve, or
// when that one did not come.
func (v *reserveViewer) ordinary(at time.Duration, n int) time.Duration {
	v.t.Helper()
	for range n {
		from := max(offsetOf(at), v.s.current().warmReads.Offset())
		for _, c := range v.say(at, "playing") {
			if c.Offset+c.Length > from+maxReserve {
				v.t.Fatalf("at %v: request to %d MiB ahead, want the ordinary reserve", at, (c.Offset+c.Length-from)/mib)
			}
		}
		client := time.Duration(float64(from) / mbps64 * float64(time.Second))
		if got := v.ahead(client); got < 10*time.Second {
			v.t.Fatalf("at %v: only %v stored ahead of the client", at, got)
		}
		at += reserveTick
	}
	return at
}

// Direct play stores further ahead the longer somebody watched since the
// start or the last seek, one ordinary reserve at a time.
func TestReserveGrowsWithTheTimeWatched(t *testing.T) {
	const five = 5 * time.Minute
	start := func(t *testing.T) *reserveViewer {
		return newReserveViewer(newWatchedRig(t, bigCache, 5), "tv")
	}
	t.Run("start to the end of the film", func(t *testing.T) {
		v := start(t)
		at, _ := v.watch(0, 0, five, 719)
		if left := 2*time.Hour - at; v.ahead(at) < left {
			t.Fatalf("%v of the last %v are stored", v.ahead(at), left)
		}
	})
	t.Run("resume in the middle", func(t *testing.T) {
		v := start(t)
		v.open(time.Hour)
		v.watch(time.Hour, 0, five, 60)
	})
	t.Run("seek forward and back", func(t *testing.T) {
		v := start(t)
		at, _ := v.watch(time.Hour, 0, five, 60)
		v.open(at + 30*time.Minute)
		v.watch(at+30*time.Minute, 0, five, 60)
		v.open(10 * time.Minute)
		v.watch(10*time.Minute, 0, five, 60)
	})
	t.Run("a pause earns nothing", func(t *testing.T) {
		v := start(t)
		at, watched := v.watch(0, 0, five, 8)
		for range 30 {
			if calls := v.say(at, "paused"); len(calls) != 0 {
				t.Fatalf("requests during the pause: %v", calls)
			}
		}
		// What is stored is walked once more, a reserve at each report.
		v.say(at, "playing")
		v.watch(at, watched, five, 40)
	})
	t.Run("a seek during a silent pause", func(t *testing.T) {
		v := start(t)
		at, _ := v.watch(0, 0, five, 60)
		v.say(at, "paused")
		v.clock.Advance(20 * time.Minute)
		v.open(at + 15*time.Minute)
		v.watch(at+15*time.Minute, 0, five, 40)
	})
	t.Run("a seek shorter than the pause", func(t *testing.T) {
		v := start(t)
		at, _ := v.watch(0, 0, five, 60)
		v.say(at, "paused")
		v.clock.Advance(90 * time.Second)
		v.open(at + 80*time.Second)
		v.watch(at+80*time.Second, 0, five, 40)
	})
	t.Run("a long silence", func(t *testing.T) {
		v := start(t)
		at, _ := v.watch(0, 0, five, 60)
		v.clock.Advance(20 * time.Minute)
		v.open(at + 20*time.Minute)
		v.watch(at+20*time.Minute, 0, five, 40)
	})
	t.Run("a long silent pause", func(t *testing.T) {
		v := start(t)
		at, _ := v.watch(0, 0, five, 60)
		v.say(at, "paused")
		v.clock.Advance(20 * time.Minute)
		// What is stored is still there, but nothing is added to it.
		stored := at + v.ahead(at)
		for watched := time.Duration(0); at < stored-reserveTick; watched += reserveTick {
			for _, c := range v.say(at, "playing") {
				if end := c.Offset + c.Length; end > max(offsetOf(stored), offsetOf(at)+max(maxReserve, offsetOf(watched))) {
					t.Fatalf("at %v, %v after the pause: request to %d MiB ahead", at, watched, (end-offsetOf(at))/mib)
				}
			}
			at += reserveTick
		}
	})
	t.Run("a new play in the same session", func(t *testing.T) {
		v := start(t)
		at, _ := v.watch(0, 0, five, 30)
		v.say(at, "stopped")
		if ps := prepareDirect(v.harness, "tv"); ps.ID != v.s.id {
			t.Fatalf("the new play got session %s, want %s", ps.ID, v.s.id)
		}
		v.src.set(func(s *blockSource) { clear(s.stored) })
		v.watch(at, 0, five, 40)
	})
	t.Run("a stall is no seek", func(t *testing.T) {
		v := start(t)
		at, watched := v.watch(0, 0, five, 15)
		v.clock.Advance(20 * time.Second) // 30 s pass, the picture moves by 15
		v.watch(at+5*time.Second, watched+5*time.Second, five, 20)
	})
	t.Run("one minute configured", func(t *testing.T) {
		newReserveViewer(newWatchedRig(t, bigCache, 1), "tv").watch(0, 0, time.Minute, 90)
	})
	t.Run("no limit on the cache", func(t *testing.T) {
		newReserveViewer(newWatchedRig(t, -1, 5), "tv").watch(0, 0, five, 60)
	})
	t.Run("a tenth of a small cache", func(t *testing.T) {
		const limit = int64(8 << 30)
		newReserveViewer(newWatchedRig(t, limit, 5), "tv").watch(0, 0, time.Duration(limit/10)*time.Second/mbps64, 90)
	})
	t.Run("a look further on", func(t *testing.T) {
		v := start(t)
		at, _ := v.watch(0, 0, five, 60)
		v.src.set(func(s *blockSource) { s.during = func() { v.open(time.Hour + at) } })
		for looked := false; !looked; at += reserveTick {
			v.say(at, "playing")
			v.src.set(func(s *blockSource) { looked = s.during == nil })
		}
		v.play(time.Hour+at, 2)
		v.open(at)
		for range 60 {
			v.say(at, "playing")
			if got := v.ahead(at); got < 10*time.Second {
				t.Fatalf("at %v only %v are stored ahead", at, got)
			}
			at += reserveTick
		}
	})
}

// fastReserveViewer plays 100 Mbit/s. One reserve is then shorter than the 30
// seconds before the stored end at which the ordinary one is due.
func newFastReserveViewer(t *testing.T) *reserveViewer {
	h := newHarness(t, []*fakeRelease{mkv("A", mbps100*7200, 2*time.Hour)}, []string{"A"}, func(h *harness, _ *Options) {
		h.testEngine = &blockEngine{h.engine}
		h.testCache = &usageCache{h.cache, bigCache}
		h.resolver.candidates[0].Protocol = core.ProtocolTorrent
	})
	return newReserveViewer(h, "tv")
}

const mbps100 = 12_500_000

func (v *reserveViewer) until() time.Duration {
	v.s.reserve.mu.Lock()
	defer v.s.reserve.mu.Unlock()
	return v.s.reserve.until
}

// At a high bitrate the ordinary reserve must not take every turn. When it is
// the only one again, it must not forget what is stored.
func TestReserveKeepsWhatIsStored(t *testing.T) {
	short := func(t *testing.T) *reserveViewer { return newReserveViewer(newWatchedRig(t, bigCache, 1), "tv") }
	for _, tc := range []struct {
		name  string
		start func(*testing.T) *reserveViewer
		least time.Duration // stored after ten minutes
		stop  func(v *reserveViewer)
	}{
		{"a reserve cut for a slow source", short, 35 * time.Second, func(v *reserveViewer) { v.src.set(func(s *blockSource) { s.rate = 3_000_000 }) }},
		{"a failure", newFastReserveViewer, 4 * time.Minute, func(v *reserveViewer) {
			v.src.set(func(s *blockSource) { s.errs = []error{core.ErrNotAvailable, core.ErrNotAvailable} })
		}},
		{"a second viewer", newFastReserveViewer, 4 * time.Minute, func(v *reserveViewer) {
			other := newReserveViewer(v.harness, "other")
			other.say(0, "playing")
			v.clock.Advance(-reserveTick)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := tc.start(t)
			at := v.play(0, 60)
			until := v.until()
			if until-at < tc.least {
				t.Fatalf("%v stored ahead after ten minutes", until-at)
			}
			tc.stop(v)
			v.src.set(func(s *blockSource) { s.again = 0 })
			requests := 0
			for end := until + time.Minute; at < end; at += reserveTick {
				requests += len(v.say(at, "playing"))
				if got := v.until(); got < until || got < at+10*time.Second {
					t.Fatalf("at %v the reserve reaches %v, before %v", at, got, until)
				}
				until = v.until()
			}
			v.src.set(func(s *blockSource) {
				// The first block of a request can be the last of the one before.
				if s.again > requests {
					t.Errorf("%d requests met %d stored blocks", requests, s.again)
				}
			})
		})
	}
}

// Near the end a reserve is smaller than a whole one. What is stored to the
// end is not requested again.
func TestReserveAtTheEndOfTheFilm(t *testing.T) {
	v := newReserveViewer(newWatchedRig(t, bigCache, 5), "tv")
	at := 100 * time.Minute
	v.open(at)
	requests := 0
	for ; at < 2*time.Hour; at += reserveTick {
		requests += len(v.say(at, "playing"))
	}
	v.src.set(func(s *blockSource) {
		if s.again > requests {
			t.Errorf("%d requests met %d stored blocks", requests, s.again)
		}
	})
}

// An early reserve is far ahead. While it runs, a client that needs bytes
// beyond the stored part gets the ordinary reserve at once.
func TestReserveNeededWhileAnEarlyOneRuns(t *testing.T) {
	const five = 5 * time.Minute
	for _, tc := range []struct {
		name   string
		beyond time.Duration // of the client, from the stored end
		open   bool          // with a new Range
		report bool          // with a new position
		needed bool
	}{
		{"a Range beyond it", 10 * time.Second, true, false, true},
		{"a seek beyond it", 10 * time.Second, true, true, true},
		{"a position beyond it", 10 * time.Second, false, true, true},
		{"a Range in the stored part", -10 * time.Second, true, false, false},
		{"a seek in the stored part", -10 * time.Second, true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := newReserveViewer(newWatchedRig(t, bigCache, 5), "tv")
			at, _ := v.watch(0, 0, five, 12)
			var place time.Duration
			v.src.set(func(s *blockSource) {
				s.during = func() {
					place = v.until() + tc.beyond
					if tc.open {
						v.open(place)
					}
					if tc.report {
						at = place
					}
					v.m.PlaybackProgress(owner.ID, v.client, movieKey, at, "playing")
				}
			})
			var calls []prefetchCall
			for place == 0 {
				calls = v.say(at, "playing")
				at += reserveTick
			}
			if needed := len(calls) == 2; needed != tc.needed || len(calls) > 2 {
				t.Fatalf("requests %v, want a second one: %v", calls, tc.needed)
			}
			if tc.needed && (calls[1].Offset != offsetOf(place) || calls[1].Length != maxReserve) {
				t.Fatalf("second request %v, want an ordinary one from %d", calls[1], offsetOf(place))
			}
			if got := v.ahead(place); got < min(-tc.beyond, reserveSpan) || tc.needed && got < reserveSpan-2*time.Second {
				t.Fatalf("%v stored ahead of the client", got)
			}
		})
	}
}

// A Range exactly at the stored end needs a reserve. It gets one, and a second
// report does not send it again.
func TestReserveAtTheStoredEnd(t *testing.T) {
	v := newReserveViewer(newWatchedRig(t, bigCache, 5), "tv")
	at, _ := v.watch(0, 0, 5*time.Minute, 5)
	v.s.reserve.mu.Lock()
	next := v.s.reserve.next
	v.s.reserve.mu.Unlock()
	v.s.current().warmReads.Observe(next)
	v.src.set(func(s *blockSource) { s.during = func() { v.report(at, "playing") } })
	calls := v.say(at, "playing")
	if len(calls) != 1 || calls[0].Offset != next || calls[0].Length != maxReserve {
		t.Fatalf("requests %v, want one of %d from %d", calls, maxReserve, next)
	}
}

// A Range past the stored part has nothing ahead of it, however much is
// stored at the reported position.
func TestReserveAtARangePastALongLead(t *testing.T) {
	for name, beyond := range map[string]int64{"at its end": 0, "just past it": 40 * mib, "far past it": 3600 * mbps64} {
		t.Run(name, func(t *testing.T) {
			v := newReserveViewer(newWatchedRig(t, bigCache, 5), "tv")
			at, _ := v.watch(0, 0, 5*time.Minute, 60)
			v.s.reserve.mu.Lock()
			place := v.s.reserve.next + beyond
			v.s.reserve.mu.Unlock()
			v.s.current().warmReads.Observe(place)
			calls := v.say(at, "playing")
			if len(calls) != 1 || calls[0].Offset != place || calls[0].Length != maxReserve {
				t.Fatalf("requests %v, want one of %d from %d", calls, maxReserve, place)
			}
		})
	}
}

// An empty stretch holds nothing, not even a little before it.
func TestReserveSlightlyBeforeAnEmptyRequest(t *testing.T) {
	v := newReserveViewer(newReserveRig(t), "tv")
	v.open(time.Minute + 20*time.Second)
	v.src.set(func(s *blockSource) { s.errs = []error{core.ErrNotAvailable, core.ErrNotAvailable} })
	v.say(time.Minute, "playing")
	place := time.Minute + 19500*time.Millisecond
	v.open(place)
	if calls := v.say(time.Minute+reserveTick, "playing"); len(calls) != 1 || calls[0].Offset != offsetOf(place) {
		t.Fatalf("requests %v, want one from %d", calls, offsetOf(place))
	}
}

// early reports until an early reserve runs and holds it there. The result is
// its place in the film.
func (v *reserveViewer) early(at time.Duration, release <-chan struct{}) time.Duration {
	v.t.Helper()
	started := make(chan struct{})
	for {
		v.src.set(func(s *blockSource) { s.during = func() { close(started); <-release } })
		v.report(at, "playing")
		for {
			select {
			case <-started:
				return at
			default:
			}
			if !v.busy() {
				break
			}
			runtime.Gosched()
		}
		v.clock.Advance(reserveTick)
		at += reserveTick
	}
}

// Two ordinary reserves can run at once on a server. An early one takes no
// slot from them, also while it is still ending.
func TestReserveEarlyTakesNoSlot(t *testing.T) {
	h := newWatchedRig(t, bigCache, 5)
	a := newReserveViewer(h, "a")
	at, _ := a.watch(0, 0, 5*time.Minute, 12)
	release := make(chan struct{})
	at = a.early(at, release)
	b := newReserveViewer(h, "b")
	running := make(chan struct{})
	b.src.set(func(s *blockSource) { s.during = func() { close(running); <-release } })
	b.report(0, "playing")
	<-running
	a.src.take()
	place := at + time.Hour
	a.open(place)
	a.report(place, "playing")
	close(release)
	for a.busy() || b.busy() {
		runtime.Gosched()
	}
	if calls := a.src.take(); len(calls) != 1 || calls[0].Offset != offsetOf(place) {
		t.Fatalf("requests after the seek: %v, want one from %d", calls, offsetOf(place))
	}
}

// A client that went past the stored part gets a whole reserve where it is,
// not the rest of one that would begin before it.
func TestReserveBeginsAgainPastAGap(t *testing.T) {
	v := newReserveViewer(newWatchedRig(t, bigCache, 5), "tv")
	at, _ := v.watch(0, 0, 5*time.Minute, 5)
	place := v.until() + 2*time.Second
	if place > at+reserveSpan {
		t.Fatalf("%v is too far ahead of %v for the reserve to grow", place, at)
	}
	v.open(place)
	calls := v.say(at, "playing")
	if len(calls) != 1 || calls[0].Offset != offsetOf(place) || calls[0].Length != maxReserve {
		t.Fatalf("requests %v, want one of %d from %d", calls, maxReserve, offsetOf(place))
	}
}

// What ends the growth in the middle of a play ends it for the next report,
// and the ordinary reserve goes on.
func TestReserveStopsGrowing(t *testing.T) {
	const five = 5 * time.Minute
	for _, tc := range []struct {
		name string
		stop func(v *reserveViewer)
	}{
		{"a remux", func(v *reserveViewer) { v.m.SetDecision(v.s.id, core.Decision{Kind: core.DecisionRemux}) }},
		{"a start under way", func(v *reserveViewer) {
			id := identity{userID: friend.ID, clientID: "phone", key: movie2}
			if err := v.m.reserve(context.Background(), friend, defaultCaps("phone"), id); err != nil {
				v.t.Fatal(err)
			}
		}},
		{"a live channel", func(v *reserveViewer) {
			if err := v.m.BeginChannel(friend, defaultCaps("phone"), "channel-0123456789"); err != nil {
				v.t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := newReserveViewer(newWatchedRig(t, bigCache, 5), "tv")
			at, _ := v.watch(0, 0, five, 12)
			tc.stop(v)
			for stored := at + v.ahead(at); at+30*time.Second < stored; at += reserveTick {
				if calls := v.say(at, "playing"); len(calls) != 0 {
					t.Fatalf("at %v with %v stored: %v", at, v.ahead(at), calls)
				}
			}
			v.ordinary(at, 30)
		})
	}
	t.Run("a client that reads slowly from the source", func(t *testing.T) {
		v := newReserveViewer(newWatchedRig(t, bigCache, 5), "tv")
		at, _ := v.watch(0, 0, five, 12)
		v.say(at, "paused") // the speed is measured anew after a pause
		for range 5 {
			v.src.set(func(s *blockSource) { // half a megabyte per second
				s.delivery.Fetches += 4
				s.delivery.Bytes += 4 * mib
				s.delivery.Busy += 8 * time.Second
			})
			at = v.ordinary(at, 1)
		}
	})
	t.Run("a shorter read-ahead during an early reserve", func(t *testing.T) {
		v := newReserveViewer(newWatchedRig(t, bigCache, 5), "tv")
		at, _ := v.watch(0, 0, five, 12)
		var before int
		v.src.set(func(s *blockSource) {
			s.during = func() {
				cfg, one := v.m.config(), 1
				cfg.Cache.PlaybackReadAheadMinutes = &one
				v.m.SetConfig(cfg)
				s.set(func(s *blockSource) { before = len(s.stored) })
			}
		})
		for before == 0 {
			v.say(at, "playing")
			at += reserveTick
		}
		v.src.set(func(s *blockSource) {
			if len(s.stored) != before {
				t.Fatalf("%d blocks stored when the setting changed, %d at the end of the request", before, len(s.stored))
			}
		})
		v.watch(at, time.Minute, time.Minute, 60)
	})
}

// A second connection far ahead, or a seek not reported yet, spends nothing
// of what was earned in the old place.
func TestReserveStaysOrdinaryAtAFarRange(t *testing.T) {
	v := newReserveViewer(newWatchedRig(t, bigCache, 5), "tv")
	at, _ := v.watch(0, 0, 5*time.Minute, 60)
	v.open(time.Hour)
	v.ordinary(at, 60)
}

func TestReserveStaysOrdinaryForOthers(t *testing.T) {
	five := 5
	for _, tc := range []struct {
		name string
		opt  func(*harness)
		edit func(*reserveViewer)
	}{
		{"cache without a known limit", func(h *harness) { h.testCache = h.cache }, nil},
		{"cache too small", func(h *harness) { h.testCache = &usageCache{h.cache, 2 << 30} }, nil},
		{"fixed number of chunks", func(h *harness) { h.cfg.Debrid.ReadAheadChunks, h.cfg.Debrid.ChunkBytes = 32, 8<<20 }, nil},
		{"not a debrid file", nil, func(v *reserveViewer) { v.s.cur.res.Release.Protocol = core.ProtocolHTTP }},
		{"one connection for a file", func(h *harness) { h.cfg.Debrid.MaxConnections = 1 }, nil},
		{"a cluster", func(h *harness) { h.node = clusterbus.NewHub().Node("a") }, nil},
		{"a cache shared by nodes", func(h *harness) { h.cfg.Cache.Storage = "shared" }, nil},
		{"redirected player", nil, func(v *reserveViewer) { v.s.redirect = redirectAttempt{host: "cdn.example", confirmed: true} }},
		{"remux", nil, func(v *reserveViewer) { v.m.SetDecision(v.s.id, core.Decision{Kind: core.DecisionRemux}) }},
		{"slow source", nil, func(v *reserveViewer) { v.src.set(func(s *blockSource) { s.rate = 1.2 * mbps64 }) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := newReserveViewer(newReserveRig(t, func(h *harness, _ *Options) {
				h.testCache = &usageCache{h.cache, bigCache}
				h.cfg.Cache.PlaybackReadAheadMinutes = &five
				if tc.opt != nil {
					tc.opt(h)
				}
			}), "tv")
			if tc.edit != nil {
				tc.edit(v)
			}
			v.ordinary(0, 60)
		})
	}
}

func TestReserveStaysOrdinaryWhileAnotherPlays(t *testing.T) {
	h := newWatchedRig(t, bigCache, 5)
	a := newReserveViewer(h, "a")
	at, _ := a.watch(0, 0, 5*time.Minute, 60)
	b := newReserveViewer(h, "b")
	var other time.Duration
	for range 60 {
		at = a.ordinary(at, 1)
		b.ordinary(other, 1)
		h.clock.Advance(-reserveTick) // both report in the same tick
		other += reserveTick
	}
	b.say(other, "paused")
	// The stretch shrank meanwhile and grows again.
	for range 12 {
		at = a.play(at, 1)
	}
	if got := a.ahead(at); got < 4*time.Minute {
		t.Fatalf("%v stored two minutes after the other viewer paused", got)
	}
}

// After a request that failed twice, or with a time to wait, none is early
// until an ordinary reserve has shown again that the source keeps up.
func TestReserveAfterAnError(t *testing.T) {
	limited := &core.SourceCooldownError{Until: time.Date(2026, 10, 18, 13, 0, 0, 0, time.UTC)}
	for _, tc := range []struct {
		name  string
		errs  []error
		grows bool
	}{
		{"too many requests", []error{limited}, false},
		{"cut twice", []error{core.ErrNotAvailable, core.ErrNotAvailable}, false},
		{"cut, then too many requests", []error{core.ErrNotAvailable, limited}, false},
		{"cut once", []error{core.ErrNotAvailable}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := newReserveViewer(newWatchedRig(t, bigCache, 5), "tv")
			at, watched := v.watch(0, 0, 5*time.Minute, 20)
			v.src.set(func(s *blockSource) { s.errs = tc.errs })
			if tc.grows {
				v.watch(at, watched, 5*time.Minute, 20)
				v.src.set(func(s *blockSource) {
					if len(s.errs) != 0 {
						t.Fatal("no request met the error")
					}
				})
				return
			}
			failed := false
			for !failed {
				v.play(at, 1)
				at += reserveTick
				v.src.set(func(s *blockSource) { failed = len(s.errs) == 0 })
			}
			for v.ahead(at) > 40*time.Second {
				if calls := v.say(at, "playing"); len(calls) != 0 {
					t.Fatalf("at %v with %v stored: %v after the failure", at, v.ahead(at), calls)
				}
				at += reserveTick
			}
			at = v.play(at, 20)
			if got := v.ahead(at); got < 3*time.Minute {
				t.Fatalf("%v stored after the source recovered", got)
			}
		})
	}
}

// What was stored before says nothing about the source's speed, and neither
// do bytes the client fetched beside the reserve.
func TestReserveJudgesTheSourceByWhatItFetched(t *testing.T) {
	const media = mbps64
	for _, tc := range []struct {
		name     string
		bytes    int64
		speed    float64 // times the film's
		failed   bool
		from, to bool
	}{
		{"all of it stored already", 0, 1, false, true, true},
		{"nothing known yet", 0, 1, false, false, false},
		{"too little to tell, fast", 16 * mib, 9, false, false, false},
		{"too little to tell, slow", 16 * mib, 0.5, false, true, true},
		{"fast enough", 128 * mib, 1.3, false, false, true},
		{"too slow", 128 * mib, 1.2, false, true, false},
		{"failed", 128 * mib, 9, true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := &generation{}
			g.reserveKeepsUp.Store(tc.from)
			took := time.Duration(float64(tc.bytes) / (tc.speed * media) * float64(time.Second))
			g.noteReserve(tc.bytes, took, tc.failed, media)
			if got := g.reserveKeepsUp.Load(); got != tc.to {
				t.Fatalf("keeps up = %v, want %v", got, tc.to)
			}
		})
	}
	t.Run("the client fetches as much again", func(t *testing.T) {
		v := newReserveViewer(newWatchedRig(t, bigCache, 5), "tv")
		v.src.set(func(s *blockSource) { s.rate = 1.05 * mbps64 })
		for at := time.Duration(0); at < 10*time.Minute; {
			v.src.set(func(s *blockSource) {
				s.during = func() { s.set(func(s *blockSource) { s.delivery.Bytes += maxReserve }) }
			})
			at = v.ordinary(at, 1)
		}
	})
}
