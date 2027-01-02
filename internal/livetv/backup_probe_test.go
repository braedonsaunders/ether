package livetv

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

const emptyBackupList = "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:6\n#EXT-X-MEDIA-SEQUENCE:0\n"

// Both passes of a real live probe used to reload the empty window,
// making five provider requests including the initial read.
func TestBackupProbeRequests(t *testing.T) {
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("requires ffprobe")
	}
	m, err := transcode.New(config.Transcode{TempDir: t.TempDir(), HWAccel: "none"}, slog.New(slog.DiscardHandler), transcode.WithoutHWDetection())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	var requests atomic.Int32
	var started atomic.Bool
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("requires ffmpeg")
	}
	piece, err := exec.CommandContext(t.Context(), "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc2=s=160x90:r=25:d=2", "-c:v", "mpeg2video", "-threads", "1", "-f", "mpegts", "-").Output()
	if err != nil {
		t.Fatal(err)
	}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/piece.ts" {
			w.Header().Set("Content-Type", "video/mp2t")
			w.Write(piece)
			return
		}
		requests.Add(1)
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		io.WriteString(w, emptyBackupList)
		if started.Load() {
			io.WriteString(w, "#EXTINF:2,\npiece.ts\n#EXT-X-ENDLIST\n")
		}
	}))
	defer up.Close()
	tc := &struct {
		*fakeTranscoder
		liveProber
	}{&fakeTranscoder{}, m}
	s := testService(t, Options{Transcoder: tc, HTTPClient: up.Client()})
	src := StreamSource{ID: "backup", URL: up.URL + "/live.m3u8", Enabled: true}
	c := Channel{ID: "channel", Kind: "iptv", StreamSources: []StreamSource{src}}
	ss := &session{info: SessionInfo{ID: "test", Channel: c}, ctx: t.Context(), inputSource: src, inputURL: src.URL}
	p := s.newRelayProducer(ss, core.MediaInfo{Container: "hls"}, ss.caps, core.Decision{Container: "mpegts", VideoCopy: true}, 2*time.Second)
	defer p.close()
	defer s.revokeInput(ss)
	if err := p.switchSource(t.Context(), ss, c, src, true); err == nil {
		t.Fatal("unexpected video")
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("empty playlist fetched %d times", got)
	}
	// A new grant must see the first real piece even inside the old target.
	started.Store(true)
	if err := p.switchSource(t.Context(), ss, c, src, true); err != nil {
		t.Fatal(err)
	}
	if len(tc.requests) != 1 {
		t.Fatal("missing handoff after playlist advanced")
	}
}

func TestBackupProbeWindow(t *testing.T) {
	for _, seconds := range []int{2, 4, 6} {
		t.Run(fmt.Sprint(seconds), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				base, _ := url.Parse("http://provider.test/list.m3u8")
				raw := base.String()
				empty := newCachedManifest(raw, []byte(fmt.Sprintf("#EXTM3U\n#EXT-X-TARGETDURATION:%d\n", seconds)), base, true)
				full := newCachedManifest(raw, []byte(string(empty.body)+"#EXTINF:2,\npiece.ts\n"), base, true)
				target := time.Duration(seconds) * time.Second
				g := &inputGrant{}
				g.beginBackupProbe(empty)
				if g.probeWindow("another") != nil {
					t.Fatal("crossed inputs")
				}
				// Two passes of two reads each use the initial response.
				for range 4 {
					if g.probeWindow(raw) != empty {
						t.Fatal("missed empty opening")
					}
				}
				time.Sleep(target - time.Nanosecond)
				if g.probeWindow(raw) == nil {
					t.Fatal("retried before the next target")
				}
				time.Sleep(time.Nanosecond)
				if g.probeWindow(raw) != nil {
					t.Fatal("hid the next live window")
				}
				// Reopen once per target for one simulated minute, including
				// the opening above. Only the sniff should reach the provider.
				requests := 1
				for press := 1; press < 60/seconds; press++ {
					requests++
					g = &inputGrant{}
					g.beginBackupProbe(empty)
					for range 4 {
						if g.probeWindow(raw) == nil {
							requests++
						}
					}
					time.Sleep(target)
				}
				if requests != 60/seconds {
					t.Fatalf("%d requests per minute", requests)
				}
				t.Logf("%d presses: %d requests (five per press before reuse)", 60/seconds, requests)
				g.beginBackupProbe(full)
				if g.probeWindow(raw) != nil {
					t.Fatal("cached a list containing a piece")
				}
			})
		})
	}
}

type overlappingBackupProbe struct {
	*fakeTranscoder
	release chan struct{}
	calls   int
}

func (p *overlappingBackupProbe) ProbeLive(ctx context.Context, input string) (*core.MediaInfo, error) {
	p.calls++
	if p.calls == 1 {
		<-p.release
		return nil, core.ErrNotAvailable
	}
	return &core.MediaInfo{Container: "hls", Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: 640, Height: 360}}}, nil
}

func TestBackupProbeOverlappingWindows(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		tc := &overlappingBackupProbe{fakeTranscoder: &fakeTranscoder{}, release: make(chan struct{})}
		var reads int
		client := &http.Client{Transport: lifecycleTransport(func(r *http.Request) (*http.Response, error) {
			reads++
			body := emptyBackupList
			if reads > 1 {
				body += "#EXTINF:2,\npiece.ts\n"
			}
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/vnd.apple.mpegurl"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
		})}
		s := &Service{ctx: ctx, o: Options{Transcoder: tc, HTTPClient: client, Now: time.Now, Logger: slog.New(slog.DiscardHandler)}, inputRelay: inputRelay{host: "unused.test", grants: make(map[[32]byte]*inputGrant), bySess: make(map[*session]*inputGrant)}}
		s.history.s = s
		src := StreamSource{ID: "backup", URL: "http://provider.test/live.m3u8", Enabled: true}
		c := Channel{ID: "channel", Kind: "iptv", StreamSources: []StreamSource{src}}
		open := func(id string) <-chan error {
			ss := &session{info: SessionInfo{ID: id, Channel: c}, ctx: ctx, inputSource: src, inputURL: src.URL}
			p := s.newRelayProducer(ss, core.MediaInfo{Container: "hls"}, ss.caps, core.Decision{Container: "mpegts", VideoCopy: true}, 2*time.Second)
			done := make(chan error, 1)
			go func() {
				defer s.revokeInput(ss)
				defer p.close()
				done <- p.switchSource(ctx, ss, c, src, true)
			}()
			synctest.Wait()
			return done
		}
		first := open("empty")
		second := open("advanced")
		close(tc.release)
		if err := <-first; err == nil {
			t.Fatal("expected empty window")
		}
		if err := <-second; err != nil || len(tc.requests) != 1 {
			t.Fatalf("fresh opening: %v, %d reads, %d probes", err, reads, tc.calls)
		}
	})
}
