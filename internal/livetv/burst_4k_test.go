package livetv

import (
	"bytes"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/mediaproc"
)

// A provider sends 20 seconds of a 4K channel at once, or a block of 13 after a pause and
// a jump of its timestamps. ffmpeg cuts the pieces faster than anybody looks. Live TV
// still takes each of them, and the app gets no break.
func TestACopied4KChannelLosesNoPieceOfABurst(t *testing.T) {
	m, ff := steadyBridgeTestManager(t)
	clip := func(t *testing.T, gop, seconds, offset int) []byte {
		f := filepath.Join(t.TempDir(), "in.ts")
		if out, err := mediaproc.CommandContext(t.Context(), 5*time.Minute, ff, "-v", "error", "-f", "lavfi", "-i", "color=size=3840x2160:rate=10", "-f", "lavfi", "-i", "sine=f=440:r=48000", "-t", fmt.Sprint(seconds),
			"-c:v", "libx265", "-preset", "ultrafast", "-x265-params", fmt.Sprintf("keyint=%d:min-keyint=%d:scenecut=0:open-gop=0:bframes=0:log-level=error", gop, gop),
			"-pix_fmt", "yuv420p", "-c:a", "aac", "-output_ts_offset", fmt.Sprint(offset), "-f", "mpegts", f).CombinedOutput(); err != nil {
			t.Skipf("this ffmpeg can't make the stream: %v %s", err, out)
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	for name, tc := range map[string]struct {
		gop   int // pictures, ten a second
		block bool
	}{
		"every 0.5 s":                     {gop: 5},
		"every 1 s":                       {gop: 10},
		"every 0.5 s, a block in mid-run": {gop: 5, block: true},
		"every 1 s, a block in mid-run":   {gop: 10, block: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			parts := [][]byte{clip(t, tc.gop, 20, 0)}
			enough := 11 * time.Second
			if tc.block {
				parts = [][]byte{clip(t, tc.gop, 6, 0), clip(t, tc.gop, 13, 17)}
				enough = 16 * time.Second
			}
			// Like a channel, it goes on where it is for whoever asks again in the silence.
			due := make(chan []byte, len(parts))
			due <- parts[0]
			var asked sync.Once
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				asked.Do(func() {
					for _, b := range parts[1:] {
						time.AfterFunc(8*time.Second, func() { due <- b })
					}
				})
				w.Header().Set("Content-Type", "video/mp2t")
				w.(http.Flusher).Flush()
				for {
					select {
					case b := <-due:
						_, _ = w.Write(b)
						w.(http.Flusher).Flush()
					case <-r.Context().Done():
						return
					}
				}
			}))
			t.Cleanup(up.Close)
			var log bytes.Buffer
			var logMu sync.Mutex
			s := testService(t, Options{Logger: slog.New(slog.NewTextHandler(writerFunc(func(b []byte) (int, error) {
				logMu.Lock()
				defer logMu.Unlock()
				return log.Write(b)
			}), nil)), HTTPClient: up.Client(), Transcoder: m, Stability: func() string { return stabilityBalanced }})
			if _, err := s.ImportSource(t.Context(), Source{ID: "p", Name: "P", MaxConnections: 1, Playlist: "#EXTM3U\n#EXTINF:-1 tvg-id=\"x\",X\n" + up.URL + "/live/x.ts\n"}); err != nil {
				t.Fatal(err)
			}
			cs, err := s.Channels(t.Context())
			if err != nil || len(cs) != 1 {
				t.Fatal(len(cs), err)
			}
			u := &core.User{ID: 1, IsOwner: true}
			info, err := s.Tune(t.Context(), u, cs[0].ID, core.ClientCaps{ClientID: "tv", Protocol: "plex", VideoCodecs: []string{"h264", "hevc"}, AudioCodecs: []string{"aac"},
				HLSContainers: []string{"mpegts", "mp4"}})
			if err != nil {
				t.Fatal(err)
			}
			ss, err := s.getSession(t.Context(), info.ID, u)
			if err != nil {
				t.Fatal(err)
			}
			ss.mu.Lock()
			p := ss.owned.relay
			ss.mu.Unlock()
			p.mu.Lock()
			copied, v := p.dec.VideoCopy, p.info.Video()
			p.mu.Unlock()
			if !copied || v == nil || v.Width != 3840 || v.Codec != "hevc" {
				t.Fatalf("copied %t, picture %+v", copied, v)
			}
			var got time.Duration
			next := int64(0)
			breaks := 0
			var lengths []time.Duration
			for end := time.Now().Add(3 * time.Minute); ; time.Sleep(50 * time.Millisecond) {
				if err := s.TouchLiveSession(t.Context(), u, info.ID); err != nil { // somebody watches
					t.Fatal(err)
				}
				p.tl.mu.Lock()
				screens, taken := p.tl.slateSegments, int(p.tl.nextSeq)-p.tl.slateSegments+len(p.tl.pending)
				for i, seg := range p.tl.window {
					// Each once: what was seen here before may have left the list.
					at := p.tl.nextSeq - int64(len(p.tl.window)) + int64(i)
					if at < next {
						continue
					}
					next = at + 1
					if !seg.slate {
						got += seg.dur
						lengths = append(lengths, seg.dur.Round(100*time.Millisecond))
					}
					if at > 0 && seg.disc {
						breaks++
					}
				}
				p.tl.mu.Unlock()
				if got >= enough || time.Now().After(end) {
					t.Logf("%d pieces taken, %d breaks, %d of the reconnect screen, %v: %v", taken, breaks, screens, got, lengths)
					if got < enough {
						t.Fatalf("only %v of picture", got)
					}
					logMu.Lock()
					lines := log.String()
					logMu.Unlock()
					if strings.Contains(lines, "lost pieces of its own") || strings.Contains(lines, "output unusable") {
						t.Fatal("pieces were lost")
					}
					// A slow machine may bring the reconnect screen, and that has breaks.
					if breaks > 0 && screens == 0 {
						t.Fatalf("%d breaks", breaks)
					}
					return
				}
			}
		})
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(b []byte) (int, error) { return f(b) }
