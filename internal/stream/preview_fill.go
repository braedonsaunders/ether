package stream

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Articles for the pictures on the seek bar, made ahead of time
// (core.PreviewFiller). They take no part in the flights, the hot buffer or the
// writes of ordinary reads: no play joins one or hears how it ended. What a play
// has to do with them is that it finds them on the disk, and that they borrow a
// connection to spare (previewFetcher).

const (
	previewGap = 5 * time.Second
	// previewDayLimit is only a stop in case something runs wild. What a title may
	// take is up to playback and the cache's share for previews.
	previewDayLimit = 50 << 30
	// The cache takes a preview only while it has free room, and that moves while a
	// play writes. An article is offered so often before it is given up.
	previewStoreTries = 8
	previewStoreWait  = 250 * time.Millisecond
	// previewLooks is how often a place may turn out to be in another article than
	// the index has it in.
	previewLooks = 4
	// previewReadTries is how often a play's previews try a record that the disk does
	// not give, as often as an article that does not come.
	previewReadTries = 5
)

var _ interface {
	core.PreviewSource
	core.HeldReaderAt
	core.DownloadCounter
} = (*source)(nil)

// previewTag is the same for all files: the slots of a release are its own already.
var previewTag = [8]byte{'u', 's', 'e', 'n', 'e', 't'}

// previewFetcher reads an article for a preview over a connection that is to spare.
type previewFetcher interface {
	PreviewArticle(ctx context.Context, messageID string, groups []string, may func() error) ([]byte, core.ArticlePart, core.PreviewCost, error)
}

// previewCache is a disk cache with a share for previews.
type previewCache interface {
	core.SegmentPreviewCache
	core.HeldSegments
	ReadPreviewSegment(releaseID string, segment int) ([]byte, error)
}

// previewFills is the engine's one place for previews. The fill that has it is alone
// with the fields below busy.
type previewFills struct {
	downloads atomic.Int32 // sources that a download uses
	stored    atomic.Bool  // there may be something for DeliveredToPlay to give back
	busy      atomic.Bool

	next   time.Time // of the next fill
	day    time.Time // UTC
	used   int64     // on that day
	limit  int64
	warned bool
}

// countDownload keeps previews away until done.
func (e *Engine) countDownload() (done func()) {
	e.previews.downloads.Add(1)
	return sync.OnceFunc(func() { e.previews.downloads.Add(-1) })
}

// CountDownload implements core.DownloadCounter.
func (s *source) CountDownload() (done func()) { return s.e.countDownload() }

func (a *archiveVolumesSource) CountDownload() (done func()) {
	if len(a.vols) == 0 {
		return func() {}
	}
	return a.vols[0].CountDownload()
}

// PreviewService implements core.PreviewServiceReporter. The connections are the same
// for all titles, so one that struggles keeps the previews of all away.
func (s *source) PreviewService() string {
	if !s.e.opts.FillPreviews {
		return ""
	}
	return core.PlaybackSourceUsenet
}

func (a *archiveVolumesSource) PreviewService() string {
	if len(a.vols) == 0 {
		return ""
	}
	return a.vols[0].PreviewService()
}

// PreviewReserve implements core.PreviewSource.
func (s *source) PreviewReserve(from, end int64) bool {
	return from >= 0 && end > from && s.HeldFrom(from, end-from) == end-from
}

// DeliveredToPlay implements core.PreviewDelivery.
func (s *source) DeliveredToPlay(off, length int64) {
	cache, ok := s.e.cache.(core.SegmentPreviewCache)
	if !ok || !s.e.previews.stored.Load() || off < 0 || off >= s.plan.size || length <= 0 || !s.plan.asPosted() {
		return
	}
	for _, pc := range s.plan.heldPieces(off, off+min(length, s.plan.size-off)) {
		file := s.plan.vols[pc.vol]
		for _, slot := range file.slotsFor(pc.off, pc.n) {
			cache.PromotePreview(s.releaseID, file.cacheSlot(slot), previewTag)
		}
	}
}

// beginPreview takes the only place for a fill. The context ends with the source. A
// source that closes meanwhile does not wait: the fill keeps the release's index.
func (s *source) beginPreview(ctx context.Context) (_ context.Context, done func()) {
	e := s.e
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed || s.ctx.Err() != nil || s.rel.trimmed || s.rel.refs <= 0 || !e.previews.busy.CompareAndSwap(false, true) {
		return nil, nil
	}
	s.rel.refs++
	e.wg.Add(1)
	ctx, stop := context.WithCancel(ctx)
	unbind := context.AfterFunc(s.ctx, stop)
	return ctx, func() {
		unbind()
		stop()
		e.previews.busy.Store(false)
		e.release(s.rel)
		e.wg.Done()
	}
}

// mayAskPreview is asked before each article, and again right before its command.
func (e *Engine) mayAskPreview(ctx context.Context) error {
	p := &e.previews
	if err := ctx.Err(); err != nil {
		return err
	}
	if p.downloads.Load() > 0 {
		return core.ErrNotAvailable
	}
	const day = 24 * time.Hour
	if today := time.Now().UTC().Truncate(day); !today.Equal(p.day) {
		p.day, p.used, p.warned = today, 0, false
	}
	if p.used < p.limit {
		return nil
	}
	if !p.warned {
		p.warned = true
		e.log.Warn("thumbnails have loaded as much from Usenet as they may in one day; no more until tomorrow", "bytes", p.used, "limit", p.limit)
	}
	return core.PreviewGapUntil(p.day.Add(day))
}

// FillPreview implements core.PreviewFiller for videos that lie in the posted articles
// as they are, and for the parts of an archive whose place is known for sure.
func (s *source) FillPreview(ctx context.Context, off, length int64) (cost core.PreviewCost, err error) {
	e := s.e
	fetcher, canFetch := e.fetcher.(previewFetcher)
	cache, canStore := e.cache.(previewCache)
	if pt, ok := e.cache.(interface{ PassThrough() bool }); ok && pt.PassThrough() {
		canStore = false
	}
	if !canFetch || !canStore || s.PreviewService() == "" || s.releaseID == "" || off < 0 || off >= s.plan.size || length <= 0 {
		return cost, core.ErrNotAvailable
	}
	if !s.plan.asPosted() {
		return cost, errors.ErrUnsupported
	}
	ctx, done := s.beginPreview(ctx)
	if done == nil {
		return cost, core.ErrNotAvailable
	}
	defer done()
	if next := e.previews.next; time.Now().Before(next) {
		return cost, core.PreviewGapUntil(next)
	}
	length = min(length, s.plan.size-off)
	pieces, known := s.plan.heldPieces(off, off+length), int64(0)
	for _, pc := range pieces {
		known += pc.n
	}
	if known < length {
		// Its place shows only when a play has looked at the volumes before it.
		return cost, errors.ErrUnsupported
	}
	ctx = core.WithReadOrigin(ctx, "preview.fill", "thumbnails ahead of time")
	fill := previewFill{s, fetcher, cache, &cost}
	for _, pc := range pieces {
		if err := fill.piece(ctx, s.plan.vols[pc.vol], pc.off, pc.off+pc.n); err != nil {
			return cost, err
		}
	}
	return cost, ctx.Err()
}

type previewFill struct {
	*source
	fetcher previewFetcher
	cache   previewCache
	cost    *core.PreviewCost
}

// piece brings [from, end) of a posted file to the disk, one article after the other.
func (f previewFill) piece(ctx context.Context, pf *postedFile, from, end int64) error {
	for looks := 0; from < end; {
		slot := pf.locate(from)
		here, err := f.look(ctx, pf, slot)
		if err != nil {
			return err
		}
		if !here && f.e.onItsWay(f.rel, pf, slot, f.releaseID) {
			// Its range may be an estimate. The caller looks again anyway.
			if _, until, _ := pf.rangeOf(slot); until > from {
				from = until
				continue
			}
			return nil
		}
		if !here {
			if err := f.fetch(ctx, pf, slot); err != nil {
				return err
			}
		}
		// Now the range is known, and with it where the next article begins.
		if begin, until, exact := pf.rangeOf(slot); exact && begin <= from && until > from {
			from = until
		} else if looks++; looks > previewLooks {
			return errors.ErrUnsupported
		}
	}
	return nil
}

// look reports whether the article of a slot is on the disk, with its range known. After
// a restart both have to be read from its record first. A record that is no good keeps
// its slot: no picture can be made here.
func (f previewFill) look(ctx context.Context, pf *postedFile, slot int) (here bool, err error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	key := pf.cacheSlot(slot)
	if pf.slotKnown(slot) && f.cache.HasIndexedSegment(f.releaseID, key) {
		return true, nil
	}
	done, err := f.e.diskTurns.take(ctx, diskOther)
	if err != nil {
		return false, err
	}
	defer done()
	if f.e.disk.unused() {
		return false, core.ErrNotAvailable
	}
	if f.unreadPreviews[key] >= previewReadTries {
		return false, errors.ErrUnsupported
	}
	seg, ok := decodeHeldSegment(func(slot int) ([]byte, bool) {
		var b []byte
		b, err = f.cache.ReadPreviewSegment(f.releaseID, slot)
		here = here || b != nil
		return b, b != nil && err == nil
	}, pf, slot)
	if errors.Is(err, core.ErrPreviewBusy) {
		if f.unreadPreviews == nil {
			f.unreadPreviews = map[int]int{}
		}
		f.unreadPreviews[key]++
	}
	if err != nil {
		return false, err
	}
	if !ok {
		if here {
			err = errors.ErrUnsupported
		}
		return false, err
	}
	if seg.repairedSpan || seg.untrustedMeta {
		return false, errors.ErrUnsupported // the index can't learn a place from it
	}
	f.learn(pf, slot, seg)
	return true, nil
}

// learn teaches the index an article that is on the disk. What a play has found out stays:
// its article can be another one of the same place.
func (f previewFill) learn(pf *postedFile, slot int, seg *segData) {
	pf.learnNew(slot, seg)
	f.rel.notePartSize(pf)
}

// onItsWay reports whether somebody else fetches the article of a slot, writes it or has
// it in memory. It is not a preview's then.
func (e *Engine) onItsWay(rel *release, pf *postedFile, slot int, cacheID string) bool {
	key := segKey{rel.digest, pf.cacheSlot(slot)}
	if e.hot.has(key) {
		return true
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for prio := core.PriorityLive; prio <= core.PriorityPrefetch; prio++ {
		if e.flights[flightKey{key, prio}] != nil {
			return true
		}
	}
	ref, ok := pf.articleRef(slot)
	return e.persisting[persistKey{key, cacheID}] != nil || ok && len(e.articleFlights[ref]) > 0
}

// elsewhere returns the article from the disk if another listing of the same post has
// it, or nil.
func (f previewFill) elsewhere(ctx context.Context, pf *postedFile, slot int) *segData {
	if len(f.e.homes.others(pf, f.releaseID)) == 0 {
		return nil
	}
	done, err := f.e.diskTurns.take(ctx, diskOther)
	if err != nil {
		return nil
	}
	defer done()
	seg, _ := f.e.sharedFileSegment(ctx, f.releaseID, pf, slot)
	return seg
}

// fetch brings one article to the previews' share, in the format of any other one. The
// index learns its range only from a header that fits the slot.
func (f previewFill) fetch(ctx context.Context, pf *postedFile, slot int) error {
	e := f.e
	id := pf.msgID(slot)
	if id == "" {
		return errors.ErrUnsupported
	}
	if err := e.mayAskPreview(ctx); err != nil {
		return err
	}
	begin, end, _ := pf.rangeOf(slot)
	if err := f.cache.PreviewRoom(f.releaseID, previewTag, end-begin+1<<10); err != nil {
		return err
	}
	if seg := f.elsewhere(ctx, pf, slot); seg != nil {
		return f.keep(ctx, pf, slot, seg)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	data, part, cost, err := f.fetcher.PreviewArticle(core.WithArticlePartValidator(ctx, func(_ []byte, part core.ArticlePart) error {
		if !pf.provesPlace(slot, part) {
			return errors.New("stream: the article does not prove its place in the file")
		}
		return nil
	}), id, pf.groups, func() error {
		if f.cache.HasIndexedSegment(f.releaseID, pf.cacheSlot(slot)) || e.onItsWay(f.rel, pf, slot, f.releaseID) {
			return core.PreviewLoading(time.Now()) // a play was faster
		}
		return e.mayAskPreview(ctx)
	})
	f.cost.Requests += cost.Requests
	f.cost.Asked += cost.Asked
	f.cost.Received += cost.Received
	e.previews.used += cost.Received
	if cost.Requests > 0 {
		e.previews.next = time.Now().Add(previewGap)
	}
	switch {
	case ctx.Err() != nil && err != nil:
		return ctx.Err()
	case errors.Is(err, core.ErrArticleMissing), errors.Is(err, core.ErrArticleCorrupt):
		return fmt.Errorf("%w: %w", errors.ErrUnsupported, err)
	case err != nil:
		return err
	}
	seg, err := e.normalize(pf, slot, data, part)
	if err != nil || !seg.rangeExact || !seg.crcChecked {
		return errors.ErrUnsupported
	}
	seg.tag(id)
	return f.keep(ctx, pf, slot, seg)
}

func (f previewFill) keep(ctx context.Context, pf *postedFile, slot int, seg *segData) error {
	err := f.store(ctx, pf.cacheSlot(slot), seg)
	if errors.Is(err, core.ErrPreviewTaken) {
		// A play has stored one meanwhile, maybe a repost with another range.
		_, err = f.look(ctx, pf, slot)
		return err
	}
	if err == nil {
		f.learn(pf, slot, seg)
	}
	return err
}

// store offers a complete article to the cache, also when a play cuts in, but then it
// neither waits nor tries again.
func (f previewFill) store(ctx context.Context, slot int, seg *segData) error {
	head := appendSegmentHeader(make([]byte, 0, segmentHeaderSize(seg)), seg)
	offer := context.WithoutCancel(ctx)
	for try := 1; ; try++ {
		err := f.cache.PutPreviewParts(offer, f.releaseID, slot, previewTag, head, seg.data)
		switch {
		case err == nil:
			f.e.previews.stored.Store(true)
			return nil
		case !errors.Is(err, core.ErrPreviewBusy) || try == previewStoreTries || ctx.Err() != nil:
			return err
		}
		timer := time.NewTimer(previewStoreWait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}
