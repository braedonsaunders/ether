package livetv

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestUnlimitedSourceThirdOpening(t *testing.T) {
	for _, name := range []string{"missing primary", "single", "slow response"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var missed, attempts atomic.Int32
			var began atomic.Int64
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/missing":
					missed.Add(1)
					w.WriteHeader(404)
				case "/media.ts":
					w.Write(makeValidTSPacket())
				default:
					n := attempts.Add(1)
					t.Logf("opening %d after %s", n, time.Since(time.Unix(0, began.Load())))
					if n <= 2 {
						if name == "slow response" {
							time.Sleep(time.Second)
						}
						w.WriteHeader(503)
						return
					}
					fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\nmedia.ts\n")
				}
			}))
			t.Cleanup(up.Close)
			s := testService(t, Options{HTTPClient: up.Client()})
			c := Channel{ID: "c", Name: "News", Number: "1", Kind: "iptv", Enabled: true, Screens: &ChannelScreens{NoSignal: "error"}, OwnerStreamSources: true}
			add := func(id string) {
				url := up.URL + "/" + id
				if _, err := s.ImportSource(t.Context(), Source{ID: id, Name: id, Playlist: "#EXTM3U\n#EXTINF:-1,News\n" + url + "\n"}); err != nil {
					t.Fatal(err)
				}
				c.StreamSources = append(c.StreamSources, StreamSource{ID: id, AuthSourceID: id, URL: url, Enabled: true, Priority: len(c.StreamSources)})
			}
			if name == "missing primary" {
				add("missing")
			}
			add("returning")
			if _, err := s.SaveChannel(t.Context(), c); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			began.Store(time.Now().UnixNano())
			_, err := s.Tune(ctx, &core.User{ID: 1}, c.ID, core.ClientCaps{})
			t.Logf("tune after %s", time.Since(time.Unix(0, began.Load())))
			if err != nil || missed.Load() != int32(len(c.StreamSources)-1) || attempts.Load() != 3 {
				t.Fatalf("tune %v, missing %d, returning %d", err, missed.Load(), attempts.Load())
			}
		})
	}
}
