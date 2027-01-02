package playback

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// deliveredSource hears which bytes went out to a play.
type deliveredSource struct {
	*fakeSource
	mu         sync.Mutex
	onDelivery func(int64)
	delivered  []mp4Range // those in a row as one
}

func (s *deliveredSource) FillPreview(context.Context, int64, int64) (core.PreviewCost, error) {
	return core.PreviewCost{}, core.ErrNotAvailable
}

func (s *deliveredSource) DeliveredToPlay(off, length int64) {
	if s.onDelivery != nil {
		s.onDelivery(length)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if n := len(s.delivered); n > 0 && s.delivered[n-1].end == off {
		s.delivered[n-1].end += length
		return
	}
	s.delivered = append(s.delivered, mp4Range{off, off + length})
}

func (s *deliveredSource) take() []mp4Range {
	s.mu.Lock()
	defer s.mu.Unlock()
	delivered := s.delivered
	s.delivered = nil
	return delivered
}

// fullClient takes some bytes and is gone then.
type fullClient struct {
	*httptest.ResponseRecorder
	left int
}

func (w *fullClient) Write(p []byte) (int, error) {
	n := min(w.left, len(p))
	w.left -= n
	n, _ = w.ResponseRecorder.Write(p[:n])
	if n < len(p) {
		return n, errors.New("the client is gone")
	}
	return n, nil
}

// Whatever kind of play reads the title, its source hears of the bytes that went out,
// and of no others. What is read for anything but a play is not told.
func TestDeliveredToPlay(t *testing.T) {
	const size = 3 << 20
	matroska, cluster := buildTestMKV(true, true, 0)
	for _, c := range []struct {
		name     string
		direct   bool
		download bool   // the session makes a file for a device
		query    string // of the input for FFmpeg
		content  []byte
		setup    func(g *generation)
		request  func(*http.Request) *http.Request
		start    int64
		end      int64 // 0: all of the title
		room     int   // of the client, 0: for everything
		want     []mp4Range
	}{
		{name: "direct play", direct: true, start: 1000, end: 2 << 20, want: []mp4Range{{1000, 2 << 20}}},
		{name: "direct play of a client that goes", direct: true, start: 1000, end: 2 << 20, room: 700_000, want: []mp4Range{{1000, 701_000}}},
		{name: "direct play of a client that is gone", direct: true, start: 1000, end: 2 << 20, room: -1},
		{name: "remux or conversion", start: 700_000, end: size, want: []mp4Range{{700_000, size}}},
		{name: "remux or conversion that ends early", start: 0, end: size, room: 600_000, want: []mp4Range{{0, 600_000}}},
		{name: "input from an indexed place", query: fmt.Sprintf("?cluster=%d", cluster), content: matroska, want: []mp4Range{{cluster, int64(len(matroska))}}},
		{name: "input with another header", query: "?" + transcode.HEVCConfigInputQuery + "=1", start: 0, end: size,
			setup: func(g *generation) {
				g.hevcCopy = &hevcCopyView{size: size, patches: []hevcCopyPatch{{at: 1000, data: make([]byte, 500)}}}
			}, want: []mp4Range{{0, 1000}, {1500, size}}},

		{name: "look for that header", query: "?" + transcode.HEVCConfigInputQuery + "=1", start: 0, end: size},
		{name: "probe of a client", direct: true, end: 1 << 20, request: func(r *http.Request) *http.Request { return r.WithContext(core.WithPlaybackProbe(r.Context())) }},
		{name: "download", direct: true, end: 1 << 20, request: func(r *http.Request) *http.Request { return r.WithContext(core.WithDownloadRange(r.Context())) }},
		{name: "conversion for a download", download: true, end: 1 << 20},
		{name: "indexed input for a download", download: true, query: fmt.Sprintf("?cluster=%d", cluster), content: matroska},
		{name: "probe", query: "?probe=1", end: 1 << 20},
		{name: "work in the background", query: "?background=1", end: 1 << 20},
		{name: "subtitles", query: "?subtitle=1", end: 1 << 20},
		{name: "subtitles in the background", query: "?background=1&subtitle=1", end: 1 << 20},
		{name: "subtitles that somebody waits for", query: "?background=text&subtitle=1", end: 1 << 20},
		{name: "thumbnail", query: "preview", end: 1 << 20},
	} {
		t.Run(c.name, func(t *testing.T) {
			rel := mkv("A", size, time.Minute)
			rel.Content = make([]byte, size)
			if c.content != nil {
				rel.Content, rel.Size = c.content, int64(len(c.content))
			}
			h := newHarness(t, []*fakeRelease{rel}, []string{"A"})
			var src *deliveredSource
			h.engine.wrap = func(_ string, opened core.MediaSource) core.MediaSource {
				src = &deliveredSource{fakeSource: opened.(*fakeSource)}
				return src
			}
			ps := h.prepare(owner, movieKey, "viewer")
			g := h.m.lookup(ps.ID).current()
			if c.setup != nil {
				c.setup(g)
			}
			g.sess.caps.Download = c.download
			input := h.m.urlFor(g)
			if c.content != nil && !c.direct {
				if _, ok := h.m.ZeroSeekInput(t.Context(), input); !ok {
					t.Fatal("no indexed input")
				}
			}
			if c.query == "preview" {
				url, _, release, err := h.m.scopedBackgroundInput(t.Context(), input, nil, 0, previewReadBudget, false, false, false)
				if err != nil {
					t.Fatal(err)
				}
				defer release()
				input = url
			} else {
				input += c.query
			}
			if early := src.take(); early != nil {
				t.Fatalf("told of %v before anybody watches", early)
			}
			reads := len(src.readSpans())
			r := httptest.NewRequest(http.MethodGet, input, nil)
			if c.end > 0 {
				r.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", c.start, c.end-1))
			}
			r.SetPathValue("session", ps.ID)
			r.SetPathValue("token", g.token)
			if c.request != nil {
				r = c.request(r)
			}
			var w http.ResponseWriter = httptest.NewRecorder()
			if c.room != 0 {
				w = &fullClient{httptest.NewRecorder(), max(0, c.room)}
			}
			if c.direct {
				// The client's write sample must be complete before cache promotion.
				r = r.WithContext(context.WithValue(r.Context(), directBitrateRestartKey{}, true))
				var delivered int64
				src.onDelivery = func(n int64) {
					delivered += n
					g.sess.speedMu.Lock()
					defer g.sess.speedMu.Unlock()
					var measured int64
					for _, b := range g.sess.clientWrites.bytes {
						measured += b
					}
					if measured < delivered {
						t.Errorf("told of %d bytes with only %d measured", delivered, measured)
					}
				}
				h.m.ServeRange(w, r, ps.ID)
			} else {
				h.m.serveLoopback(w, r)
			}
			if got := src.take(); !slices.Equal(got, c.want) {
				t.Errorf("told of %v, want %v", got, c.want)
			}
			if len(src.readSpans()) == reads {
				t.Error("the title was not read at all")
			}
		})
	}
}
