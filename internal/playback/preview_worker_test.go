package playback

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/segcache"
	"github.com/braedonsaunders/ether/internal/transcode"
)

func TestPreviewWorker(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip(err)
	}
	for _, tc := range []struct {
		name   string
		index  core.KeyframeIndexSource
		status int
		stall  bool
	}{
		{"restart.mkv", core.KeyframeIndexMKVCues, 0, false},
		{"film.mp4", core.KeyframeIndexMP4STSS, 0, false},
		{"saved.mp4", core.KeyframeIndexMP4STSS, 0, false}, // facts from the store, moov at the end
		{"refused.mkv", core.KeyframeIndexMKVCues, 429, false},
		{"busy.mkv", core.KeyframeIndexMKVCues, 503, false},
		{"bad.mp4", core.KeyframeIndexMP4STSS, 500, false},
		{"stall.mp4", core.KeyframeIndexMP4STSS, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The race runtime's default exit delay in each FFmpeg guardian
			// would also multiply the worker's rest after each frame.
			t.Setenv("GORACE", "atexit_sleep_ms=0")
			const minutes = 8
			file := previewFixture(t, ffmpeg, tc.name, "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=1:duration=480,noise=alls=40:allf=t", "-c:v", "libx264", "-preset", "ultrafast", "-g", "5", "-sc_threshold", "0")
			size := int64(len(file))
			info, err := transcode.ProbeSource(t.Context(), bytes.NewReader(file), size)
			if err != nil {
				t.Fatal(err)
			}
			points, index := containerIndexWithSource(t.Context(), bytes.NewReader(file), size)
			if index != tc.index || len(points) < 73 {
				t.Fatalf("index %s, %d points", index, len(points))
			}
			info.Keyframes, info.KeyframesSource = keyframesOf(points), index
			saved := tc.name == "saved.mp4"
			if saved {
				info.Video().PreviewDecoderConfig = ""
			}

			clock := &fakeClock{t: time.Now()}
			var mu sync.Mutex
			var asked int64
			refused := tc.status == 429 || tc.status == 503
			var requests, bad int
			var previews bool
			seen := map[int64]bool{}
			const block = 512 << 10
			cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var first, last int64
				if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &first, &last); err != nil {
					t.Error(err)
					return
				}
				mu.Lock()
				defer mu.Unlock()
				if previews {
					requests++
					asked += last - first + 1
					if tc.status == 500 && first <= points[72].Offset && last >= points[72].Offset {
						bad++
						w.WriteHeader(500)
						return
					}
					if refused && requests == 1 {
						w.Header().Set("Retry-After", "60")
						w.WriteHeader(tc.status)
						return
					}
				}
				for i := first / block; i <= last/block; i++ {
					if seen[i] {
						t.Errorf("piece %d fetched twice", i)
					}
					seen[i] = true
				}
				http.ServeContent(w, r, tc.name, time.Time{}, bytes.NewReader(file))
			}))
			defer cdn.Close()
			log := slog.New(slog.DiscardHandler)
			dir := t.TempDir()
			var closeSource func()
			var waitForDisk func(off, n int64) error
			open := func() core.MediaSource {
				disk, err := segcache.Open(dir, 4<<30, log)
				if err != nil {
					t.Fatal(err)
				}
				if err = disk.Account(t.Context()); err != nil {
					t.Fatal(err)
				}
				if err = disk.Pin("A", "playback:live"); err != nil {
					t.Fatal(err)
				}
				svc := debrid.NewService(config.Debrid{Providers: []config.DebridProvider{{ID: "account", Kind: config.DebridRealDebrid, Enabled: true, APIKey: "fixture"}}}, debrid.Options{})
				eng := debrid.NewEngine(svc, debrid.EngineOptions{Cache: disk, Logger: log, Now: clock.Now, HedgeDelay: -1, WrapMediaTransport: func(next http.RoundTripper) http.RoundTripper {
					return providerFixtureTransport{origin: cdn.URL, next: next}
				}})

				payload := debrid.Payload{ReleaseID: "A", Provider: "account", Kind: config.DebridRealDebrid, InfoHash: "0123456789012345678901234567890123456789", Path: tc.name, Size: size, URL: cdn.URL, Expires: clock.Now().Add(time.Hour)}
				src, err := eng.Open(t.Context(), "A", payload.Encode())
				if err != nil {
					t.Fatal(err)
				}
				waitForDisk = func(off, n int64) error { return eng.DurablePrefetch(t.Context(), "A", payload.Encode(), off, n) }
				closeSource = sync.OnceFunc(func() { src.Close(); eng.Close(); disk.Close() })
				t.Cleanup(closeSource)

				return src
			}
			if tc.name == "restart.mkv" {
				// Play a distant piece and reopen the disk before resuming
				// at minute five. Keep the range history across the restart.
				old := open()
				if _, err := old.(core.MetadataReaderAt).ReadMetadataAtContext(t.Context(), make([]byte, 1), points[24].Offset); err != nil {
					t.Fatal(err)
				}
				closeSource()
			}
			src := open()
			// Seed just the setup and the viewer's reserve, without read-ahead.
			for _, span := range [][2]int64{{0, points[1].Offset}, {points[60].Offset, points[62].Offset}} {
				if _, err := src.(core.MetadataReaderAt).ReadMetadataAtContext(t.Context(), make([]byte, span[1]-span[0]), span[0]); err != nil {
					t.Fatal(err)
				}
				// The read doesn't wait for its pieces to be stored, and until the
				// first one is, the cache has no place for a preview.
				if err := waitForDisk(span[0], span[1]-span[0]); err != nil {
					t.Fatal(err)
				}
			}
			mu.Lock()
			previews = true
			mu.Unlock()
			now := clock.Now()
			m, s, _ := previewTestPlay(now)
			m.log, m.ctx = log, t.Context()
			g := s.cur
			g.src, g.info, g.ctx, g.token = src, *info, t.Context(), "testtoken"
			g.res = &core.Resolution{Release: core.Release{ID: "A"}}
			g.tmap = TimeMap{Size: size, Duration: info.Duration, Points: points}
			m.tokens = map[string]*generation{"play/" + g.token: g}
			mux := http.NewServeMux()
			mux.HandleFunc("/src/{session}/{token}", m.serveLoopback)
			loop := httptest.NewServer(mux)
			defer loop.Close()
			m.baseURL = loop.URL
			input := m.urlFor(g)
			for i := 50; i <= 300; i += 10 {
				now = now.Add(10 * time.Second)
				previewReport(s, now, time.Duration(i)*time.Second, "playing")
			}
			m.now = func() time.Time { return now }
			if why := m.PreviewFetchReason(input); why != "" || s.viewing.watched != 5*time.Minute {
				t.Fatalf("blocked %q after %s", why, s.viewing.watched)
			}
			count := func() int { mu.Lock(); defer mu.Unlock(); return requests }
			fetch := func(ctx context.Context, input string, at time.Duration) (int, error) {
				clock.Advance(5 * time.Second)
				sent, err := m.FetchPreview(ctx, input, at)
				if tc.stall && err == nil {
					s.mu.Lock()
					previewReport(s, now, 5*time.Minute, "buffering")
					s.mu.Unlock()
				}
				return sent, err
			}
			idle := make(chan struct{}, 1)
			ahead := transcode.PreviewAhead{Spacing: time.Minute, Held: m.HeldPreviews, HeldParts: m.HeldParts, HeldInput: m.HeldPreviewInput, MayWork: func(*core.StreamInfo) bool { return true }, Idle: func() {
				select {
				case idle <- struct{}{}:
				default:
				}
			}}
			if refused {
				// Start the worker during the pause. It must still decode
				// both held marks, without sending another request.
				want := core.ErrDebridThrottled
				if tc.status == 503 {
					want = core.ErrPreviewRefused
				}
				if _, err := fetch(t.Context(), input, time.Minute); !errors.Is(err, want) {
					t.Fatalf("expected %d, got %v", tc.status, err)
				}
			}
			ahead.Fetch = fetch
			setups := 0
			ahead.Setup = func(ctx context.Context, input string, may bool) (int, error) {
				sent, err := m.FindPreviewSetup(ctx, input, may)
				setups += sent
				return sent, err
			}
			thumbs := transcode.NewThumbnails(transcode.ThumbOptions{FFmpeg: ffmpeg, CacheDir: t.TempDir(), OnDemand: true, Interval: time.Minute, Logger: log, Ahead: ahead})
			thumbs.EnsureTrickplay(t.Context(), core.TrickplaySource{ReleaseID: "A", InputURL: input, Info: *info, AvailableUntil: 5 * time.Minute})
			<-idle
			if saved {
				if facts := g.infoSnapshot(); setups != 1 || facts.Video().PreviewDecoderConfig == "" {
					t.Fatalf("%d requests for the setup, found %v", setups, facts.Video().PreviewDecoderConfig != "")
				}
				thumbs.EnsureTrickplay(t.Context(), core.TrickplaySource{ReleaseID: "A", InputURL: input, Info: g.infoSnapshot(), AvailableUntil: 5*time.Minute + time.Second})
				<-idle
				<-idle // the first can be of the pass before the report
			}
			_ = thumbs.Close()
			sheet, ok := thumbs.TrickplaySheetSnapshot("A", info.Duration, 0, minutes)
			if !ok || len(sheet.Cells[0]) == 0 || len(sheet.Cells[5]) == 0 {
				t.Fatal("no held pictures")
			}
			if tc.status == 500 {
				mu.Lock()
				failed := bad
				mu.Unlock()
				if failed != 5 {
					t.Errorf("bad mark sent %d times", failed)
				}
				for i, cell := range sheet.Cells {
					if (len(cell) == 0) != (i == 6) {
						t.Errorf("minute %d missing %t", i, len(cell) == 0)
					}
				}
			} else if tc.stall {
				if count() != 1 || !sheet.Fallback {
					t.Fatalf("expected a stall after one request, got %d", count())
				}
			} else if refused {
				if count() != 1 || !sheet.Fallback {
					t.Fatalf("expected a refusal and only held pictures, requests %d", count())
				}
				type step struct {
					advance time.Duration
					mark    time.Duration
					want    int
				}
				steps := []step{
					{10 * time.Second, time.Minute, 1}, {50 * time.Second, time.Minute, 2},
					{100 * time.Second, 2 * time.Minute, 2}, {20 * time.Second, 2 * time.Minute, 3},
				}
				if tc.status == 503 {
					steps = append(steps[:2], step{5 * time.Second, 2 * time.Minute, 3})
				}
				for _, step := range steps {
					clock.Advance(step.advance)
					_, err := m.FetchPreview(t.Context(), input, step.mark)
					if count() != step.want {
						t.Fatalf("after %s: requests %d, want %d (%v)", step.advance, count(), step.want, err)
					}
				}
			} else if sheet.Fallback || count() == 0 {
				t.Errorf("incomplete sheet after %d requests", count())
			}
			mu.Lock()
			defer mu.Unlock()
			if asked != s.previewSpent || asked > 32<<20 || requests != s.previewCost.Requests || asked != s.previewCost.Asked {
				t.Errorf("asked %d, charged %d", asked, s.previewSpent)
			}
		})
	}
}

type workerSource struct {
	*previewTestSource
	core.HeldReaderAt
	fill func(context.Context) (core.PreviewCost, error)
}

func (w workerSource) HeldFrom(off, n int64) int64 { return 0 }
func (w workerSource) FillPreview(ctx context.Context, _, _ int64) (core.PreviewCost, error) {
	return w.fill(ctx)
}

func TestPreviewWorkerPlay(t *testing.T) {
	for _, state := range []string{"paused", "stopped", "buffering", "loading", "oversized"} {
		t.Run(state, func(t *testing.T) {
			now := time.Unix(10000, 0)
			m, s, src := previewTestPlay(now)
			m.log = slog.New(slog.DiscardHandler)
			s.viewing.watched = 5 * time.Minute
			g := s.cur
			g.info.KeyframesSource = core.KeyframeIndexMP4STSS
			g.tmap.Points = []IndexPoint{{Offset: 1, SampleSize: 128}}
			if state == "oversized" {
				g.tmap.Points[0].SampleSize = previewSpanLimit + 1
			}
			g.src = workerSource{previewTestSource: src, fill: func(ctx context.Context) (core.PreviewCost, error) {
				if state == "oversized" {
					t.Fatal("invalid span sent")
				}
				if state == "loading" {
					return core.PreviewCost{}, nil
				}
				s.mu.Lock()
				s.setViewerStateLocked(state, now)
				s.mu.Unlock()
				return core.PreviewCost{}, ctx.Err()
			}}
			want := context.Canceled
			if state == "loading" {
				want = core.ErrNotAvailable
			}
			if state == "oversized" {
				want = errors.ErrUnsupported
			}
			if !m.PreviewPlaying(previewTestInput) {
				t.Fatal("active viewer ignored")
			}
			_, err := m.FetchPreview(t.Context(), previewTestInput, 0)
			if state == "loading" && core.SourceRetryAt(err) != now.Add(time.Second) {
				t.Errorf("next look at %v", core.SourceRetryAt(err))
			}
			if !errors.Is(err, want) {
				t.Fatalf("got %v, want %v", err, want)
			}
			if want == context.Canceled && m.PreviewPlaying(previewTestInput) {
				t.Fatalf("%s viewer counts as playing", state)
			}
		})
	}
}
