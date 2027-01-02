package stream

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A second provider helps for as long as the first is too slow, also when the
// two together bring less than the first did before. It goes when the first is
// quick enough on its own, and comes back at once when it is not.
func TestASecondProviderHelpsForAsLongAsTheFirstIsSlow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const rate = 100 << 10 // the film's, in bytes a second
		f := newFakeFetcher()
		film := mkvBytes(9, 200*rate)
		e := newTestEngine(t, f, nil, Options{})
		s := openSource(t, e, "film", post(t, f, 50<<10, postFile{name: "film.mkv", data: film})).(*source)
		s.SetPlaybackDuration(200 * time.Second)
		var reports []core.UsenetThroughputEvent
		ctx := core.WithUsenetPlaybackDemand(playbackContext(t, "viewer"), core.UsenetPlaybackDemand{
			Report: func(ev core.UsenetThroughputEvent) { reports = append(reports, ev) },
		})
		if _, err := s.ReadAtContext(ctx, make([]byte, 20*rate), 0); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		c := &cursor{window: 10 * rate}
		s.mu.Lock()
		s.cursors = append(s.cursors, c)
		s.mu.Unlock()
		s.meter.begin() // something is always being fetched
		tp := &s.throughput
		tp.mu.Lock()
		tp.cursor, tp.demand, tp.active, tp.rate = c, core.UsenetPlaybackDemandFrom(ctx), true, rate
		tp.mu.Unlock()
		// play goes on for so long at a rate and returns in how many of the
		// seconds the second provider lent its connections.
		play := func(seconds int, arrives float64) (helped int) {
			for range seconds {
				time.Sleep(time.Second)
				s.meter.mu.Lock()
				s.meter.bytes += int64(arrives * rate)
				s.meter.mu.Unlock()
				s.mu.Lock()
				c.used = time.Now()
				s.mu.Unlock()
				if r := s.throughputRoute(c); r.Borrow {
					r.Borrowed("first", "second", core.UsenetAssistRegular)
					helped++
				}
			}
			return helped
		}
		if got := play(120, 0.5); got != 120 {
			t.Errorf("the second provider helped in %d of 120 s of a slow first one", got)
		}
		if got := play(30, 2); got == 0 || got > 25 {
			t.Errorf("helped in %d of 30 s in which both together are quick enough, want it to pause for a trial of the first", got)
		}
		if got := play(20, 0.5); got < 19 {
			t.Errorf("helped in %d of the 20 s after the first failed its trial", got)
		}
		play(45, 2)
		if got := play(20, 2); got != 0 {
			t.Errorf("helped in %d of the 20 s after the first had become quick enough", got)
		}
		if len(reports) != 2 || reports[0].Recovered || !reports[1].Recovered {
			t.Errorf("reported %+v, want the help and its end", reports)
		}
	})
}
