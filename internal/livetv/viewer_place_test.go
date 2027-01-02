package livetv

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Media keeps a viewer's place, and the wait for the first picture does for a
// while. A player that then only goes on asking for its playlist is paused and
// keeps it as well, until somebody else needs it (TestAPausedChannelGivesWay).
func TestWhatKeepsTheViewersPlace(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "#EXTM3U\n#EXTINF:4,\npart.ts\n") }))
	defer up.Close()
	const second = time.Second
	never := func(time.Duration) bool { return false }
	always := func(time.Duration) bool { return true }
	until20 := func(at time.Duration) bool { return at <= 20*second }
	for _, tc := range []struct {
		name        string
		picture     func(at time.Duration) bool // a piece of the picture gets through
		playlist    string                      // GET or HEAD of the playlist every four seconds
		waiting     bool                        // the player's requests stay unanswered
		media       bool                        // and they ask for media, not the playlist
		reports     bool                        // the app says that it plays
		keeps, gone time.Duration               // it still has the place then, and no more then
	}{
		{name: "a picture and then only the playlist", picture: until20, playlist: http.MethodGet, keeps: 10 * time.Minute},
		{name: "a picture and then a playlist that waits", picture: until20, waiting: true, keeps: 10 * time.Minute},
		{name: "a picture and then a piece that waits", picture: until20, waiting: true, media: true, keeps: 76 * second, gone: 84 * second},
		{name: "a picture and then nothing", picture: until20, keeps: 48 * second, gone: 56 * second},
		{name: "no picture", picture: never, playlist: http.MethodGet, keeps: 56 * second, gone: 64 * second},
		{name: "a silent channel", picture: never, waiting: true, keeps: 56 * second, gone: 64 * second},
		{name: "only questions whether the playlist is there", picture: never, playlist: http.MethodHead, keeps: 16 * second, gone: 36 * second},
		{name: "a slow start", picture: func(at time.Duration) bool { return at >= 52*second }, playlist: http.MethodGet, keeps: 10 * time.Minute},
		{name: "the playlist and the picture", picture: always, playlist: http.MethodGet, keeps: 10 * time.Minute},
		{name: "an app that reports", picture: until20, playlist: http.MethodGet, reports: true, keeps: 10 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var passed atomic.Int64
			start := time.Now()
			s := testService(t, Options{HTTPClient: up.Client(), Now: func() time.Time { return start.Add(time.Duration(passed.Load())) }})
			c, err := s.SaveChannel(t.Context(), Channel{Name: "Test", Number: "1", Kind: "iptv", Enabled: true, StreamURL: up.URL})
			if err != nil {
				t.Fatal(err)
			}
			u := &core.User{ID: 1}
			info, err := s.Tune(t.Context(), u, c.ID, core.ClientCaps{ClientID: "player"})
			if err != nil {
				t.Fatal(err)
			}
			for at := time.Duration(0); ; at += 4 * second {
				passed.Store(int64(at))
				s.expireSessions()
				s.mu.Lock()
				ss := s.sessions[info.ID]
				s.mu.Unlock()
				if ss == nil {
					if tc.gone == 0 || at <= tc.keeps {
						t.Fatalf("the place was lost after %v", at)
					}
					return
				}
				if tc.gone > 0 && at >= tc.gone {
					t.Fatalf("still has the place after %v", at)
				}
				if tc.gone == 0 && at >= tc.keeps {
					return
				}
				if tc.picture(at) {
					s.touchMedia(ss)
				}
				if tc.waiting {
					if _, _, err := s.beginDelivery(httptest.NewRequest(http.MethodGet, "/", nil), info.ID, u, tc.media); err != nil {
						t.Fatal(err)
					}
				}
				if tc.playlist != "" {
					s.ServePlaylist(httptest.NewRecorder(), httptest.NewRequest(tc.playlist, "/index.m3u8", nil), info.ID, u)
				}
				if tc.reports {
					if err := s.TouchLiveSession(t.Context(), u, info.ID); err != nil {
						t.Fatal(err)
					}
				}
			}
		})
	}
}
