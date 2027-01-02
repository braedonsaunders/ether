package livetv

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestFullAccountAtPress(t *testing.T) {
	body := makeValidTSPacket()
	for _, tc := range []struct {
		name        string
		limit, want int
		plays       bool
	}{
		{"text persists", 1, 5, false}, {"text clears", 1, 3, true}, {"text then 503", 1, 4, true},
		{"text persists", 2, 1, false}, {"509", 2, 1, false},
		{"509 once", 1, 2, true},
		{"509", 0, 3, false}, {"509", 1, 3, false},
	} {
		for _, viewer := range []string{"free", "busy", "xtream", "m3u"} {
			busy := viewer == "busy"
			player := core.ClientCaps{ClientID: "new"}
			switch viewer {
			case "m3u":
				player.Protocol = "m3u"
			case "xtream":
				player.Protocol = "xtream"
			}
			if player.Protocol != "" && (tc.limit != 1 || tc.name != "text clears" && tc.name != "509 once" && tc.name != "text persists") {
				continue
			}
			if busy && tc.limit == 0 || !busy && tc.limit == 2 {
				continue
			}
			t.Run(fmt.Sprintf("%s/limit%d/%s", tc.name, tc.limit, viewer), func(t *testing.T) {
				t.Parallel()
				var mu sync.Mutex
				var start time.Time
				var asks []time.Duration
				up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/a" {
						mu.Lock()
						d := time.Since(start)
						asks = append(asks, d)
						n := len(asks)
						mu.Unlock()
						switch {
						case tc.name == "509" || tc.name == "509 once" && n == 1:
							w.WriteHeader(509)
							return
						case tc.name == "text persists" || tc.name == "text clears" && d < 3*time.Second || tc.name == "text then 503" && n == 1:
							fmt.Fprint(w, "Too many connections")
							return
						case tc.name == "text then 503" && d < 10*time.Second:
							w.WriteHeader(503)
							return
						}
					}
					if r.URL.Path == "/media.ts" {
						w.Header().Set("Content-Type", "video/mp2t")
						w.Write(body)
						return
					}
					fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\nmedia.ts\n")
				}))
				defer up.Close()
				s := testService(t, Options{HTTPClient: up.Client()})
				defer s.Close()
				ctx := t.Context()
				_, err := s.ImportSource(ctx, Source{ID: "in", Name: "Source", MaxConnections: tc.limit, Playlist: "#EXTM3U\n#EXTINF:-1 tvg-id=\"a\",A\n" + up.URL + "/a\n#EXTINF:-1 tvg-id=\"b\",B\n" + up.URL + "/b\n"})
				if err != nil {
					t.Fatal(err)
				}
				cs, err := s.Channels(ctx)
				if err != nil || len(cs) != 2 {
					t.Fatal(len(cs), err)
				}
				if cs[0].Name != "A" {
					cs[0], cs[1] = cs[1], cs[0]
				}
				a, b := &core.User{ID: 1, IsOwner: true}, &core.User{ID: 2, IsOwner: true}
				picture := func(id string, u *core.User) {
					req := httptest.NewRequest("GET", "/", nil)
					pl := httptest.NewRecorder()
					s.ServePlaylist(pl, req, id, u)
					w := httptest.NewRecorder()
					s.ServeRelaySegment(w, req, id, 0, u)
					if w.Code != 200 || !bytes.Equal(w.Body.Bytes(), body) {
						t.Fatalf("media %d size %d playlist %s", w.Code, w.Body.Len(), pl.Body.String())
					}
					t.Log("media", u.ID, w.Body.Len())
				}
				var prev string
				if busy {
					old, err := s.Tune(ctx, b, cs[1].ID, core.ClientCaps{ClientID: "old"})
					if err != nil {
						t.Fatal(err)
					}
					prev = old.ID
					picture(prev, b)
				}
				mu.Lock()
				start = time.Now()
				mu.Unlock()
				r, err := s.Tune(ctx, a, cs[0].ID, player)
				mu.Lock()
				t.Logf("tune=%v asks=%v err=%+v", time.Since(start), asks, err)
				want := tc.want
				if player.Protocol != "" && tc.name == "text persists" {
					want = 3
				}
				if busy && tc.limit == 1 {
					want = 0
				}
				if len(asks) != want || (err == nil) != (tc.plays && !busy) {
					t.Errorf("requests %d want %d, tune %v", len(asks), want, err)
				}
				mu.Unlock()
				if err == nil {
					picture(r.ID, a)
					t.Log("picture", time.Since(start))
				}
				if busy {
					picture(prev, b)
				}
			})
		}
	}
}
