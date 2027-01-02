package livetv

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/mediaproc"
)

// The first sign-in is in use elsewhere and the second plays. What Ether learns of the
// picture comes from the second, not from the address of the first it has given up.
func TestTheNextSignInGivesThePicture(t *testing.T) {
	m, ffmpeg := steadyBridgeTestManager(t)
	input := filepath.Join(t.TempDir(), "input.ts")
	if out, err := mediaproc.CommandContext(t.Context(), time.Minute, ffmpeg, "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=128x72:rate=25", "-f", "lavfi", "-i", "sine=sample_rate=48000",
		"-t", "60", "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-g", "25", "-c:a", "aac", "-f", "mpegts", input).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v %s", err, out)
	}
	media, err := os.ReadFile(input)
	if err != nil {
		t.Fatal(err)
	}
	for _, convert := range []bool{false, true} {
		t.Run(map[bool]string{false: "copied", true: "converted"}[convert], func(t *testing.T) {
			p := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !strings.HasPrefix(r.URL.Path, "/live/a/") {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				w.Header().Set("Content-Type", "video/mp2t")
				_, _ = w.Write(media)
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}))
			t.Cleanup(p.Close) // after the service has ended
			s := testService(t, Options{Transcoder: m, HTTPClient: p.Client(), Stability: func() string { return stabilityBalanced }})
			one := &ProviderAccount{Status: "Active", MaxConnections: 1, CheckedAt: time.Now().Add(-time.Hour)}
			src := Source{ID: "pool", Name: "Provider", LoginPool: true, Auth: &SourceAuth{Type: "xtream", Server: p.URL, Username: "first", Password: "secret"}, Account: one,
				Logins: []ProviderLogin{{ID: "a", Username: "a", Password: "other", Account: one}}}
			storePool(t, s, src)
			if _, err := s.SaveChannel(t.Context(), Channel{ID: "c1", Name: "C1", Number: "1", Kind: "iptv", Enabled: true, Transcode: convert, SourceID: src.ID, StreamURL: p.URL + "/live/first/secret/1.ts"}); err != nil {
				t.Fatal(err)
			}
			info, err := s.Tune(t.Context(), &core.User{ID: 1}, "c1", core.ClientCaps{ClientID: "tv", Protocol: "plex", VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}, HLSContainers: []string{"mpegts", "mp4"}, MaxHeight: 1080, MaxBitrateKbps: 8000})
			if err != nil {
				t.Fatal(err)
			}
			if info.MediaInfo == nil || info.MediaInfo.Video() == nil {
				t.Error("nothing is known of the picture")
			}
		})
	}
}
