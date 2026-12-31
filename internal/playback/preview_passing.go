package playback

import (
	"bytes"
	"cmp"
	"context"
	"runtime/debug"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/datafs"
	"github.com/braedonsaunders/ether/internal/hoststat"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// On a mounted cloud service nothing is ever read for a picture ahead of time.
// One small read there can make the mount download hundreds of megabytes. So
// the bytes that pass on their way to the play are copied, only where a whole
// minute's picture is and only until it's made.
//
// The delivery does nothing but copy what it has written into a buffer of the
// play's feed. One goroutine for each play, the collector, owns everything else.

const (
	passingServerLimit = 64 << 20
	passingFeedBytes   = 4 << 20 // buffers between the delivery and the collector
	// A run that stopped growing belongs to a place the play has left.
	passingRunAge = time.Minute
	// A whole one waits for the worker, which leaves a play in trouble alone.
	passingSpanAge = 5 * time.Minute
	// How often the collector looks at the setting and at what is too old.
	passingLook = 10 * time.Second
)

// passingLimit is what all this may take in the server. One play gets half.
func passingLimit() int64 {
	return min(passingServerLimit, hoststat.OptionalMemoryLimit()/16)
}

// passing is what a generation has of it.
type passing struct {
	feed    atomic.Pointer[passingFeed]
	started atomic.Bool
	over    atomic.Bool // no feed any more
	ready   atomic.Pointer[passingReady]
}

// passingReady is what the thumbnail worker sees. It's replaced, not changed.
type passingReady struct {
	spans map[int64][]byte // whole pictures by their place in the file
	parts int              // how many there have been
}

type passingFeed struct {
	free    chan []byte
	full    chan passingPiece
	stop    chan struct{}
	stopped sync.Once
	missing atomic.Pointer[map[time.Duration]struct{}] // nil: nobody has told yet
	told    chan struct{}
}

type passingPiece struct {
	off  int64
	data []byte
}

// give hands over a copy of b, which stands at off and has just gone out. It
// never waits. Without a free buffer the rest is lost for the pictures.
func (f *passingFeed) give(off int64, b []byte) {
	for len(b) != 0 {
		select {
		case buf := <-f.free:
			n := copy(buf, b)
			f.full <- passingPiece{off, buf[:n]} // has room for all buffers
			off, b = off+int64(n), b[n:]
		default:
			return
		}
	}
}

func (p *passing) end() {
	p.over.Store(true)
	if f := p.feed.Load(); f != nil {
		f.stopped.Do(func() { close(f.stop) })
	}
}

// span returns the picture's bytes that stand at off, if they are whole.
func (p *passing) span(off int64) []byte {
	if ready := p.ready.Load(); ready != nil {
		return ready.spans[off]
	}
	return nil
}

func (p *passing) wholeSpans() int {
	if ready := p.ready.Load(); ready != nil {
		return ready.parts
	}
	return 0
}

// OwnPreviewsWhile wires previews ahead of time from local files. While on says
// yes to a video, plays also keep what they need on a mounted service.
func (m *Manager) OwnPreviewsWhile(on func(video *core.StreamInfo) bool) func(input string) (key string, now bool, rest time.Duration) {
	m.ownPreviewsOn.Store(&on)
	return m.OwnPreviews
}

// feedPassing starts the collector with the first response of a play that can
// need one. The response has written nothing yet.
func (m *Manager) feedPassing(ctx context.Context, g *generation) {
	on, p := m.ownPreviewsOn.Load(), &g.own.passing
	if on == nil || p.over.Load() || p.started.Load() || ctx.Value(playBytesKey{}) == nil {
		return
	}
	if _, ok := g.from().(core.LocalPreviewSource); !ok || g.own.backing.Load() != nil && !g.onService() {
		return
	}
	var video core.StreamInfo
	g.mu.Lock()
	if v := g.info.Video(); v != nil {
		video = *v
	}
	g.mu.Unlock()
	if video.Type != "" && !(*on)(&video) || !p.started.CompareAndSwap(false, true) {
		return
	}
	size := int64(max(1, m.opts.ChunkSize))
	count := max(2, min(passingFeedBytes, passingLimit()/8)/size)
	c := &passingCollector{m: m, g: g, file: g.src.Size()}
	if !c.charge(count * size) {
		p.started.Store(false) // another response can find room
		return
	}
	f := &passingFeed{free: make(chan []byte, count), full: make(chan passingPiece, count), stop: make(chan struct{}), told: make(chan struct{}, 1)}
	for range count {
		f.free <- make([]byte, size)
	}
	c.feed = f
	p.feed.Store(f)
	if p.over.Load() {
		p.end() // it ended before the feed was there to be stopped
	}
	go c.run()
}

// passingCollector belongs to its goroutine. Nobody else touches it.
type passingCollector struct {
	m    *Manager
	g    *generation
	feed *passingFeed
	file int64 // the file's size
	size int64 // charged, all of it until the end

	setup      []byte // the file's beginning, until the decoder's setup is known
	setupGrown time.Time
	parsed     int          // how long it was at the last try to parse it
	ready      bool         // the setup is known
	head       *previewHead // the generation's, if it comes from here
	mp4        passingMP4
	spans      map[int64]*passingSpan
	parts      int

	planned bool
	version uint64 // of the facts that the rest is from
	source  core.KeyframeIndexSource
	first   int64         // where the first keyframe stands, 0 without an index
	marks   []passingMark // in the order of the file
	lacks   bool          // an MP4's setup isn't among the facts
}

// passingMP4 looks for the setup that the facts of a library scan lack, as
// findMP4Setup does in the file. Players and FFmpeg read it when they begin.
type passingMP4 struct {
	over   bool
	failed bool // and nothing was found
	at     int64
	data   []byte // from at on, at most mp4SetupRead
	looked int    // how much of data has been looked through
	steps  int
}

// passingMark is a keyframe that shows one or more whole minutes.
type passingMark struct {
	point   IndexPoint
	limit   int64
	minutes []time.Duration
}

type passingSpan struct {
	data  []byte
	limit int64
	whole bool
	grown time.Time
}

func (c *passingCollector) run() {
	p := &c.g.own.passing
	defer func() {
		// As in readPreviewClip: the bytes come from strangers.
		if cause := recover(); cause != nil {
			c.m.log.Error("seek preview layout panicked", "session", c.g.sess.id, "panic", cause, "stack", string(debug.Stack()))
		}
		p.over.Store(true)
		p.feed.Store(nil)
		p.ready.Store(nil)
		if c.head != nil {
			c.g.preview.head.CompareAndSwap(c.head, nil)
		}
		c.m.ownPassing.Add(-c.size)
	}()
	tick := time.NewTicker(passingLook)
	defer tick.Stop()
	indexReady := c.g.indexReady
	for may := c.look(); may; {
		select {
		case <-c.feed.stop:
			return
		case piece := <-c.feed.full:
			may = c.take(piece.off, piece.data)
			c.feed.free <- piece.data[:cap(piece.data)]
		case <-c.feed.told:
			c.dropAll(func(mark passingMark, _ *passingSpan) bool { return !c.wanted(mark) })
		case <-indexReady:
			indexReady = nil
			may = c.look()
		case <-tick.C:
			now := time.Now()
			c.dropAll(func(_ passingMark, s *passingSpan) bool {
				age := now.Sub(s.grown)
				return age > passingSpanAge || !s.whole && age > passingRunAge
			})
			if now.Sub(c.setupGrown) > passingRunAge {
				c.release(&c.setup) // the play has left it, and can come back to it
				c.parsed = 0
			}
			may = c.look()
		}
	}
}

// look takes what the play knows by now, and returns false when no pictures
// can come of it.
func (c *passingCollector) look() bool {
	g, on := c.g, c.m.ownPreviewsOn.Load()
	if on == nil || g.sess.ownPreviewsOver.Load() || g.preview.isOdd() {
		return false
	}
	// The start of a play doesn't wait for what its file is on. Until that is
	// known the bytes are kept as if it were a mounted service.
	if g.own.backing.Load() == nil {
		if !c.m.ownAsking.Load() {
			go c.m.askBacking(g)
		}
	} else if !g.onService() {
		return false
	}
	indexed := false // whether an index can still come
	select {
	case <-g.indexReady:
		indexed = true
	default:
	}
	g.mu.Lock()
	version, index := g.previewMediaVersion.Load(), g.previewIndexLocked(c.file)
	var video core.StreamInfo
	if v := g.info.Video(); v != nil {
		video = *v
	}
	known, may := len(g.info.Streams) != 0, transcode.MayPreviewFromIndex(g.info)
	lacks := transcode.LacksPreviewSetup(g.info)
	g.mu.Unlock()
	if known && (video.Type == "" || !(*on)(&video)) || len(index.points) != 0 && !may || index.length > core.TrickplayMaxDuration || len(index.points) == 0 && indexed {
		return false
	}
	if c.planned && c.version == version {
		return true
	}
	early := len(c.marks) == 0
	c.planned, c.version, c.source, c.first, c.marks = true, version, index.source, 0, passingMarks(index)
	c.lacks = lacks || len(index.points) == 0 && video.PreviewDecoderConfig == ""
	if len(index.points) != 0 {
		c.first = index.points[0].Offset
	}
	if early {
		c.collect(0, c.setup) // what went out before anybody knew the minutes
	}
	return true
}

// passingMarks are the keyframes of the whole minutes. A film that is too long
// for the worker has none.
func passingMarks(index previewIndex) (marks []passingMark) {
	for i := range core.TrickplayCellCount(index.length, core.TrickplayCoarseInterval) {
		at := time.Duration(i) * core.TrickplayCoarseInterval
		point, end, ok := index.at(at)
		if !ok {
			continue
		}
		limit := min(end-point.Offset, previewReadBudget)
		if index.source == core.KeyframeIndexMP4STSS {
			if limit = int64(point.SampleSize); limit <= 0 || limit > previewSpanLimit {
				continue
			}
		}
		if n := len(marks); n != 0 && marks[n-1].point.Offset == point.Offset {
			marks[n-1].minutes = append(marks[n-1].minutes, at)
			continue
		}
		marks = append(marks, passingMark{point, limit, []time.Duration{at}})
	}
	slices.SortFunc(marks, func(a, b passingMark) int { return cmp.Compare(a.point.Offset, b.point.Offset) })
	return marks
}

// take goes through bytes that went out. It returns false when no pictures can
// come of the play.
func (c *passingCollector) take(off int64, b []byte) bool {
	if c.version != c.g.previewMediaVersion.Load() && !c.look() {
		return false
	}
	c.findMP4(off, b)
	if c.mp4.failed && c.source == core.KeyframeIndexMP4STSS || !c.findHead(off, b) {
		return false
	}
	if c.ready || len(c.setup) != 0 { // else nothing comes of a picture's bytes
		c.collect(off, b)
	}
	return true
}

func (c *passingCollector) collect(off int64, b []byte) {
	first := sort.Search(len(c.marks), func(i int) bool { return c.marks[i].point.Offset+c.marks[i].limit > off })
	for _, mark := range c.marks[first:] {
		at := mark.point.Offset
		if at >= off+int64(len(b)) {
			break
		}
		s := c.spans[at]
		if s == nil {
			if at < off || !c.wanted(mark) {
				continue
			}
			s = &passingSpan{limit: mark.limit}
			if c.spans == nil {
				c.spans = make(map[int64]*passingSpan)
			}
			c.spans[at] = s
		}
		if s.whole {
			continue
		}
		grown, room := c.add(&s.data, at, s.limit, off, b)
		if !room {
			c.drop(at)
		} else if grown {
			s.grown = time.Now()
			c.settle(mark, s)
		}
	}
}

func (c *passingCollector) wanted(mark passingMark) bool {
	missing := c.feed.missing.Load()
	return missing == nil || slices.ContainsFunc(mark.minutes, func(at time.Duration) bool {
		_, ok := (*missing)[at]
		return ok
	})
}

// findMP4 goes on with the search for an MP4's setup.
func (c *passingCollector) findMP4(off int64, b []byte) {
	s := &c.mp4
	if s.over {
		return
	}
	s.over = !c.lacks
	for !s.over {
		limit := min(mp4SetupRead, c.file-s.at)
		if limit <= 0 || s.steps >= mp4SetupReads {
			s.over, s.failed = true, true
			break
		}
		if grown, room := c.add(&s.data, s.at, limit, off, b); !room {
			c.release(&s.data) // they can pass again
			s.looked = 0
			return
		} else if !grown && len(s.data) == s.looked {
			return
		}
		if s.at == 0 && bytes.HasPrefix(s.data, []byte{0x1a, 0x45, 0xdf, 0xa3}) {
			s.over = true // Matroska
			break
		}
		s.looked = len(s.data)
		end, all := s.at+int64(len(s.data)), int64(len(s.data)) == limit
		moov, next, ok := mp4MoovStart(s.data, s.at, c.file)
		if moov != nil {
			// A second track of pictures can still come in this part.
			if _, _, whole, _, _ := previewBoxAt(s.data, 0); whole > int64(len(s.data)) && !all {
				return
			}
			s.over, s.failed = true, !c.g.addMP4Setup(moov)
			break
		}
		if !ok && (all || len(s.data) >= 16) {
			s.over, s.failed = true, true
			break
		}
		if next <= s.at || next < end && !all {
			return
		}
		// Go on at a later box. Its beginning can be here already.
		s.data = s.data[:copy(s.data, s.data[min(next, end)-s.at:])]
		s.at, s.looked = next, 0
		s.steps++
	}
	c.release(&s.data)
}

// findHead keeps the file's beginning until the decoder's setup has been found
// in it. It returns false when the title can have no pictures.
func (c *passingCollector) findHead(off int64, b []byte) bool {
	if c.ready {
		return true
	}
	g, known := c.g, c.first != 0
	matroska := known && c.source == core.KeyframeIndexMKVCues
	if g.preview.head.Load() != nil || known && !matroska && c.source != core.KeyframeIndexMP4SIDX {
		c.settleAll()
		return true
	}
	limit := int64(indexedHeaderLimit)
	if known {
		limit = min(limit, c.first)
	}
	grown, room := c.add(&c.setup, 0, limit, off, b)
	if grown {
		c.setupGrown = time.Now()
	} else if !room {
		c.release(&c.setup)
		c.parsed = 0
	}
	if !known {
		return true
	}
	parse, data := parseMP4PreviewHead, c.setup
	if matroska {
		parse = parseMatroskaPreviewHead
		// Whoever reads the header from the file holds this meanwhile, and the
		// file can hang.
		if g.indexedMu.TryLock() {
			if len(g.indexedHeader) > len(data) {
				data = g.indexedHeader
			}
			g.indexedMu.Unlock()
		}
	}
	// Each try begins at the front. So the next one waits until there is twice
	// as much, or all of it, or the play has gone elsewhere.
	have := len(data)
	if have <= c.parsed || int64(have) < limit && have < 2*c.parsed && grown {
		return true
	}
	c.parsed = have
	head, err := parse(data[:min(int64(have), limit)], limit)
	if err != nil || head == nil && int64(have) >= limit {
		return false
	}
	if head == nil {
		return true
	}
	if !g.preview.headMu.TryLock() {
		c.parsed = 0
		return true
	}
	defer g.preview.headMu.Unlock()
	if g.preview.head.Load() == nil {
		if !c.charge(int64(cap(head.raw))) {
			return false
		}
		c.head = head
		g.preview.head.Store(head)
	}
	c.settleAll()
	return true
}

func (c *passingCollector) settleAll() {
	c.ready = true
	c.release(&c.setup)
	for _, mark := range c.marks {
		if s := c.spans[mark.point.Offset]; s != nil {
			c.settle(mark, s)
		}
	}
}

// settle learns from the bytes where the picture ends. Only as much is kept.
func (c *passingCollector) settle(mark passingMark, s *passingSpan) {
	have := int64(len(s.data))
	if c.source != core.KeyframeIndexMP4STSS {
		head := c.g.preview.head.Load()
		if head == nil {
			return
		}
		frame, need, err := head.frame(s.data, mark.point.Time)
		if frame.end == 0 && (err != nil || have >= s.limit || need.end > s.limit) {
			c.drop(mark.point.Offset)
			return
		}
		if need.exact {
			s.limit = need.end
		}
		if frame.end == 0 {
			return
		}
		have = min(have, s.limit)
	}
	if have < s.limit {
		return
	}
	s.whole = true
	c.parts++
	if waste := int64(cap(s.data)) - have; waste > have/8 && c.charge(have) {
		exact := make([]byte, have)
		copy(exact, s.data)
		c.release(&s.data)
		s.data = exact
	}
	s.data = s.data[:have]
	c.publish()
}

// publish shows the worker what is whole now.
func (c *passingCollector) publish() {
	ready := &passingReady{spans: make(map[int64][]byte, len(c.spans)), parts: c.parts}
	for at, s := range c.spans {
		if s.whole {
			ready.spans[at] = s.data
		}
	}
	c.g.own.passing.ready.Store(ready)
}

// add takes what of b, which stands at off, follows on data, which begins at at.
func (c *passingCollector) add(data *[]byte, at, limit, off int64, b []byte) (grown, room bool) {
	from := at + int64(len(*data)) - off
	if from < 0 || from >= int64(len(b)) || int64(len(*data)) >= limit {
		return false, true
	}
	piece := b[from:]
	piece = piece[:min(int64(len(piece)), limit-int64(len(*data)))]
	if need := len(*data) + len(piece); need > cap(*data) {
		size := max(need, min(2*cap(*data), int(limit)))
		if !c.charge(int64(size)) {
			return false, false
		}
		more := make([]byte, len(*data), size)
		copy(more, *data)
		c.release(data)
		*data = more
	}
	*data = append(*data, piece...)
	return true, true
}

// charge takes room before anything is allocated.
func (c *passingCollector) charge(more int64) bool {
	limit := passingLimit()
	if c.size+more > limit/2 {
		return false
	}
	if c.m.ownPassing.Add(more) > limit {
		c.m.ownPassing.Add(-more)
		return false
	}
	c.size += more
	return true
}

func (c *passingCollector) release(data *[]byte) {
	n := int64(cap(*data))
	*data = nil
	c.size -= n
	c.m.ownPassing.Add(-n)
}

func (c *passingCollector) drop(at int64) {
	whole := c.spans[at].whole
	c.release(&c.spans[at].data)
	delete(c.spans, at)
	if whole {
		c.publish()
	}
}

func (c *passingCollector) dropAll(which func(passingMark, *passingSpan) bool) {
	for _, mark := range c.marks {
		if s := c.spans[mark.point.Offset]; s != nil && which(mark, s) {
			c.drop(mark.point.Offset)
		}
	}
}

// askBacking finds out what the local file is on, and reports whether that is
// known now. The system's answer can hang with a mount. So only one question is
// open for the whole server, and it holds nothing of the play: the file can be
// closed meanwhile, and then the answer is of no use to anybody.
func (m *Manager) askBacking(g *generation) bool {
	if g.own.backing.Load() != nil {
		return true
	}
	if !m.ownAsking.CompareAndSwap(false, true) {
		return false
	}
	defer m.ownAsking.Store(false)
	ask := datafs.BackingOf
	if m.ownBacking != nil {
		ask = m.ownBacking
	}
	answer := datafs.Service // what a web address stands for
	if _, address := g.src.(core.AddressSource); !address {
		answer = ask(g.src.(core.LocalPreviewSource).LocalFile())
	}
	g.own.backing.Store(&answer)
	if answer != datafs.Service {
		g.own.passing.end()
	}
	return true
}

// onService is false until the answer is there.
func (g *generation) onService() bool {
	backing := g.own.backing.Load()
	return backing != nil && *backing == datafs.Service
}

// PreviewsMissing tells for which whole minutes the title behind input still
// has no picture. The bytes of all others are let go.
func (m *Manager) PreviewsMissing(input string, minutes []time.Duration) {
	g := m.generationFor(input)
	if g == nil {
		return
	}
	f := g.own.passing.feed.Load()
	if f == nil {
		return
	}
	missing := make(map[time.Duration]struct{}, len(minutes))
	for _, at := range minutes {
		missing[at] = struct{}{}
	}
	f.missing.Store(&missing)
	select {
	case f.told <- struct{}{}:
	default:
	}
}

// readPassing is a read of a picture's bytes. Only the file's attributes are
// asked for, in the one guarded place, so a file that changed or hangs ends
// previews ahead here too.
func (f ownFile) readPassing(ctx context.Context, off, length int64) ([]byte, error) {
	if err := f.m.ownWork(ctx, f.g, nil); err != nil {
		return nil, err
	}
	data := f.g.own.passing.span(off)
	if int64(len(data)) < length {
		return nil, core.ErrPreviewBusy // too late, but it can pass again
	}
	return data[:length], nil
}
