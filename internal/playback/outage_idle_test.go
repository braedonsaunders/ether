package playback

import (
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// While the database is away every request is refused before it reaches the
// film. That is no silence of its viewer.
func TestAFilmOutlivesAnOutageOfTheDatabase(t *testing.T) {
	const never = 1 << 20
	for _, tc := range []struct {
		name        string
		away        [][2]int // seconds
		noSweep     bool     // no sweep runs meanwhile
		asks        int      // it asks every ten seconds until then
		keeps, gone int      // it is still there then, and no more then
	}{
		{name: "no outage", asks: never, keeps: 900},
		{name: "no outage, the viewer has gone", asks: 60, keeps: 180, gone: 190},
		{name: "40 seconds", away: [][2]int{{60, 100}}, asks: never, keeps: 900},
		{name: "three minutes", away: [][2]int{{60, 240}}, asks: never, keeps: 900},
		{name: "three minutes without a sweep", away: [][2]int{{60, 240}}, noSweep: true, asks: never, keeps: 900},
		{name: "three times in a row", away: [][2]int{{60, 240}, {250, 430}, {440, 620}}, asks: never, keeps: 900},
		{name: "the viewer had gone before", away: [][2]int{{60, 240}}, asks: 50, keeps: 360, gone: 370},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, []*fakeRelease{mkv("A", 100_000, time.Minute)}, []string{"A"})
			database := store.NewAvailability(h.clock.Now)
			h.m.deps.Availability = database
			ps := h.prepare(owner, movieKey, "c1")
			for at := 0; at <= max(tc.keeps, tc.gone); at += 10 {
				away := false
				for _, w := range tc.away {
					away = away || at >= w[0] && at < w[1]
				}
				if away {
					database.Fail(errors.New("connection refused"))
				} else {
					database.OK()
				}
				if !away || !tc.noSweep {
					h.m.expire()
				}
				_, there := h.m.Session(ps.ID)
				if !there && at <= tc.keeps {
					t.Fatalf("the film ended after %d s", at)
				}
				if there && tc.gone > 0 && at >= tc.gone {
					t.Fatalf("still there after %d s", at)
				}
				if there && !away && at <= tc.asks {
					req := httptest.NewRequest("GET", "/", nil)
					req.Header.Set("Range", "bytes=0-99")
					h.m.ServeRange(httptest.NewRecorder(), req, ps.ID)
				}
				h.clock.Advance(10 * time.Second)
			}
		})
	}
}
