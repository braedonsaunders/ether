package mediabrowser

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
)

// A playlist that another server answered goes out as it is. One this server
// serves is rewritten and then sent whole, though its source flushes early.
func TestOnlyThisServersPlaylistIsRewritten(t *testing.T) {
	const list, rewritten = "#EXTM3U\n#EXTINF:2,\nsegment.ts\n", "#EXTM3U\n#EXTINF:2,\nhls1/live/segment.ts\n"
	for _, relayed := range []bool{false, true} {
		i := &instance{protocol: "jellyfin", host: frontend.Host{Sessions: frontendtest.Sessions{ServeMediaFunc: func(w http.ResponseWriter, _ *http.Request) {
			if relayed {
				frontend.TellRelayed(w)
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(list)))
			w.WriteHeader(http.StatusOK)
			_ = http.NewResponseController(w).Flush()
			_, _ = io.WriteString(w, list)
		}}}}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			i.serveHLSPlaylist(w, r, func(body string) string { return strings.ReplaceAll(body, "segment.ts", "hls1/live/segment.ts") })
		}))
		response, err := http.Get(server.URL + "/index.m3u8")
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(response.Body)
		response.Body.Close()
		server.Close()
		want := rewritten
		if relayed {
			want = list
		}
		if err != nil || string(body) != want {
			t.Errorf("another server's answer %t: %q %v", relayed, body, err)
		}
	}
}
