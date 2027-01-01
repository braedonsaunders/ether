package playback

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math"
	"runtime/debug"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
)

// The container index says where a seek preview's frame starts, not how long
// it is. One read from there covers most frames whole. The end of the frame
// stands in those bytes, so a read that was too short is completed by exactly
// one more, and FFmpeg gets a small file with just that frame from memory.
const (
	previewSpanFirst   = 1 << 20 // until the title has shown what its frames need
	previewSpanLimit   = 4 << 20 // longest first read, and longest single read of a known frame
	previewSpanSamples = 32
	previewSpanSettled = 4 // frames before the title's own sizes count alone
	previewSpanTries   = 2 // frames before a title that gave none is left alone
)

// errPreviewLayout marks a container this reader does not take apart.
// FFmpeg's own seek handles those.
var errPreviewLayout = errors.New("unsupported seek preview layout")

// singleReadKey makes copyRange ask the source for a whole range at once.
type singleReadKey struct{}

type previewSpans struct {
	setup  mp4Setup
	headMu sync.Mutex // serializes foreground header reads and publication
	head   atomic.Pointer[previewHead]

	mu    sync.Mutex
	held  map[int64]int64 // longer reads by keyframe offset, for held previews alone
	sizes []int64         // the latest reads that would have covered a frame
	odd   int             // frames that could not be taken out, until one can
}

// previewHead is what a decoder needs before any frame of the title.
type previewHead struct {
	raw   []byte
	track uint64
	scale uint64 // Matroska: nanoseconds in one tick
	mp4   bool
	size  uint32 // MP4: the track's default sample size and flags
	flags uint32
}

// previewNeed tells how far from the indexed offset the source has to be read.
type previewNeed struct {
	end   int64
	exact bool // end is the end of the frame, not just a place on the way to it
}

func (p *previewSpans) guess() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.sizes) == 0 {
		return previewSpanFirst
	}
	sizes := slices.Sorted(slices.Values(p.sizes))
	guess := sizes[len(sizes)/2] * 5 / 4
	if len(sizes) < previewSpanSettled {
		guess = max(guess, previewSpanFirst)
	}
	return min(guess, previewSpanLimit)
}

func (p *previewSpans) note(size int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.sizes) == previewSpanSamples {
		p.sizes = slices.Delete(p.sizes, 0, 1)
	}
	p.sizes = append(p.sizes, size)
	p.odd = 0
}

// noteOdd counts towards leaving the title to FFmpeg's own seeks. One damaged
// place does not decide that, and once a frame has worked nothing does.
func (p *previewSpans) noteOdd() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.sizes) == 0 {
		p.odd++
	}
}

func (p *previewSpans) isOdd() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.odd >= previewSpanTries
}

// previewIndex is where the keyframes of a title are.
type previewIndex struct {
	source core.KeyframeIndexSource
	points []IndexPoint
	start  time.Duration // index times count from the container's zero
	size   int64
	length time.Duration
}

func (g *generation) previewIndex() previewIndex {
	// The generation replaces the whole index. Keep a read-only view so
	// even repeated checks for missing frames never copy it.
	size := g.src.Size()
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.previewIndexLocked(size)
}

func (g *generation) previewIndexLocked(size int64) previewIndex {
	index := previewIndex{source: g.info.KeyframesSource, points: g.tmap.Points, size: size, length: g.info.Duration}
	if g.info.FormatStartTime != nil {
		index.start = *g.info.FormatStartTime
	}
	return index
}

// at returns the keyframe at or before at (title time) and the offset of the
// next one. A stored index that does not fit the file has neither.
func (x previewIndex) at(at time.Duration) (point IndexPoint, end int64, ok bool) {
	i := previewPointAt(x.points, at+x.start)
	if i < 0 || x.points[i].Offset <= 0 {
		return point, 0, false
	}
	point, end = x.points[i], x.size
	if i+1 < len(x.points) {
		end = min(end, x.points[i+1].Offset)
	}
	return point, end, end > point.Offset
}

// previewClip returns a file holding only the indexed keyframe at or before
// at (title time). It reads the source once, or twice when the frame turns
// out to be longer than expected.
func (m *Manager) previewClip(ctx context.Context, g *generation, at time.Duration) ([]byte, error) {
	index := g.previewIndex()
	if index.source != core.KeyframeIndexMP4SIDX && index.source != core.KeyframeIndexMKVCues || g.preview.isOdd() {
		return nil, core.ErrNotAvailable
	}
	point, end, ok := index.at(at)
	if !ok {
		return nil, core.ErrNotAvailable
	}
	clip, err := m.readPreviewClip(ctx, g, point, end, index.points[0].Offset, index.source == core.KeyframeIndexMP4SIDX)
	if errors.Is(err, errPreviewLayout) {
		g.preview.noteOdd()
		m.log.Debug("seek preview frame left to a container seek", "session", g.sess.id, "at", at, "offset", point.Offset)
	}
	return clip, err
}

func (m *Manager) readPreviewClip(ctx context.Context, g *generation, point IndexPoint, end, first int64, mp4 bool) (clip []byte, err error) {
	started := time.Now()
	// The bytes come from strangers. A layout nobody has thought of costs a
	// picture, not the server.
	defer func() {
		if cause := recover(); cause != nil {
			m.log.Error("seek preview layout panicked", "session", g.sess.id, "offset", point.Offset, "panic", cause, "stack", string(debug.Stack()))
			clip, err = nil, errPreviewLayout
		}
	}()
	head, err := m.readPreviewHead(ctx, g, first, mp4)
	if err != nil {
		return nil, err
	}
	limit := min(end-point.Offset, previewReadBudget)
	guess := g.preview.guess()
	need := previewNeed{end: guess}
	blocks := g.res != nil && debrid.IsPayload(g.res.NZB)
	var data []byte
	for reads := 1; reads <= 2; reads++ {
		stop := point.Offset + need.end
		if blocks {
			// The debrid cache fetches whole blocks, so the rest of the last
			// one costs nothing and often holds the end of a longer frame.
			stop += (firstReadAlign - stop%firstReadAlign) % firstReadAlign
		}
		more, readErr := m.readPreviewSpan(ctx, g, point.Offset+int64(len(data)), min(stop-point.Offset, limit)-int64(len(data)))
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		data = append(data, more...)
		clip, need, err = head.clip(data, point.Time)
		if clip == nil && readErr != nil {
			return nil, readErr // what came does not hold the whole frame
		}
		if err != nil {
			return nil, err
		}
		if clip != nil {
			g.preview.note(need.end)
			m.log.Debug("seek preview frame read", "session", g.sess.id, "at", point.Time, "offset", point.Offset, "reads", reads,
				"readBytes", len(data), "neededBytes", need.end, "clipBytes", len(clip), "elapsed", time.Since(started))
			return clip, nil
		}
		if int64(len(data)) >= limit || need.end > limit {
			break
		}
		if !need.exact {
			need.end = max(need.end, int64(len(data))) + guess
		}
	}
	m.log.Debug("seek preview frame is too long for its read", "session", g.sess.id, "offset", point.Offset, "readBytes", len(data), "neededBytes", need.end)
	return nil, core.ErrNotAvailable
}

func previewPointAt(points []IndexPoint, at time.Duration) int {
	index, _ := slices.BinarySearchFunc(points, at, func(p IndexPoint, at time.Duration) int {
		if p.Time > at {
			return 1
		}
		return -1
	})
	return index - 1
}

// readPreviewSpan reads one range at preview priority with a single request
// to the source. With an error it returns what came before it.
func (m *Manager) readPreviewSpan(ctx context.Context, g *generation, off, length int64) ([]byte, error) {
	g.backgroundRequests.Add(1)
	defer g.backgroundRequests.Add(-1)
	var out bytes.Buffer
	out.Grow(int(length))
	_, rerr, werr := m.copyFrom(context.WithValue(ctx, singleReadKey{}, true), &out, g, off, length,
		func(n int) { g.backgroundReadBytes.Add(int64(n)) }, true)
	return out.Bytes(), errors.Join(rerr, werr)
}

func (m *Manager) readPreviewHead(ctx context.Context, g *generation, first int64, mp4 bool) (*previewHead, error) {
	g.preview.headMu.Lock()
	defer g.preview.headMu.Unlock()
	if head := g.preview.head.Load(); head != nil {
		return head, nil
	}
	head, err := g.readPreviewSetup(ctx, first, mp4, m.readPreviewSpan)
	if err == nil {
		g.preview.head.Store(head)
	}
	return head, err
}

func (g *generation) readPreviewSetup(ctx context.Context, first int64, mp4 bool, read func(ctx context.Context, g *generation, off, length int64) ([]byte, error)) (*previewHead, error) {
	limit := min(first, indexedHeaderLimit)
	parse, data := parseMatroskaPreviewHead, []byte(nil)
	if mp4 {
		parse = parseMP4PreviewHead
	} else {
		g.indexedMu.Lock()
		data = slices.Clone(g.indexedHeader)
		g.indexedMu.Unlock()
	}
	var readErr error
	for {
		if len(data) > 0 {
			head, err := parse(data, limit)
			if head != nil {
				return head, nil
			}
			if readErr == nil && err != nil {
				return nil, err
			}
		}
		if readErr != nil {
			return nil, readErr
		}
		have := int64(len(data))
		if have >= limit {
			return nil, errPreviewLayout
		}
		want := limit
		if have < previewSpanFirst {
			want = min(limit, previewSpanFirst)
		}
		var more []byte
		more, readErr = read(ctx, g, have, want-have)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		data = append(data, more...)
	}
}

// clip returns the frame at the start of data as a file of its own. Without
// the whole frame it returns no clip and says how much more is needed.
func (h *previewHead) clip(data []byte, at time.Duration) ([]byte, previewNeed, error) {
	frame, need, err := h.frame(data, at)
	if err != nil || frame.end == 0 {
		return nil, need, err
	}
	if h.mp4 {
		return slices.Concat(h.raw, data[frame.start:frame.end]), need, nil
	}
	// The clip's only frame stands at time zero.
	body := int64(3) + frame.end - frame.start
	clip := make([]byte, 0, int64(len(h.raw))+12+body)
	clip = append(clip, h.raw...)
	clip = binary.BigEndian.AppendUint32(clip, ebmlIDCluster)
	clip = binary.BigEndian.AppendUint64(clip, 1<<56|uint64(body))
	clip = append(clip, 0xe7, 0x81, 0)
	stamp := frame.stamp + int64(len(clip)) - frame.start
	clip = append(clip, data[frame.start:frame.end]...)
	clip[stamp], clip[stamp+1] = 0, 0
	return clip, need, nil
}

// previewFrame is where a frame stands in the data, for Matroska with its
// time. It is empty while a part is missing.
type previewFrame struct{ start, end, stamp int64 }

func (h *previewHead) frame(data []byte, at time.Duration) (previewFrame, previewNeed, error) {
	if h.mp4 {
		return h.mp4Frame(data)
	}
	return h.matroskaFrame(data, at)
}

// previewElementAt reads an element header. ok is false when data ends first.
func previewElementAt(data []byte, pos, end int64) (e ebmlElement, ok bool, err error) {
	if pos >= int64(len(data)) {
		return e, false, nil
	}
	e, err = parseEBMLElement(data[pos:], pos, end)
	if err != nil {
		if int64(len(data))-pos < 12 {
			return e, false, nil
		}
		return e, false, errPreviewLayout
	}
	return e, true, nil
}

// previewHeadChildren is far more than an element of a real header has.
const previewHeadChildren = 10000

// parseMatroskaPreviewHead keeps the decoder setup and leaves out what lies
// around it, such as attached fonts. A nil head means data is too short. What
// lies beyond limit is not looked for.
func parseMatroskaPreviewHead(data []byte, limit int64) (*previewHead, error) {
	var ebmlHead, info, tracks []byte
	head := &previewHead{scale: 1000000}
	segment := false
	for pos := int64(0); info == nil || tracks == nil; {
		e, ok, err := previewElementAt(data, pos, math.MaxInt64)
		if !ok {
			return nil, err
		}
		if e.id == ebmlIDSegment && !segment {
			segment = true
			pos = e.start
			continue
		}
		if e.id == ebmlIDCluster || e.end > limit {
			return nil, errPreviewLayout
		}
		whole := e.id == 0x1a45dfa3 || e.id == ebmlIDInfo || e.id == ebmlIDTracks
		if whole {
			if e.end > int64(len(data)) {
				return nil, nil
			}
			children, err := ebmlChildrenUpTo(data[e.start:e.end], previewHeadChildren)
			if err != nil {
				return nil, errPreviewLayout
			}
			switch e.id {
			case ebmlIDInfo:
				info = data[pos:e.end]
				for _, c := range children {
					if c.id == 0x2ad7b1 {
						head.scale = ebmlUint(c.b)
					}
				}
			case ebmlIDTracks:
				tracks = data[pos:e.end]
				for _, c := range children {
					if c.id == 0xae && head.track == 0 {
						head.track = matroskaVideoTrack(c.b)
					}
				}
			default:
				ebmlHead = data[pos:e.end]
			}
		}
		pos = e.end
	}
	if ebmlHead == nil || !segment || head.track == 0 || head.scale == 0 || head.scale > math.MaxInt64 {
		return nil, errPreviewLayout
	}
	open := []byte{0x18, 0x53, 0x80, 0x67, 0x01, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
	head.raw = bytes.Join([][]byte{ebmlHead, open, info, tracks}, nil)
	return head, nil
}

// matroskaVideoTrack returns the number of a video track, or zero.
func matroskaVideoTrack(entry []byte) uint64 {
	fields, _ := ebmlChildrenUpTo(entry, previewHeadChildren)
	var number, kind uint64
	for _, f := range fields {
		switch f.id {
		case 0xd7:
			number = ebmlUint(f.b)
		case 0x83:
			kind = ebmlUint(f.b)
		}
	}
	if kind != 1 {
		return 0
	}
	return number
}

// matroskaFrame looks through the cluster at the start of data for the cue's
// keyframe. Audio and other pictures of the cluster can stand before it.
func (h *previewHead) matroskaFrame(data []byte, at time.Duration) (previewFrame, previewNeed, error) {
	cluster, ok, err := previewElementAt(data, 0, math.MaxInt64)
	if err != nil || ok && cluster.id != ebmlIDCluster {
		return previewFrame{}, previewNeed{}, errPreviewLayout
	}
	if !ok {
		return previewFrame{}, previewNeed{}, nil
	}
	have := int64(len(data))
	var base uint64
	for pos := cluster.start; pos < cluster.end; {
		e, ok, err := previewElementAt(data, pos, cluster.end)
		if !ok {
			return previewFrame{}, previewNeed{end: pos}, err
		}
		block := e
		reference := false
		switch e.id {
		case ebmlIDCluster, ebmlIDCues:
			return previewFrame{}, previewNeed{}, errPreviewLayout // the end of a cluster without a size
		case 0xe7: // Timestamp
			if e.end > have {
				return previewFrame{}, previewNeed{end: e.end}, nil
			}
			base = ebmlUint(data[e.start:e.end])
			pos = e.end
			continue
		case 0xa3: // SimpleBlock
		case 0xa0: // BlockGroup
			if block, reference, ok, err = matroskaGroupBlock(data, e); !ok {
				return previewFrame{}, previewNeed{end: pos}, err
			}
		default:
			pos = e.end
			continue
		}
		// A block starts with its track number, time and flags.
		if have < min(block.start+11, block.end) {
			return previewFrame{}, previewNeed{end: pos}, nil
		}
		track, n, err := vint(data[block.start:], false)
		if err != nil || block.end-block.start < int64(n)+4 {
			return previewFrame{}, previewNeed{}, errPreviewLayout
		}
		stamp := block.start + int64(n)
		ticks := int64(base) + int64(int16(binary.BigEndian.Uint16(data[stamp:])))
		key := !reference
		if e.id == 0xa3 {
			key = data[stamp+2]&0x80 != 0
		}
		if track != h.track || !key || ticks < int64(at)/int64(h.scale) {
			pos = e.end
			continue
		}
		if e.end > have {
			return previewFrame{}, previewNeed{end: e.end, exact: true}, nil
		}
		return previewFrame{pos, e.end, stamp}, previewNeed{end: e.end, exact: true}, nil
	}
	return previewFrame{}, previewNeed{}, errPreviewLayout
}

// matroskaGroupBlock finds the block of a group and whether it refers to
// another frame. References follow the block, so there is no answer before
// every child's header is there.
func matroskaGroupBlock(data []byte, group ebmlElement) (block ebmlElement, reference, ok bool, err error) {
	for pos := group.start; pos < group.end; {
		e, there, err := previewElementAt(data, pos, group.end)
		if !there {
			return ebmlElement{}, false, false, err
		}
		switch e.id {
		case 0xa1:
			block, ok = e, true
		case 0xfb:
			reference = true
		}
		pos = e.end
	}
	if !ok {
		err = errPreviewLayout
	}
	return block, reference, ok, err
}

// previewBoxAt reads an MP4 box header. ok is false when data ends first.
func previewBoxAt(data []byte, pos int64) (kind string, start, end int64, ok bool, err error) {
	have := int64(len(data)) - pos
	if have < 8 {
		return "", 0, 0, false, nil
	}
	size, head := uint64(binary.BigEndian.Uint32(data[pos:])), uint64(8)
	if size == 1 {
		if have < 16 {
			return "", 0, 0, false, nil
		}
		size, head = binary.BigEndian.Uint64(data[pos+8:]), 16
	}
	if size < head || size > uint64(math.MaxInt64-pos) {
		return "", 0, 0, false, errPreviewLayout
	}
	return string(data[pos+4 : pos+8]), pos + int64(head), pos + int64(size), true, nil
}

// parseMP4PreviewHead keeps the file type and the movie header of a
// fragmented MP4. A nil head means data is too short. What lies beyond limit
// is not looked for.
func parseMP4PreviewHead(data []byte, limit int64) (*previewHead, error) {
	head := &previewHead{mp4: true}
	for pos := int64(0); ; {
		kind, start, end, ok, err := previewBoxAt(data, pos)
		if !ok {
			return nil, err
		}
		if kind == "moof" || kind == "mdat" || end > limit {
			return nil, errPreviewLayout
		}
		if kind == "ftyp" || kind == "moov" {
			if end > int64(len(data)) {
				return nil, nil
			}
			head.raw = append(head.raw, data[pos:end]...)
		}
		if kind == "moov" {
			if err := head.readMoov(data[start:end]); err != nil {
				return nil, err
			}
			return head, nil
		}
		pos = end
	}
}

func (h *previewHead) readMoov(moov []byte) error {
	boxes, err := atoms(moov)
	if err != nil {
		return errPreviewLayout
	}
	for _, box := range boxes {
		if box.kind != "trak" || h.track != 0 {
			continue
		}
		tkhd, hdlr := child(box.data, "tkhd"), child(child(box.data, "mdia"), "hdlr")
		if len(tkhd) < 24 || len(hdlr) < 12 || string(hdlr[8:12]) != "vide" {
			continue
		}
		at := 12
		if tkhd[0] == 1 {
			at = 20
		}
		h.track = uint64(u32(tkhd, at))
	}
	defaults, err := atoms(child(moov, "mvex"))
	if err != nil || h.track == 0 {
		return errPreviewLayout
	}
	for _, box := range defaults {
		if box.kind == "trex" && len(box.data) >= 24 && uint64(u32(box.data, 4)) == h.track {
			h.size, h.flags = u32(box.data, 16), u32(box.data, 20)
		}
	}
	return nil
}

// mp4Frame finds the first video sample in the fragment at the start of
// data. Sample positions count from the fragment, so it can follow the head
// as it is.
func (h *previewHead) mp4Frame(data []byte) (previewFrame, previewNeed, error) {
	pos := int64(0)
	kind, start, end, ok, err := previewBoxAt(data, pos)
	for ok && kind != "moof" {
		if kind == "mdat" {
			return previewFrame{}, previewNeed{}, errPreviewLayout
		}
		pos = end
		kind, start, end, ok, err = previewBoxAt(data, pos)
	}
	if !ok {
		return previewFrame{}, previewNeed{end: pos}, err
	}
	if end > int64(len(data)) {
		return previewFrame{}, previewNeed{end: end}, nil
	}
	offset, size, ok := h.firstSample(data[start:end])
	if !ok || pos+offset < end {
		return previewFrame{}, previewNeed{}, errPreviewLayout
	}
	need := previewNeed{end: pos + offset + int64(size), exact: true}
	if need.end > int64(len(data)) {
		return previewFrame{}, need, nil
	}
	return previewFrame{start: pos, end: need.end}, need, nil
}

// firstSample returns where the video track's first sample stands, from the
// start of the fragment, if that sample is a keyframe.
func (h *previewHead) firstSample(moof []byte) (offset int64, size uint32, ok bool) {
	boxes, err := atoms(moof)
	if err != nil {
		return 0, 0, false
	}
	leading := true
	for _, box := range boxes {
		if box.kind != "traf" {
			continue
		}
		runs, err := atoms(box.data)
		if err != nil {
			return 0, 0, false
		}
		tfhd := child(box.data, "tfhd")
		if len(tfhd) < 8 {
			return 0, 0, false
		}
		if uint64(u32(tfhd, 4)) != h.track {
			leading = false
			continue
		}
		const fileOffsets, moofOffsets = 0x1, 0x20000
		flags := u32(tfhd, 0) & 0xffffff
		if flags&fileOffsets != 0 || flags&moofOffsets == 0 && !leading {
			return 0, 0, false
		}
		size, sampleFlags := h.size, h.flags
		fields := previewFields{data: tfhd[8:], flags: flags}
		fields.skip(0x2, 0x8)
		fields.take(0x10, &size)
		fields.take(0x20, &sampleFlags)
		if fields.short {
			return 0, 0, false
		}
		for _, run := range runs {
			if run.kind != "trun" {
				continue
			}
			if len(run.data) < 8 {
				return 0, 0, false
			}
			if u32(run.data, 4) == 0 {
				continue
			}
			var from, first uint32
			fields := previewFields{data: run.data[8:], flags: u32(run.data, 0) & 0xffffff}
			fields.take(0x1, &from)
			fields.take(0x4, &first)
			fields.skip(0x100)
			fields.take(0x200, &size)
			fields.take(0x400, &sampleFlags)
			if fields.flags&0x4 != 0 {
				sampleFlags = first
			}
			const dependsOrNotSync = 0x01010000
			return int64(int32(from)), size, !fields.short && fields.flags&0x1 != 0 && size != 0 && sampleFlags&dependsOrNotSync == 0
		}
		return 0, 0, false
	}
	return 0, 0, false
}

// previewFields walks the optional 32-bit fields that a box's flags announce.
type previewFields struct {
	data  []byte
	flags uint32
	short bool
}

func (f *previewFields) take(flag uint32, value *uint32) {
	if f.flags&flag == 0 {
		return
	}
	if len(f.data) < 4 {
		f.short = true
		return
	}
	*value, f.data = u32(f.data, 0), f.data[4:]
}

func (f *previewFields) skip(flags ...uint32) {
	var ignored uint32
	for _, flag := range flags {
		f.take(flag, &ignored)
	}
}
