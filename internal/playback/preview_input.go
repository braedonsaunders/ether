package playback

import (
	"context"
	"crypto/rand"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// One seek may need the container headers and index as well as the selected
// video packet. This byte budget applies across all FFmpeg range requests.
const previewReadBudget = 8 << 20

// Local seeks can decode from the previous keyframe to the requested time.
const localPreviewReadBudget = 64 << 20

type indexedPreviewReadKey struct{}

type previewInput struct {
	ctx               context.Context
	path              string
	clip              []byte // a whole file in memory instead of a view of the source
	clipAt            int64  // when set, clip is only the part of the title's file from here on
	subtitle          bool
	local             bool
	transportSubtitle bool
	remaining         atomic.Int64
	reserved          atomic.Int64
	exhausted         atomic.Bool
}

// PreviewInput issues a bounded, expiring reader for a current loopback URL.
func (m *Manager) PreviewInput(ctx context.Context, input string) (string, func(), error) {
	if m.LocalPreviewLifetime(input) != nil {
		url, _, release, err := m.scopedBackgroundInput(ctx, input, nil, 0, localPreviewReadBudget, true, false, false)
		return url, release, err
	}
	return m.newPreviewInput(ctx, input, nil)
}

// PreviewSourceVersion identifies the current source and index without
// copying the playback snapshot. The URL changes with the source generation,
// and the counter changes when a late probe or index replaces media info.
func (m *Manager) PreviewSourceVersion(id string) (string, uint64) {
	if s := m.lookup(id); s != nil {
		if g := s.current(); g != nil {
			return m.urlFor(g), g.previewMediaVersion.Load()
		}
	}
	return "", 0
}

// LocalPreviewLifetime ties independent file seeks to the open generation.
func (m *Manager) LocalPreviewLifetime(input string) context.Context {
	g := m.generationFor(input)
	if g != nil {
		if _, ok := g.from().(core.LocalFileSource); ok {
			return g.ctx
		}
	}
	return nil
}

// StoredPreviewLifetime ends with a play of a film in the owner's folders, also
// one that is read from the web address of its folder. Another program may have
// stored previews for it.
func (m *Manager) StoredPreviewLifetime(input string) context.Context {
	if g := m.generationFor(input); g != nil && core.ReadsAddress(g.src) {
		return g.ctx
	}
	return m.LocalPreviewLifetime(input)
}

// IndexedPreviewInput reads the indexed keyframe at or before at (title time)
// and offers it as a file of its own, so FFmpeg needs neither the container's
// headers nor a seek in the source. Titles without such an index, and frames
// this cannot take out, return core.ErrNotAvailable or a layout error; the
// caller then uses PreviewInput. context.Canceled with a live ctx means that
// the source is gone.
func (m *Manager) IndexedPreviewInput(ctx context.Context, input string, at time.Duration) (string, func(), error) {
	g := m.generationFor(input)
	if g == nil || !g.acquire() {
		return "", nil, core.ErrNotAvailable
	}
	defer g.release()
	// The read ends with the source, not only with the request.
	reading, cancel := context.WithCancel(ctx)
	defer cancel()
	if g.ctx != nil {
		defer context.AfterFunc(g.ctx, cancel)()
	}
	clip, err := m.previewClip(reading, g, at)
	if err != nil {
		return "", nil, err
	}
	return m.newPreviewInput(ctx, input, clip)
}

// ImageSubtitleInput grants FFmpeg a bounded, low-priority read of the exact
// source URL captured by the session. finish reports whether the budget ran out.
func (m *Manager) ImageSubtitleInput(ctx context.Context, input string) (string, func() bool, error) {
	var budget int64 = 256 << 20
	g := m.generationFor(input)
	transport := g != nil && g.infoSnapshot().Container == "mpegts"
	if transport {
		// The demuxer walks up to a minute of interleaved packets. A UHD
		// Blu-ray transport stream can spend most of a GiB on that span.
		budget = 1152 << 20
	}
	url, job, release, err := m.scopedBackgroundInput(ctx, input, nil, 0, budget, false, true, transport)
	if err != nil {
		return "", nil, err
	}
	return url, func() bool {
		release()
		return !job.exhausted.Load() && job.remaining.Load() > 0
	}, nil
}

func (m *Manager) newPreviewInput(ctx context.Context, input string, clip []byte) (string, func(), error) {
	url, _, release, err := m.scopedBackgroundInput(ctx, input, clip, 0, previewReadBudget, false, false, false)
	return url, release, err
}

func (m *Manager) scopedBackgroundInput(ctx context.Context, input string, clip []byte, clipAt, budget int64, local, subtitle, transportSubtitle bool) (string, *previewInput, func(), error) {
	path, ok := strings.CutPrefix(input, m.baseURL)
	if !ok || !strings.HasPrefix(path, "/src/") || strings.ContainsAny(path, "?#") {
		return "", nil, nil, core.ErrNotAvailable
	}
	token := rand.Text()
	ctx, cancel := context.WithCancel(ctx)
	job := &previewInput{ctx: ctx, path: path, clip: clip, clipAt: clipAt, local: local, subtitle: subtitle, transportSubtitle: transportSubtitle}
	job.remaining.Store(budget)
	m.previewInputs.Store(token, job)
	return input + "?background=1&preview=" + token, job, func() {
		m.previewInputs.Delete(token)
		cancel()
	}, nil
}

type scopedReadBudgetWriter struct {
	io.Writer
	job *previewInput
}

func (w scopedReadBudgetWriter) Write(p []byte) (int, error) {
	// A demuxer can open a new range before the old response closes.
	// Reserve only this chunk so an open-ended range leaves room to seek.
	var allowed int64
	for {
		remaining := w.job.remaining.Load()
		allowed = min(remaining, int64(len(p)))
		if w.job.remaining.CompareAndSwap(remaining, remaining-allowed) {
			break
		}
	}
	if allowed < int64(len(p)) {
		w.job.exhausted.Store(true)
	}
	if allowed == 0 {
		return 0, io.ErrUnexpectedEOF
	}
	n, err := w.Writer.Write(p[:allowed])
	w.job.remaining.Add(allowed - int64(n))
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	return n, err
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

// PreviewAheadPlaybackBusy is stricter than the admission for previews a
// viewer requests. Speculative work waits for the first delivered picture
// and yields again while a play refills its buffer.
func (m *Manager) PreviewAheadPlaybackBusy() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.previewAheadPlaybackBusyLocked()
}

func (m *Manager) previewAheadPlaybackBusyLocked() bool {
	if m.pendingN != 0 || m.pendingVersionSwitches != 0 || m.closed || m.draining {
		return true
	}
	now := m.now()
	for _, s := range m.sessions {
		s.mu.Lock()
		active := !s.closed && !s.preparedOnly && !s.stoppedBySurface && s.stopAt.IsZero() &&
			s.viewerState != "paused" && s.viewerState != "stopped"
		busy := active && (!s.startupMediaDeliveredLocked() || s.viewerState == "buffering" ||
			s.exp.stalled || s.exp.loading(now, s.viewerPosition) || now.Before(s.directFillUntil))
		s.mu.Unlock()
		if busy {
			return true
		}
	}
	return false
}

type previewAheadWatch struct{ cancel context.CancelFunc }

// WatchPreviewAhead ends speculative preview work as soon as a play reserves
// its opening. It does not participate in admission for requested previews.
func (m *Manager) WatchPreviewAhead(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	watch := &previewAheadWatch{cancel: cancel}
	m.mu.Lock()
	m.cancelPreviewAheadLocked()
	m.previewAheadWatch = watch
	if m.previewAheadPlaybackBusyLocked() {
		cancel()
	}
	m.mu.Unlock()
	return ctx, func() {
		cancel()
		m.mu.Lock()
		if m.previewAheadWatch == watch {
			m.previewAheadWatch = nil
		}
		m.mu.Unlock()
	}
}

func (m *Manager) cancelPreviewAheadLocked() {
	if watch := m.previewAheadWatch; watch != nil {
		watch.cancel()
	}
}
