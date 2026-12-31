package playback

import (
	"context"
	"runtime/debug"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Previews from bytes that playback has already brought here, or from a local
// file (preview_own.go). Nothing in this file can reach the title's service:
// every read goes through core.HeldReaderAt.

// heldSource is where held reads of this generation go, or nil.
func (m *Manager) heldSource(g *generation) core.HeldReaderAt {
	film := g.from()
	if _, local := film.(core.LocalFileSource); local {
		if g.own.key.Load() == nil || !g.ownPreviewable() {
			return nil
		}
		return ownFile{m, g, g.src.Size()}
	}
	src, _ := film.(core.HeldReaderAt)
	return src
}

// HeldParts is a number that changes when more of a title gets here.
func (m *Manager) HeldParts(input string) int {
	g := m.generationFor(input)
	if g == nil || !g.acquire() {
		return 0
	}
	defer g.release()
	if src := m.heldSource(g); src != nil {
		return src.HeldParts()
	}
	return 0
}

// HeldPreviews returns the question whether the frame for a time (title time)
// can be made from what is here, or nil when no frame of the title can be. It
// asks indexes only and reads nothing. busy: a preview somebody asked for is
// reading the title's setup, or local files rest, so nil says nothing about
// the title.
func (m *Manager) HeldPreviews(input string) (has func(at time.Duration) bool, busy bool) {
	g := m.generationFor(input)
	if g == nil || !g.acquire() {
		return nil, false
	}
	defer g.release()
	src, index := m.heldSource(g), g.previewIndex()
	if _, own := src.(ownFile); own && (m.ownPreviewReading.Load() || m.ownResting() > ownShortRest) || !own && m.previewAheadReading.Load() {
		return nil, true
	}
	if src == nil || len(index.points) == 0 {
		return nil, false
	}
	if here, busy := g.heldPreviewHead(src, index); !here {
		return nil, busy
	}
	return func(at time.Duration) bool {
		off, length, ok := g.heldSpan(index, at)
		if !ok || !g.acquire() {
			return false
		}
		defer g.release()
		return src.HeldFrom(off, length) >= length
	}, false
}

// heldSpan is what a frame ahead of time is made from. An MP4 with a sync
// sample table says how long the frame is. Otherwise try the first MiB
// until the container tells us this particular frame needs more.
func (g *generation) heldSpan(x previewIndex, at time.Duration) (off, length int64, ok bool) {
	point, end, ok := x.at(at)
	if !ok {
		return 0, 0, false
	}
	if x.source == core.KeyframeIndexMP4STSS {
		return point.Offset, int64(point.SampleSize), point.SampleSize > 0 && int64(point.SampleSize) <= previewSpanLimit
	}
	if kept := g.own.passing.span(point.Offset); kept != nil {
		return point.Offset, int64(len(kept)), true
	}
	g.preview.mu.Lock()
	length = max(previewSpanFirst, g.preview.held[point.Offset])
	g.preview.mu.Unlock()
	return point.Offset, min(end-point.Offset, previewReadBudget, length), true
}

// heldPreviewHead reports whether the decoder setup is known, or all here. It
// does not wait for a preview that is reading it: busy.
func (g *generation) heldPreviewHead(src core.HeldReaderAt, index previewIndex) (here, busy bool) {
	switch index.source {
	case core.KeyframeIndexMP4STSS:
		return true, false // the title's own headers
	case core.KeyframeIndexMKVCues, core.KeyframeIndexMP4SIDX:
	default:
		return false, false
	}
	if g.preview.isOdd() {
		return false, false
	}
	if !g.preview.headMu.TryLock() {
		return false, true
	}
	g.preview.headMu.Unlock()
	limit := min(index.points[0].Offset, indexedHeaderLimit)
	return g.preview.head.Load() != nil || src.HeldFrom(0, limit) >= limit, false
}

// HeldPreviewInput offers the indexed keyframe at or before at (title time)
// from what is here. For an MP4 with a sync sample table that is the title's
// file with only this sample in it, for the others a file of its own, as from
// IndexedPreviewInput. It returns core.ErrNotAvailable when a part is missing.
func (m *Manager) HeldPreviewInput(ctx context.Context, input string, at time.Duration) (url string, release func(), err error) {
	g := m.generationFor(input)
	if g == nil || !g.acquire() {
		return "", nil, core.ErrNotAvailable
	}
	defer g.release()
	reading, cancel := context.WithCancel(ctx)
	defer cancel()
	if g.ctx != nil {
		defer context.AfterFunc(g.ctx, cancel)()
	}
	index := g.previewIndex()
	off, length, ok := g.heldSpan(index, at)
	if !ok {
		return "", nil, core.ErrNotAvailable
	}
	g.ownReadFor(off)
	defer func() { g.ownReadDone(err) }()
	if index.source == core.KeyframeIndexMP4STSS {
		sample, err := m.readHeldSpan(reading, g, off, length)
		if err != nil {
			return "", nil, err
		}
		url, _, release, err := m.scopedBackgroundInput(ctx, input, sample, off, previewReadBudget, false, false, false)
		return url, release, err
	}
	clip, err := m.heldPreviewClip(reading, g, index, at)
	if err != nil {
		return "", nil, err
	}
	return m.newPreviewInput(ctx, input, clip)
}

// heldPreviewClip is previewClip for a frame nobody has asked for. What it
// finds out stays with it: these frames come from around the viewer, and an
// estimate made from them would be wrong for the rest of the title.
func (m *Manager) heldPreviewClip(ctx context.Context, g *generation, index previewIndex, at time.Duration) (clip []byte, err error) {
	point, end, _ := index.at(at)
	off, length, ok := g.heldSpan(index, at)
	if !ok || g.preview.isOdd() {
		return nil, core.ErrNotAvailable
	}
	defer func() {
		// As in readPreviewClip: the bytes come from strangers.
		if cause := recover(); cause != nil {
			m.log.Error("seek preview layout panicked", "session", g.sess.id, "offset", off, "panic", cause, "stack", string(debug.Stack()))
			clip, err = nil, errPreviewLayout
		}
	}()
	head, err := m.heldPreviewSetup(ctx, g, index)
	if err != nil {
		return nil, err
	}
	data, err := m.readHeldSpan(ctx, g, off, length)
	if err != nil {
		return nil, err
	}
	clip, need, err := head.clip(data, point.Time)
	if clip != nil || err != nil {
		return clip, err
	}
	limit := min(end-off, previewReadBudget)
	if length >= limit || need.end > limit {
		return nil, core.ErrNotAvailable
	}
	// An incomplete element header may not yet identify the end. In
	// that case use the rest of the bounded span on the second read.
	if need.exact {
		limit = need.end
	}
	// Remember only the length, never the bytes. A missing tail now
	// makes HeldPreviews say no, so the mark stays eligible for later.
	g.preview.mu.Lock()
	if g.preview.held == nil {
		g.preview.held = make(map[int64]int64)
	}
	if len(g.preview.held) < core.TrickplayMaxCells {
		g.preview.held[off] = limit
	}
	g.preview.mu.Unlock()
	src := m.heldSource(g)
	if src == nil || src.HeldFrom(off+length, limit-length) < limit-length {
		return nil, core.ErrNotAvailable
	}
	more, err := m.readHeldSpan(ctx, g, off+length, limit-length)
	if err != nil {
		return nil, err
	}
	clip, _, err = head.clip(append(data, more...), point.Time)
	if clip == nil && err == nil {
		err = core.ErrNotAvailable
	}
	return clip, err
}

// Read speculative headers without the lock used by interactive scrubs.
func (m *Manager) heldPreviewSetup(ctx context.Context, g *generation, index previewIndex) (*previewHead, error) {
	if head := g.preview.head.Load(); head != nil {
		return head, nil
	}
	head, err := g.readPreviewSetup(ctx, index.points[0].Offset, index.source == core.KeyframeIndexMP4SIDX, m.readHeldSpan)
	if err != nil {
		return nil, err
	}
	if !g.preview.headMu.TryLock() {
		return nil, core.ErrNotAvailable
	}
	defer g.preview.headMu.Unlock()
	if existing := g.preview.head.Load(); existing != nil {
		return existing, nil
	}
	g.preview.head.Store(head)
	return head, nil
}

func (m *Manager) readHeldSpan(ctx context.Context, g *generation, off, length int64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	src := m.heldSource(g)
	if own, ok := src.(ownFile); ok {
		return own.read(ctx, off, length)
	}
	if src == nil || !m.previewAheadReading.CompareAndSwap(false, true) {
		return nil, core.ErrNotAvailable
	}
	if !g.acquire() {
		m.previewAheadReading.Store(false)
		return nil, core.ErrNotAvailable
	}

	type result struct {
		data []byte
		err  error
	}
	done := make(chan result, 1)
	go func() {
		var out result
		defer func() {
			if recover() != nil {
				out = result{err: errPreviewLayout}
			}
			g.release()
			m.previewAheadReading.Store(false)
			done <- out
		}()
		buf := make([]byte, length)
		n, err := src.ReadHeldAtContext(ctx, buf, off)
		out = result{buf[:n], err}
	}()
	// The disk call may not honor cancellation. Its private buffer and
	// reference stay with it, and it keeps the single read place.
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case out := <-done:
		return out.data, out.err
	}
}
