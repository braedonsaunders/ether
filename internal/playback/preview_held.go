package playback

import (
	"context"
	"errors"
	"runtime/debug"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Previews from bytes that playback has already brought here. Nothing in this
// file can reach the title's service: every read goes through
// core.HeldReaderAt.

// HeldPreviews returns the question whether the frame for a title time can be
// made from what is here, or nil when no frame of this title can be. A frame
// counts as here when everything up to the next indexed point is, as far as a
// preview reads at all: how long a frame is stands only in its bytes.
func (m *Manager) HeldPreviews(input string) func(at time.Duration) bool {
	g := m.generationFor(input)
	if g == nil || !g.acquire() {
		return nil
	}
	defer g.release()
	src, ok := g.src.(core.HeldReaderAt)
	info, tm := g.infoSnapshot(), g.timeMapSnapshot()
	if !ok || len(tm.Points) == 0 {
		return nil
	}
	switch info.KeyframesSource {
	case core.KeyframeIndexMP4STSS:
	case core.KeyframeIndexMKVCues, core.KeyframeIndexMP4SIDX:
		if !m.heldPreviewHead(g, tm.Points[0].Offset, info.KeyframesSource == core.KeyframeIndexMP4SIDX) {
			return nil
		}
	default:
		return nil
	}
	var start time.Duration
	if info.FormatStartTime != nil {
		start = *info.FormatStartTime
	}
	size := g.src.Size()
	return func(at time.Duration) bool {
		index := previewPointAt(tm.Points, at+start)
		if index < 0 {
			return false
		}
		point := tm.Points[index]
		length := int64(point.SampleSize)
		if info.KeyframesSource != core.KeyframeIndexMP4STSS {
			end := size
			if index+1 < len(tm.Points) {
				end = min(end, tm.Points[index+1].Offset)
			}
			length = min(end-point.Offset, previewReadBudget)
		} else if length > previewSpanLimit {
			return false
		}
		if point.Offset <= 0 || length <= 0 || !g.acquire() {
			return false
		}
		defer g.release()
		return src.HeldFrom(point.Offset, length) >= length
	}
}

// heldPreviewHead reports whether the decoder setup is known, or can be had
// from what is here. It does not wait for a preview that is reading it.
func (m *Manager) heldPreviewHead(g *generation, first int64, mp4 bool) (known bool) {
	if g.preview.isOdd() || !g.preview.headMu.TryLock() {
		return false
	}
	defer g.preview.headMu.Unlock()
	defer func() {
		// As in readPreviewClip: the bytes come from strangers.
		if cause := recover(); cause != nil {
			m.log.Error("seek preview setup panicked", "session", g.sess.id, "panic", cause, "stack", string(debug.Stack()))
			g.preview.noteOdd()
			known = false
		}
	}()
	ctx := g.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	head, err := g.previewHeadLocked(ctx, first, mp4, readHeldSpan)
	if errors.Is(err, errPreviewLayout) {
		g.preview.noteOdd()
	}
	return head != nil
}

// HeldPreviewInput offers the indexed keyframe at or before at (title time)
// from what is here. For an MP4 with a sync sample table that is the title's
// file with only this sample in it, for the others a file of its own, as from
// IndexedPreviewInput. It returns core.ErrNotAvailable when a part is missing.
func (m *Manager) HeldPreviewInput(ctx context.Context, input string, at time.Duration) (string, func(), error) {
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
	if info := g.infoSnapshot(); info.KeyframesSource == core.KeyframeIndexMP4STSS {
		if info.FormatStartTime != nil {
			at += *info.FormatStartTime
		}
		points := g.timeMapSnapshot().Points
		index := previewPointAt(points, at)
		if index < 0 || points[index].Offset <= 0 || points[index].SampleSize == 0 || points[index].SampleSize > previewSpanLimit {
			return "", nil, core.ErrNotAvailable
		}
		sample, err := readHeldSpan(reading, g, points[index].Offset, int64(points[index].SampleSize))
		if err != nil {
			return "", nil, err
		}
		url, _, release, err := m.scopedBackgroundInput(ctx, input, sample, points[index].Offset, previewReadBudget, false, false, false)
		return url, release, err
	}
	clip, err := m.previewClipFrom(reading, g, at, readHeldSpan)
	if err != nil {
		return "", nil, err
	}
	return m.newPreviewInput(ctx, input, clip)
}

func readHeldSpan(ctx context.Context, g *generation, off, length int64) ([]byte, error) {
	src, ok := g.src.(core.HeldReaderAt)
	if !ok {
		return nil, core.ErrNotAvailable
	}
	buf := make([]byte, length)
	n, err := src.ReadHeldAtContext(ctx, buf, off)
	return buf[:n], err
}
