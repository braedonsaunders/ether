package playback

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

type downloadCountingEngine struct {
	core.Engine
	now, most atomic.Int32
	ended     chan struct{}
}

type downloadCountingSource struct {
	*fakeSource
	e *downloadCountingEngine
}

func (e *downloadCountingEngine) Open(ctx context.Context, id string, payload []byte) (core.MediaSource, error) {
	src, err := e.Engine.Open(ctx, id, payload)
	if err != nil {
		return nil, err
	}
	return &downloadCountingSource{src.(*fakeSource), e}, nil
}

func (s *downloadCountingSource) CountDownload() (done func()) {
	s.e.most.Store(max(s.e.most.Load(), s.e.now.Add(1)))
	return func() { s.e.now.Add(-1); s.e.ended <- struct{}{} }
}

// A source hears of a download for as long as something is downloaded from it.
func TestDownloadsAreCounted(t *testing.T) {
	for _, name := range []string{"original", "queued", "play", "from a play"} {
		t.Run(name, func(t *testing.T) {
			var engine *downloadCountingEngine
			h := newHarness(t, []*fakeRelease{mkv("a", 100_000, time.Minute)}, []string{"a"}, func(h *harness, _ *Options) {
				engine = &downloadCountingEngine{Engine: h.engine, ended: make(chan struct{}, 10)}
				h.testEngine = engine
			})
			caps := defaultCaps("download")
			var end func()
			if name == "original" {
				src, err := h.m.OpenOriginalDownload(t.Context(), owner, h.catalog.titles[movieKey], caps, "", nil, &frontend.OriginalPlaybackCapabilities{
					Version: 1, Range: true, DemuxContainers: []string{"mkv"},
					VideoDecoders: []string{"h264"}, AudioDecoders: []string{"aac", "eac3"},
				})
				if err != nil {
					t.Fatal(err)
				}
				end = func() { src.Closer.Close() }
			} else {
				caps.Download = name == "queued"
				ps, err := h.m.Prepare(t.Context(), owner, movieKey, caps)
				if err != nil {
					t.Fatal(err)
				}
				end = func() { h.m.Stop(ps.ID) }
				if name == "from a play" {
					req := httptest.NewRequest(http.MethodGet, "/", nil)
					h.m.ServeRange(httptest.NewRecorder(), req.WithContext(core.WithDownloadRange(req.Context())), ps.ID)
				}
			}
			during, most := map[string]int32{"original": 1, "queued": 1}[name], int32(1)
			if name == "play" {
				most = 0
			}
			if n := engine.now.Load(); n != during {
				t.Errorf("%d downloads, want %d", n, during)
			}
			end()
			for range most {
				<-engine.ended // a read of the opening may still hold the source
			}
			if now, n := engine.now.Load(), engine.most.Load(); now != 0 || n != most {
				t.Errorf("%d downloads in the end, %d at most, want 0 and %d", now, n, most)
			}
		})
	}
}
