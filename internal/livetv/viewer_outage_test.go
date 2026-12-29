package livetv

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// While the database is away every request is refused before it reaches the
// channel. That is no silence of the viewer.
func TestAViewerOutlivesAnOutageOfTheDatabase(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "#EXTM3U\n#EXTINF:4,\npart.ts\n") }))
	defer up.Close()
	const never = 1 << 20
	for _, tc := range []struct {
		name        string
		away        [][2]int // seconds
		paused      bool     // from the 20th second it asks only for the playlist
		noSweep     bool     // no sweep runs meanwhile: something before it waits for the database
		asks        int      // it asks every second until then
		keeps, gone int      // it still has its place then, and no more then
	}{
		{name: "no outage", asks: never, keeps: 600},
		{name: "no outage, the viewer has gone", asks: 40, keeps: 69, gone: 76},
		{name: "40 seconds", away: [][2]int{{60, 100}}, asks: never, keeps: 600},
		{name: "40 seconds without a sweep", away: [][2]int{{60, 100}}, noSweep: true, asks: never, keeps: 600},
		{name: "three minutes", away: [][2]int{{60, 240}}, asks: never, keeps: 600},
		{name: "three times in a row", away: [][2]int{{60, 100}, {103, 143}, {146, 186}}, asks: never, keeps: 600},
		{name: "the viewer had gone before", away: [][2]int{{60, 100}}, asks: 55, keeps: 129, gone: 136},
		{name: "the viewer goes during it", away: [][2]int{{60, 240}}, asks: 100, keeps: 269, gone: 276},
		{name: "a paused channel", away: [][2]int{{60, 240}}, paused: true, asks: never, keeps: 600},
		{name: "a paused channel, the player had gone before", away: [][2]int{{60, 100}}, paused: true, asks: 55, keeps: 129, gone: 136},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var passed atomic.Int64
			start, u := time.Now(), &core.User{ID: 1}
			clock := func() time.Time { return start.Add(time.Duration(passed.Load())) }
			database := store.NewAvailability(clock)
			s := testService(t, Options{HTTPClient: up.Client(), Database: database, Now: clock})
			c, err := s.SaveChannel(t.Context(), Channel{Name: "Test", Number: "1", Kind: "iptv", Enabled: true, StreamURL: up.URL})
			if err != nil {
				t.Fatal(err)
			}
			info, err := s.Tune(t.Context(), u, c.ID, core.ClientCaps{ClientID: "player"})
			if err != nil {
				t.Fatal(err)
			}
			for at := 0; at <= tc.keeps || at <= tc.gone; at++ {
				passed.Store(int64(time.Duration(at) * time.Second))
				out := false
				for _, w := range tc.away {
					out = out || at >= w[0] && at < w[1]
				}
				if out {
					database.Fail(errors.New("connection refused"))
				} else {
					database.OK()
				}
				if at%5 == 0 && !(out && tc.noSweep) {
					s.expireSessions()
				}
				s.mu.Lock()
				ss := s.sessions[info.ID]
				s.mu.Unlock()
				if ss == nil && at <= tc.keeps {
					t.Fatalf("the place was lost after %d s", at)
				}
				if ss != nil && tc.gone > 0 && at >= tc.gone {
					t.Fatalf("still has the place after %d s", at)
				}
				if ss == nil || out || at > tc.asks {
					continue
				}
				if !tc.paused || at <= 20 {
					s.touchMedia(ss)
				}
				s.ServePlaylist(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/index.m3u8", nil), info.ID, u)
			}
		})
	}
}
