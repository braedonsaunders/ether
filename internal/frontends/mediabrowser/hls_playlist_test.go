package mediabrowser

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
)

func TestSessionPlaylistResourcesResolveFromVideoAlias(t *testing.T) {
	const scope = "/sessions/media/session/scoped/"
	const segment = "g-3c93769fd3536345765c13e2677bb2a4-00000.ts"
	playlists := map[string]string{
		"master.m3u8": "#EXT-X-MEDIA:TYPE=SUBTITLES,URI=\"text-2/index.m3u8\"\n" +
			"#EXT-X-MEDIA:TYPE=AUDIO,URI=\"audio/a/index.m3u8\"\n#EXT-X-STREAM-INF:BANDWIDTH=400000\nbase/index.m3u8\n",
		"base/index.m3u8":    "#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:4,\n" + segment + "\n",
		"text-2/index.m3u8":  "#EXTINF:4,\n00000.vtt\n",
		"audio/a/index.m3u8": "#EXTINF:4,\n00000.m4s\n",
	}
	broker := frontendtest.Sessions{ServeMediaFunc: func(w http.ResponseWriter, r *http.Request) {
		resource, scoped := strings.CutPrefix(r.URL.Path, scope)
		if body, ok := playlists[resource]; scoped && ok {
			body = "#EXTM3U\n" + body
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			if r.Method == http.MethodGet {
				_, _ = io.WriteString(w, body)
			}
			return
		}
		if scoped {
			switch resource {
			case "base/init.mp4", "base/" + segment, "text-2/00000.vtt", "audio/a/00000.m4s":
				_, _ = io.WriteString(w, resource)
				return
			}
		}
		http.NotFound(w, r)
	}}
	for _, protocol := range []string{"jellyfin", "emby"} {
		t.Run(protocol, func(t *testing.T) {
			inst := mountAnonTest(t, protocol, broker)
			for _, mount := range []string{"", "/" + protocol} {
				alias, _ := url.Parse("https://ether.example" + mount + "/Videos/item/master.m3u8")
				get := func(path string) *httptest.ResponseRecorder {
					w := httptest.NewRecorder()
					inst.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
					return w
				}
				for playlist, refs := range map[string][]string{
					"master.m3u8":        {"base/index.m3u8", "text-2/index.m3u8", "audio/a/index.m3u8"},
					"base/index.m3u8":    {"base/init.mp4", "base/" + segment},
					"text-2/index.m3u8":  {"text-2/00000.vtt"},
					"audio/a/index.m3u8": {"audio/a/00000.m4s"},
				} {
					w := get(mount + scope + playlist)
					if w.Code != http.StatusOK || w.Header().Get("Content-Length") != strconv.Itoa(w.Body.Len()) {
						t.Fatalf("%s%s response = %d, %v", mount, playlist, w.Code, w.Header())
					}
					for _, resource := range refs {
						path := mount + scope + resource
						if !strings.Contains(w.Body.String(), path) {
							t.Fatalf("%s URI missing in %s", path, w.Body.String())
						}
						ref, _ := url.Parse(path)
						if target := get(alias.ResolveReference(ref).RequestURI()); target.Code != http.StatusOK {
							t.Fatalf("%s = %d", path, target.Code)
						}
					}
				}
			}
		})
	}
}
