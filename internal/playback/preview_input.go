package playback

import (
	"context"
	"crypto/rand"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// One seek may need the container headers and index as well as the selected
// video packet. This byte budget applies across all FFmpeg range requests.
const previewReadBudget = 8 << 20

type indexedPreviewReadKey struct{}

type previewInput struct {
	ctx       context.Context
	path      string
	header    []byte
	cluster   int64
	remaining atomic.Int64
	reserved  atomic.Int64
}

// PreviewInput issues a bounded, expiring reader for a current loopback URL.
func (m *Manager) PreviewInput(ctx context.Context, input string) (string, func(), error) {
	return m.newPreviewInput(ctx, input, nil, 0)
}

// IndexedPreviewInput skips container discovery and tail reads for Matroska
// cues while preserving preview priority and the scoped byte budget.
func (m *Manager) IndexedPreviewInput(ctx context.Context, input string, at time.Duration) (string, func(), error) {
	g := m.generationFor(input)
	if g == nil || !g.acquire() {
		return "", nil, core.ErrNotAvailable
	}
	defer g.release()
	if g.infoSnapshot().KeyframesSource != core.KeyframeIndexMKVCues {
		return "", nil, core.ErrNotAvailable
	}
	started := time.Now()
	tm := g.timeMapSnapshot()
	point, ok := indexedClusterAt(tm, at)
	if !ok {
		return "", nil, core.ErrNotAvailable
	}
	lookup := time.Since(started)
	header := g.matroskaProjectionHeader(ctx, tm.Points[0].Offset)
	m.log.Debug("indexed seek preview prepared", "session", g.sess.id, "at", at, "offset", point.Offset, "cueLookup", lookup, "headerReady", time.Since(started)-lookup, "headerBytes", len(header))
	if len(header) == 0 || int64(len(header)) > point.Offset {
		return "", nil, core.ErrNotAvailable
	}
	return m.newPreviewInput(ctx, input, header, point.Offset)
}

func (m *Manager) newPreviewInput(ctx context.Context, input string, header []byte, cluster int64) (string, func(), error) {
	path, ok := strings.CutPrefix(input, m.baseURL)
	if !ok || !strings.HasPrefix(path, "/src/") || strings.ContainsAny(path, "?#") {
		return "", nil, core.ErrNotAvailable
	}
	token := rand.Text()
	job := &previewInput{ctx: ctx, path: path, header: header, cluster: cluster}
	job.remaining.Store(previewReadBudget)
	m.previewInputs.Store(token, job)
	return input + "?background=1&preview=" + token, func() {
		m.previewInputs.Delete(token)
	}, nil
}

func (m *Manager) previewRead(r *http.Request) (*previewInput, bool) {
	token := r.URL.Query().Get("preview")
	if token == "" {
		return nil, true
	}
	value, ok := m.previewInputs.Load(token)
	if !ok {
		return nil, false
	}
	job := value.(*previewInput)
	return job, job.ctx.Err() == nil && r.URL.Path == job.path
}

func (p *previewInput) reserve(want int64) (int64, func()) {
	for {
		reserved := p.reserved.Load()
		n := min(want, max(0, p.remaining.Load()-reserved))
		if p.reserved.CompareAndSwap(reserved, reserved+n) {
			return n, func() { p.reserved.Add(-n) }
		}
	}
}

// PreviewPlaybackBusy protects sources while an opening is in flight or has
// yet to deliver its first meaningful bytes.
func (m *Manager) PreviewPlaybackBusy() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pendingN > 0 {
		return true
	}
	now := m.now()
	for _, session := range m.sessions {
		if !session.closed && now.Sub(session.startedAt) < 8*time.Second && session.bytes.Load() == 0 {
			return true
		}
	}
	return false
}
