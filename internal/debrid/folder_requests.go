package debrid

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/webfolder"
)

// The service behind a folder often asks another one for each request it gets.
// That takes up to a second, and with many requests in a short time it refuses.
// So a play asks it seldom and for much at once.
const (
	// folderRequests is how many requests of a play load the film at a time.
	folderRequests = 2
	// folderSpan is the least that the first request after a jump asks for. It
	// goes on when the player's range ends, until the next jump.
	folderSpan = 16 << 20
	// folderAgain is when a read that the player waits for asks once more.
	folderAgain = 500 * time.Millisecond
	// Reading ahead rests longer after each refusal in a row.
	folderRestFirst = 2 * time.Second
	folderRestMost  = 8 * time.Second
	// folderIdle is when a player that doesn't read has no claim to a place.
	folderIdle = time.Second
	folderPoll = 200 * time.Millisecond
)

// errFolderBusy is a service that has too much to do. The film is well.
var errFolderBusy = fmt.Errorf("debrid: the service behind the folder is busy: %w", core.ErrSourceUnavailable)

func folderBusy(resp *http.Response) bool {
	return emptyRange(resp) || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable ||
		resp.StatusCode >= 500 && resp.Header.Get("Retry-After") != ""
}

// folderRest keeps reading ahead away from a service that is busy.
type folderRest struct {
	mu    sync.Mutex
	times int // refusals in a row, those during a rest not counted
	until time.Time
}

func (r *folderRest) refused(now time.Time, after time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rest := after
	if !now.Before(r.until) {
		rest = max(after, min(folderRestFirst<<min(r.times, 8), folderRestMost))
		r.times++
	}
	if until := now.Add(rest); until.After(r.until) {
		r.until = until
	}
}

// served ends the caution once a request that was sent after the rest succeeds.
func (r *folderRest) served(asked time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !asked.Before(r.until) {
		r.times = 0
	}
}

// over is how long the rest still lasts.
func (r *folderRest) over(now time.Time) time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	return max(0, r.until.Sub(now))
}

func (r *folderRest) careful() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.times > 0
}

// folderPlay knows all requests of a play that reads from the address of a folder.
// Most of them end with the read that needs them. One that goes on for the play
// ends with the next jump, and all of them with the play.
type folderPlay struct {
	mu     sync.Mutex
	over   bool // no request starts any more
	runs   map[*folderRun]struct{}
	thumbs int  // of them for thumbnails
	next   bool // what follows the start was asked for
	beside bool // a request that isn't for the player has a place

	source   *httpSource
	side     int64        // bytes that were read in a row from what is held; both guarded by source.mu
	sideEnd  int64        // where that was
	reading  atomic.Int32 // reads of the player
	readAt   atomic.Int64 // when the last one ended
	reserves atomic.Int32 // loading the playback reserve
	pointed  atomic.Int32 // pictures that somebody points at and that wait

	start, tail *webfolder.Piece // of the film, asked for with the comparison
}

type folderRun struct {
	first, end int64
	ctx        context.Context
	stop       context.CancelFunc
	reader     context.Context // of a run that goes on without it
	done       chan struct{}
}

type (
	folderPlayKey   struct{}
	folderReaderKey struct{} // the reader of a run that goes on without it
	ordinaryReadKey struct{} // a read whose request ends with it, but for a jump's
)

// folderPlayOf is the play that a request is for. Other films have none.
func folderPlayOf(ctx context.Context) *folderPlay {
	play, _ := ctx.Value(folderPlayKey{}).(*folderPlay)
	if source, _ := ctx.Value(runSourceKey{}).(context.Context); play == nil && source != nil {
		play, _ = source.Value(folderPlayKey{}).(*folderPlay)
	}
	return play
}

// enter adds a run for the blocks from first to end. Its context ends when the play
// doesn't need it any more, and leave is called when its connection is free.
func (p *folderPlay) enter(ctx context.Context, first, end int64) (_ context.Context, leave func(), ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.over {
		return ctx, func() {}, false
	}
	ctx, leave = p.enterLocked(ctx, first, end)
	return ctx, leave, true
}

func (p *folderPlay) enterLocked(ctx context.Context, first, end int64) (_ context.Context, leave func()) {
	r := &folderRun{first: first, end: end, done: make(chan struct{})}
	r.reader, _ = ctx.Value(folderReaderKey{}).(context.Context)
	r.ctx, r.stop = context.WithCancel(ctx)
	if p.runs == nil {
		p.runs = make(map[*folderRun]struct{})
	}
	p.runs[r] = struct{}{}
	return r.ctx, func() {
		r.stop()
		p.mu.Lock()
		delete(p.runs, r)
		p.mu.Unlock()
		close(r.done)
	}
}

// jump ends the runs that go on without a reader, except one that brings the block
// at the new place, and the rest of the film's start unless the player is there now. It
// waits for their connections.
func (p *folderPlay) jump(off int64) {
	if p == nil {
		return
	}
	if from, end := p.start.Span(); off < from || off >= end {
		p.start.StopUnread()
	}
	to := off / p.source.f.e.block
	p.waitFor(func(r *folderRun) bool {
		if r.reader != nil && r.reader.Err() != nil && (to < r.first || to >= r.end) {
			r.stop()
		}
		return r.ctx.Err() != nil
	})
}

// stop ends all requests, and no other one starts.
func (p *folderPlay) stop() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.over = true
	p.start.Stop()
	p.tail.Stop()
	for r := range p.runs {
		r.stop()
	}
}

func (p *folderPlay) wait() {
	if p != nil {
		p.waitFor(func(*folderRun) bool { return true })
		p.start.Wait()
		p.tail.Wait()
	}
}

func (p *folderPlay) waitFor(which func(*folderRun) bool) {
	var ends []chan struct{}
	p.mu.Lock()
	for r := range p.runs {
		if which(r) {
			ends = append(ends, r.done)
		}
	}
	p.mu.Unlock()
	for _, done := range ends {
		<-done
	}
}

// limitLocked is how many requests may run beside the pending start and end of the
// film and thumbnails.
func (p *folderPlay) limitLocked(rest *folderRest) int {
	n := folderRequests - p.thumbs
	if rest.careful() {
		n = 1 - p.thumbs
	}
	for _, piece := range []*webfolder.Piece{p.start, p.tail} {
		if piece.Loading() {
			n--
		}
	}
	return n
}

// folderAhead is how many requests may load a film of a folder at a time, and
// whether reading ahead rests. Other films have limits of their own.
func (s *httpSource) folderAhead() (requests int, rests bool) {
	p := s.folder
	if p == nil {
		return defaultHostConnections, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return max(1, p.limitLocked(&s.f.folderRest)), s.f.folderRest.over(s.f.e.now()) > 0
}

// folderFreeLocked reports a place for a request that nobody waits for.
func (s *httpSource) folderFreeLocked() bool {
	p := s.folder
	return !p.over && len(p.runs)-p.thumbs < p.limitLocked(&s.f.folderRest) && s.f.folderRest.over(s.f.e.now()) == 0
}

// A place goes to the player's reads first, then to reading ahead and the reserve.
// Everything else has at most one place, and only while nothing of that is short of
// one: first the picture that somebody points at, then all that nobody waits for.

// folderReserve is how many seconds of film have to be here so that reading ahead
// isn't short. The next request has to be answered before they are over.
func (f *remoteFile) folderReserve() float64 {
	return lowReserve + f.e.spans.startup(f.spanHostNow(), f.e.now())
}

// reads notes a read of the player until done is called.
func (p *folderPlay) reads(now func() time.Time) (done func()) {
	p.reading.Add(1)
	return func() {
		p.readAt.Store(now().UnixNano())
		p.reading.Add(-1)
	}
}

// folderShort reports a player that reads and has too little of the film ahead.
func (s *httpSource) folderShort() bool {
	s.mu.Lock()
	epoch, paused := s.raCtx, s.paused
	s.mu.Unlock()
	reads := s.folder.reading.Load() > 0
	if _, _, ahead := s.f.e.tuning(); ahead < 0 { // the owner has turned reading ahead off
		return reads
	}
	idle := !reads && s.f.e.now().Sub(time.Unix(0, s.folder.readAt.Load())) >= folderIdle
	return !paused && !idle && s.holdsLess(epoch, s.f.folderReserve(), s.folderReach()/2)
}

// folderReach is how much reading ahead may hold.
func (s *httpSource) folderReach() int64 {
	f, budget := s.f, s.aheadBudget()
	maxRun, _, fixed := f.e.tuning()
	if fixed > 0 {
		return min(budget, fixed)
	}
	s.mu.Lock()
	rate := max(s.sustain.rate, float64(f.bitrateFloor.Load()))
	s.mu.Unlock()
	return min(budget, int64(rate*f.folderReserve())+f.readAheadSpan(maxRun)*f.e.block)
}

// takeBeside takes the place for a request that isn't for the player.
func (p *folderPlay) takeBeside(pointed bool) (leave func(), ok bool) {
	if !pointed && (p.reserves.Load() > 0 || p.pointed.Load() > 0) || p.source.folderShort() {
		return nil, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.beside || !p.source.folderFreeLocked() {
		return nil, false
	}
	p.beside = true
	return sync.OnceFunc(func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.beside = false
	}), true
}

// folderTurn waits for the place of a read that isn't for the player. leave is nil for
// all other reads and films.
func (f *remoteFile) folderTurn(ctx context.Context, mode fetchMode) (leave func(), err error) {
	p := folderPlayOf(ctx)
	if p == nil || mode != fetchPrefetch || core.SourceReadOrigin(ctx).Component == "playback.reserve" ||
		core.IsEncoderWarm(ctx) || core.IsAwaitedText(ctx) {
		return nil, nil
	}
	pointed := core.IsPointedPreview(ctx)
	if pointed {
		p.pointed.Add(1)
		defer p.pointed.Add(-1)
	}
	for {
		if leave, ok := p.takeBeside(pointed); ok {
			return leave, nil
		}
		if err := sleep(ctx, folderPoll); err != nil {
			return nil, err
		}
	}
}

// folderPlace takes the place for a thumbnail that is made ahead of time, if it is
// free. Its request ends with the play. Other films have limits of their own.
func (s *httpSource) folderPlace(ctx context.Context) (_ context.Context, leave func(), ok bool) {
	p := s.folder
	if p == nil {
		return ctx, func() {}, true
	}
	free, ok := p.takeBeside(false)
	if !ok {
		return ctx, nil, false
	}
	return p.enterBeside(ctx, free)
}

// enterBeside adds the request of a thumbnail that has taken a place, unless the play
// has ended meanwhile.
func (p *folderPlay) enterBeside(ctx context.Context, free func()) (_ context.Context, leave func(), ok bool) {
	p.mu.Lock()
	if p.over {
		p.mu.Unlock()
		free()
		return ctx, nil, false
	}
	defer p.mu.Unlock()
	ctx, end := p.enterLocked(ctx, 0, 0)
	p.thumbs++
	return ctx, func() {
		p.mu.Lock()
		p.thumbs--
		p.mu.Unlock()
		end()
		free()
	}, true
}

// jumpToHeld ends the older requests when the player goes back to a part that is held.
func (s *httpSource) jumpToHeld(ctx context.Context, off, end int64) {
	if !callerUrgent(ctx) || !waited(ctx) || core.IsPlaybackProbe(ctx) || core.IsSpeculative(ctx) {
		return
	}
	s.mu.Lock()
	p := s.folder
	if off != p.sideEnd {
		p.side = 0
	}
	p.side, p.sideEnd = p.side+end-off, end
	// A look at the header or the index is small, also as a whole.
	side := p.side <= 2<<20 && s.sideReadLocked(core.DirectSeekReadFrom(ctx), off, end)
	if s.closed || s.last < 0 || s.near(off/s.f.e.block) || side {
		s.mu.Unlock()
		return
	}
	old, _ := s.raCtx.Value(seekRunsKey{}).(*seekRuns)
	s.last, s.sustain.playhead, s.sustain.sequentialBytes = -1, off, 0
	s.raCancel()
	s.raCtx, s.raCancel = newSeekEpoch(s.ctx)
	s.f.beginUrgentSeek()
	s.mu.Unlock()
	defer s.f.endUrgentSeek()
	old.wait()
	p.jump(off)
	p.mu.Lock()
	p.next = false
	p.mu.Unlock()
}

// loadNext loads what follows the start of the film once the player has read more
// than half of that, so that he doesn't wait at its end. at is where he is. Nobody
// waits for it yet, so it only takes a free place and isn't asked for again if the
// service refuses.
func (s *FolderSource) loadNext(at int64) {
	f, p := s.web.f, s.web.folder
	_, from := s.file.Start.Span()
	maxRun, _, ahead := f.e.tuning()
	if at <= from/2 || from >= f.size || ahead < 0 || f.present(from/f.e.block) {
		return
	}
	p.mu.Lock()
	free := !p.next && s.web.folderFreeLocked()
	p.next = p.next || free
	p.mu.Unlock()
	if !free {
		return
	}
	nobody, leave := context.WithCancel(context.Background())
	leave()
	ctx := context.WithValue(s.web.ctx, folderReaderKey{}, nobody)
	ctx = context.WithValue(ctx, readPriorityKey{}, func() bool { return false })
	ctx = core.WithReadOrigin(ctx, "debrid.readahead", "after the start")
	f.startRun(ctx, from/f.e.block, f.readAheadSpan(maxRun), fetchMetadata, false)
}

// folderKeepsWaiting puts off a small request for a film of a folder, as long as
// about as much as a request is ahead of the player, here or on its way.
func (f *remoteFile) folderKeepsWaiting(ahead, blocks, request int64) bool {
	return blocks < request && ahead >= request && f.folder
}
