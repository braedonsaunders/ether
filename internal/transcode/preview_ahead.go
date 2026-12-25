package transcode

import (
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Previews ahead of time: around the viewer from what playback has brought here,
// and across the whole film by asking its service now and then. One worker for the whole server makes frames that
// nobody has asked for, while something plays. It stands behind everything
// else: a frame somebody asks for, a play that starts and a conversion that
// needs the processor end its frame at once, and after each frame it rests
// longer than the decoder ran. Without a play, or with the setting off, there
// is no worker.

const (
	aheadRest     = 4                      // times as long as the frame took
	aheadIdle     = 10 * time.Second       // until the next look when there was nothing to do
	aheadLeave    = 2 * time.Second        // the same when the service may not be asked just now
	aheadWatch    = 100 * time.Millisecond // between two questions whether the frame in work may go on
	aheadSave     = 5 * time.Minute        // a save writes all frames of the title
	aheadAnnounce = time.Minute            // each new revision makes apps load their sheets again
	aheadGiveUp   = 4                      // failed frames of a title that gave none
	aheadAsks     = 2                      // times that the service is asked for a mark in one play
)

// PreviewAhead is where frames ahead of time come from. A store that has Held
// needs the other functions too, except Idle.
type PreviewAhead struct {
	Spacing time.Duration // between two frames from what is here, a multiple of the store's grid; 0 is off
	// MayWork says whether a frame may be made beside what the server does
	// now. It is asked before anything is looked at, and again and again while
	// a frame is in work.
	MayWork func(video *core.StreamInfo) bool
	// HeldParts is a cheap number that changes when more of a title gets here.
	HeldParts func(input string) int
	// Held returns the question whether the frame for a time can be made from
	// what is already here, or nil when no frame of the title can be. busy: a
	// frame somebody asked for is in the way, so nil says nothing.
	Held func(input string) (has func(at time.Duration) bool, busy bool)
	// HeldInput offers the keyframe for a time from what is already here.
	HeldInput func(ctx context.Context, input string, at time.Duration) (string, func(), error)
	// WholeFilm is the time between two frames of the parts that nobody has
	// watched, a multiple of the store's grid; 0 is off. It needs the two
	// functions below.
	WholeFilm time.Duration
	// SpareReady says whether the service behind input may be asked now for
	// something nobody waits for, and whether it ever may.
	SpareReady func(input string) (now, ever bool)
	// SpareInput is HeldInput for what is not here. It keeps a pace of its own.
	// asked reports that the service got a request. The error is
	// context.Canceled when it gave way.
	SpareInput func(ctx context.Context, input string, at time.Duration) (url string, done func(), asked bool, err error)
	// Idle hears each time that the worker found nothing to do.
	Idle func()
}

// previewAhead is the worker's state. Thumbnails.mu guards all but the
// functions.
type previewAhead struct {
	PreviewAhead
	titles  map[string]*aheadTitle
	parting map[string]*thumbEntry // out of memory but for frames that are not on disk yet
	working bool
	turns   uint64
	key     string             // the title in work, which stays in memory
	spare   bool               // the frame in work comes from the title's service
	cancel  context.CancelFunc // ends the frame in work
	wake    chan struct{}      // something ended or began
}

// aheadTitle is something that plays now.
type aheadTitle struct {
	viewers     []aheadViewer          // the last to report first
	looked      aheadLook              // the last look, which found nothing to do
	tried       map[time.Duration]bool // marks that failed get no other try in this play
	asked       map[time.Duration]int  // how often the service was asked for a mark in vain
	failed      int                    // frames in a row, until one works
	spareFailed int                    // the same of those from the service, also after one has worked
	worked      bool
	turn        uint64
	left        bool
}

type aheadViewer struct {
	src      core.TrickplaySource
	position time.Duration
}

// aheadLook is what decides about a look. Without a change there is no other.
type aheadLook struct {
	input    string
	position time.Duration
	parts    int
	spacing  time.Duration
}

// aheadFrames is what a title keeps of the frames made ahead of time until
// they are saved and told of. It outlives a play.
type aheadFrames struct {
	unsaved    time.Time // since when some are not on disk
	toneMapped bool
	told       *aheadTold // while some are held back, what apps were told before
	announced  time.Time
}

type aheadTold struct {
	coverage time.Duration
	slots    []byte
	revision uint64
}

func newPreviewAhead(o PreviewAhead) previewAhead {
	return previewAhead{PreviewAhead: o, titles: map[string]*aheadTitle{}, parting: map[string]*thumbEntry{}, wake: make(chan struct{}, 1)}
}

func (a *previewAhead) wakeLocked() {
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

// yieldLocked gives way to a frame that somebody asked for.
func (a *previewAhead) yieldLocked() {
	if a.cancel != nil {
		a.cancel()
	}
}

// leaveLocked ends the work for a title. The worker still saves its frames.
func (a *previewAhead) leaveLocked(key string) {
	title := a.titles[key]
	if title == nil {
		return
	}
	title.left = true
	if a.key == key {
		a.yieldLocked()
	}
	a.wakeLocked()
}

func (a *previewAhead) leaveAllLocked() {
	for key := range a.titles {
		a.leaveLocked(key)
	}
}

// TrickplayAhead implements core.TrickplayAhead.
func (t *Thumbnails) TrickplayAhead() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.aheadOnLocked()
}

func (t *Thumbnails) aheadOnLocked() bool {
	return t.heldOnLocked() || t.wholeOnLocked()
}

func (t *Thumbnails) heldOnLocked() bool {
	return t.ahead.Held != nil && t.aheadSpacingLocked(t.ahead.Spacing)
}

func (t *Thumbnails) wholeOnLocked() bool {
	return t.ahead.SpareInput != nil && t.aheadSpacingLocked(t.ahead.WholeFilm)
}

func (t *Thumbnails) aheadSpacingLocked(d time.Duration) bool {
	return t.demand && !t.disabled && !t.closed && d > 0 && d%t.interval == 0
}

// SetPreviewAhead changes both spacings from the next frame on. With both at
// zero the worker ends; the frames it made stay.
func (t *Thumbnails) SetPreviewAhead(spacing, wholeFilm time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ahead.Spacing, t.ahead.WholeFilm = spacing, wholeFilm
	if t.ahead.spare && !t.wholeOnLocked() {
		t.ahead.yieldLocked()
	}
	if !t.aheadOnLocked() {
		t.ahead.leaveAllLocked()
	}
	t.ahead.wakeLocked()
}

// LeaveTrickplayAhead says that nobody plays the title any more. Frames that
// somebody has asked for are still made.
func (t *Thumbnails) LeaveTrickplayAhead(releaseID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ahead.leaveLocked(releaseID)
}

// followPlay notes where a viewer is and starts the worker if there is none.
// Two viewers of the same copy share its frames.
func (t *Thumbnails) followPlay(src core.TrickplaySource) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.aheadOnLocked() || src.LocalLifetime != nil {
		return
	}
	title := t.ahead.titles[src.ReleaseID]
	if title == nil || title.left {
		title = &aheadTitle{tried: map[time.Duration]bool{}, asked: map[time.Duration]int{}}
		t.ahead.titles[src.ReleaseID] = title
		t.ahead.wakeLocked()
	}
	others := slices.DeleteFunc(slices.Clone(title.viewers), func(v aheadViewer) bool { return v.src.InputURL == src.InputURL })
	title.viewers = append([]aheadViewer{{src, src.AvailableUntil}}, others...)
	if t.ahead.working {
		return
	}
	t.ahead.working = true
	t.wg.Add(1)
	go t.makeAhead()
}

func (t *Thumbnails) makeAhead() {
	defer t.wg.Done()
	var rested time.Time // the end of the rest after the last frame
	for {
		keys, more := t.settleAhead()
		if !more {
			return
		}
		if left := time.Until(rested); left > 0 {
			// Something may have ended, which is settled at once.
			t.restAhead(left)
			continue
		}
		took, made, barred := time.Duration(0), false, false
		for _, key := range keys {
			var wait bool
			if took, made, wait = t.aheadFrame(key); made {
				break
			}
			barred = barred || wait
		}
		if made {
			rested = time.Now().Add(aheadRest * took)
			continue
		}
		if t.ahead.Idle != nil {
			t.ahead.Idle()
		}
		if barred {
			t.restAhead(aheadLeave)
		} else {
			t.restAhead(aheadIdle)
		}
	}
}

func (t *Thumbnails) restAhead(d time.Duration) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-t.ctx.Done():
	case <-timer.C:
	case <-t.ahead.wake:
	}
}

// settleAhead saves and tells of what is due, and forgets titles that are no
// longer playing. It returns the others in the order of their turns. Without
// any more to do it ends the worker.
func (t *Thumbnails) settleAhead() (keys []string, more bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	// A save lets go of the lock, and anything can change meanwhile. So what
	// counts is a pass without one.
	for t.settleOneLocked() {
	}
	for key := range t.ahead.titles {
		keys = append(keys, key)
	}
	// Several viewers take turns.
	slices.SortFunc(keys, func(a, b string) int {
		return cmp.Compare(t.ahead.titles[a].turn, t.ahead.titles[b].turn)
	})
	t.ahead.working = len(keys) > 0
	return keys, t.ahead.working
}

// settleOneLocked returns true after it has saved one title, and false when
// there is none to save.
func (t *Thumbnails) settleOneLocked() bool {
	for key, title := range t.ahead.titles {
		if title.left || t.closed {
			delete(t.ahead.titles, key)
		}
	}
	now := time.Now()
	for key, entry := range t.entries {
		done := t.ahead.titles[key] == nil
		if entry.ahead.told != nil && (done || now.Sub(entry.ahead.announced) >= aheadAnnounce) {
			entry.ahead.told, entry.ahead.announced = nil, now
		}
		if since := entry.ahead.unsaved; !since.IsZero() && (done || now.Sub(since) >= aheadSave) {
			t.saveAheadLocked(key, entry)
			return true
		}
	}
	for key, entry := range t.ahead.parting {
		t.saveAheadLocked(key, entry)
		if t.ahead.parting[key] == entry {
			delete(t.ahead.parting, key)
		}
		return true
	}
	return false
}

// saveAheadLocked writes the frames of a title without the lock. The title
// was read from disk before the first of them was made.
func (t *Thumbnails) saveAheadLocked(key string, entry *thumbEntry) {
	entry.ahead.unsaved = time.Time{}
	toneMapped := entry.ahead.toneMapped
	t.ahead.key = key // pushed out now, it would come back from the old file
	t.mu.Unlock()
	t.persistEntry(key, entry, toneMapped)
	t.mu.Lock()
	t.ahead.key = ""
}

// aheadFarthest is how far apart the first frames of a whole film are.
const aheadFarthest = 10 * time.Minute

// aheadOrder sorts the marks that have no frame: every tenth minute first, so
// that there is soon something everywhere, then every fifth, the other whole
// minutes and the ones between, each time the nearest to the viewer first.
func aheadOrder(missing []time.Duration, position time.Duration) {
	round := func(at time.Duration) int {
		return slices.IndexFunc([]time.Duration{aheadFarthest, 5 * time.Minute, core.TrickplayCoarseInterval, 1}, func(d time.Duration) bool { return at%d == 0 })
	}
	slices.SortFunc(missing, func(a, b time.Duration) int {
		return cmp.Or(cmp.Compare(round(a), round(b)), cmp.Compare((a-position).Abs(), (b-position).Abs()), cmp.Compare(b, a))
	})
}

// aheadMissing lists the marks without a frame, a spacing apart, that skip does
// not leave out.
func (t *Thumbnails) aheadMissing(key string, title *aheadTitle, v aheadViewer, spacing time.Duration, skip func(at time.Duration) bool) []time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	var frames map[time.Duration][]byte
	if entry := t.entries[key]; entry != nil {
		if entry.dead || entry.local {
			return nil
		}
		frames = entry.frames
	}
	if !t.aheadOnLocked() || title.left {
		return nil
	}
	var missing []time.Duration
	for _, at := range intervalSlots(v.src.Info.Duration, spacing) {
		if len(frames[at]) == 0 && !skip(at) {
			missing = append(missing, at)
		}
	}
	return missing
}

// aheadWork is one frame that can be made now.
type aheadWork struct {
	aheadViewer
	// pick chooses the mark. Asked again, it can choose another one.
	pick func() (at time.Duration, ok bool)
	// open offers the keyframe for it. asked: the title's service got a request.
	open  func(ctx context.Context, at time.Duration) (input string, done func(), asked bool, err error)
	spare bool // from the title's service
}

// heldWork finds a frame that can be made from what is already here.
func (t *Thumbnails) heldWork(key string, title *aheadTitle, v aheadViewer) *aheadWork {
	t.mu.Lock()
	on, last := t.heldOnLocked(), title.looked
	look := aheadLook{input: v.src.InputURL, position: v.position, spacing: t.ahead.Spacing}
	t.mu.Unlock()
	if !on {
		return nil
	}
	if look.parts = t.ahead.HeldParts(v.src.InputURL); look == last || !t.ahead.MayWork(v.src.Info.Video()) {
		return nil
	}
	held, busy := t.ahead.Held(v.src.InputURL)
	nothing := func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		title.looked = look
	}
	if held == nil {
		if !busy {
			nothing()
		}
		return nil
	}
	w := &aheadWork{aheadViewer: v, pick: func() (time.Duration, bool) {
		missing := t.aheadMissing(key, title, v, look.spacing, func(at time.Duration) bool { return title.tried[at] })
		aheadOrder(missing, v.position)
		if index := slices.IndexFunc(missing, held); index >= 0 {
			return missing[index], true
		}
		nothing()
		return 0, false
	}, open: func(ctx context.Context, at time.Duration) (string, func(), bool, error) {
		input, done, err := t.ahead.HeldInput(ctx, v.src.InputURL, at)
		return input, done, false, err
	}}
	if _, ok := w.pick(); !ok {
		return nil
	}
	return w
}

// spareWork finds a frame that the title's service may be asked for now. Any
// of the viewers will do, as long as the play is well. barred reports one that
// it may not be asked for just now.
func (t *Thumbnails) spareWork(key string, title *aheadTitle, viewers []aheadViewer) (work *aheadWork, barred bool) {
	t.mu.Lock()
	on, spacing := t.wholeOnLocked() && title.spareFailed < aheadGiveUp, t.ahead.WholeFilm
	entry := t.entries[key]
	restored := entry != nil && entry.previewRestored
	t.mu.Unlock()
	if !on {
		return nil, false
	}
	for _, v := range viewers {
		missing := func() []time.Duration {
			return t.aheadMissing(key, title, v, spacing, func(at time.Duration) bool { return title.tried[at] || title.asked[at] >= aheadAsks })
		}
		if len(missing()) == 0 {
			continue
		}
		now, ever := t.ahead.SpareReady(v.src.InputURL)
		if !ever {
			continue
		}
		if !now || !t.ahead.MayWork(v.src.Info.Video()) {
			// That changes soon. What is on disk may be all there is to make.
			barred = restored
			continue
		}
		return &aheadWork{aheadViewer: v, spare: true, pick: func() (time.Duration, bool) {
			missing := missing()
			if len(missing) == 0 {
				return 0, false
			}
			aheadOrder(missing, v.position)
			// Second tries come last.
			return slices.MinFunc(missing, func(a, b time.Duration) int { return cmp.Compare(title.asked[a], title.asked[b]) }), true
		}, open: func(ctx context.Context, at time.Duration) (string, func(), bool, error) {
			return t.ahead.SpareInput(ctx, v.src.InputURL, at)
		}}, barred
	}
	return nil, barred
}

// aheadFrame makes one frame of a title, from what is here if there is one.
// ok is false when there was nothing to do, or no leave to do it. barred is as
// for spareWork.
func (t *Thumbnails) aheadFrame(key string) (took time.Duration, ok, barred bool) {
	t.mu.Lock()
	title, asked := t.ahead.titles[key], len(t.running) > 0
	if title == nil || title.left || asked || title.failed >= aheadGiveUp && !title.worked {
		t.mu.Unlock()
		return 0, false, false
	}
	viewers := slices.Clone(title.viewers)
	t.mu.Unlock()
	viewers = slices.DeleteFunc(viewers, func(v aheadViewer) bool { return !t.aheadCurrent(key, title, v.src) })
	if len(viewers) == 0 {
		return 0, false, false
	}
	info := viewers[0].src.Info
	if info.KeyframesSource == "" || info.KeyframesSource == core.KeyframeIndexMP4STSS && indexedPreviewVideo(info) == nil {
		return 0, false, false // only a seek in the container could make these
	}
	work := t.heldWork(key, title, viewers[0])
	if work == nil {
		work, barred = t.spareWork(key, title, viewers)
	}
	if work == nil {
		return 0, false, barred
	}
	// Only now the title takes a place in memory.
	src := work.src
	ctx, done, ok := t.claimAhead(key, src.Info.Duration, work.spare)
	if !ok {
		return 0, false, barred
	}
	defer done()
	video := src.Info.Video()
	toneMapped := keepsHDR(video)
	t.mu.Lock()
	restored := t.entries[key].previewRestored
	t.mu.Unlock()
	if !restored && !t.restorePreview(key, toneMapped) {
		return 0, false, barred
	}
	at, ok := work.pick() // some may have been on disk
	if !ok || !t.ahead.MayWork(video) {
		return 0, false, barred
	}
	ctx, stop := t.watchAhead(ctx, video)
	defer stop()
	frame, took, sent, err := t.extractAhead(ctx, work, at)
	t.log.Debug("seek preview made ahead", "key", key, "slot", at, "position", work.position, "fromSource", work.spare, "asked", sent, "elapsed", took, "bytes", len(frame), "err", err)
	if ctx.Err() != nil || !t.aheadCurrent(key, title, src) || work.spare && errors.Is(err, context.Canceled) {
		if sent {
			t.mu.Lock()
			title.asked[at]++
			t.mu.Unlock()
		}
		return 0, false, work.spare // it gave way, and may try again
	}
	if len(frame) == 0 && !work.spare {
		// What is no longer here says nothing about the frame.
		if held, _ := t.ahead.Held(src.InputURL); held == nil || !held(at) {
			return took, true, false
		}
	}
	t.publishAhead(key, title, src.Info, at, frame, toneMapped, work.spare)
	return took, true, false
}

// aheadCurrent forgets a viewer whose source is gone. With the last one the
// work for the title ends.
func (t *Thumbnails) aheadCurrent(key string, title *aheadTitle, src core.TrickplaySource) bool {
	if previewSourceCurrent(t.ctx, src) {
		return true
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	title.viewers = slices.DeleteFunc(title.viewers, func(v aheadViewer) bool { return v.src.InputURL == src.InputURL })
	if t.ahead.titles[key] == title && len(title.viewers) == 0 {
		t.ahead.leaveLocked(key)
	}
	return false
}

// claimAhead takes the title into work unless somebody waits for a frame.
func (t *Thumbnails) claimAhead(key string, duration time.Duration, spare bool) (ctx context.Context, done func(), ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.aheadOnLocked() || len(t.running) > 0 {
		return nil, nil, false
	}
	entry := t.entryLocked(key)
	if entry.duration != duration {
		t.updatePreviewDurationLocked(key, entry, duration)
	}
	ctx, cancel := context.WithCancel(t.ctx)
	t.ahead.key, t.ahead.spare, t.ahead.cancel = key, spare, cancel
	t.evictLocked(key)
	return ctx, func() {
		cancel()
		t.mu.Lock()
		defer t.mu.Unlock()
		t.ahead.key, t.ahead.spare, t.ahead.cancel = "", false, nil
	}, true
}

// watchAhead ends the frame in work when something else needs the server.
func (t *Thumbnails) watchAhead(ctx context.Context, video *core.StreamInfo) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	t.wg.Go(func() {
		tick := time.NewTicker(aheadWatch)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if !t.ahead.MayWork(video) {
					cancel()
					return
				}
			}
		}
	})
	return ctx, cancel
}

// publishAhead stores a frame for every mark that shows its keyframe, or notes
// that it failed. A frame that is there already stays.
func (t *Thumbnails) publishAhead(key string, title *aheadTitle, info core.MediaInfo, at time.Duration, frame []byte, toneMapped, spare bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ahead.turns++
	title.turn = t.ahead.turns
	if !t.aheadOnLocked() || title.left {
		return
	}
	failed := &title.failed
	if spare {
		failed = &title.spareFailed
	}
	var start time.Duration
	if info.FormatStartTime != nil {
		start = *info.FormatStartTime
	}
	entry, now := t.entries[key], time.Now()
	told := entry.ahead.told
	if told == nil && now.Sub(entry.ahead.announced) < aheadAnnounce {
		told = &aheadTold{coverage: entry.coverageUntilLocked(0), slots: entry.slotsLocked(0), revision: entry.revision}
	}
	keyframe, stored := previewKeyframeIndex(info.Keyframes, at+start), false
	spacing := t.ahead.WholeFilm
	if t.heldOnLocked() {
		spacing = t.ahead.Spacing // whole minutes are among its marks
	}
	marks := intervalSlots(info.Duration, spacing)
	if !slices.Contains(marks, at) { // the spacing has changed meanwhile
		marks = append(marks, at)
	}
	for _, mark := range marks {
		if mark != at && (keyframe < 0 || previewKeyframeIndex(info.Keyframes, mark+start) != keyframe) {
			continue
		}
		if t.mergePreviewFrameLocked(key, mark, frame) {
			stored = true
		} else if len(entry.frames[mark]) != 0 {
			continue
		} else if spare {
			title.asked[mark]++
		} else {
			title.tried[mark] = true
		}
	}
	if *failed++; len(frame) != 0 && len(entry.frames[at]) != 0 { // or there was no room for it
		*failed, title.worked = 0, true
	}
	if !stored {
		return
	}
	entry.ahead.toneMapped = toneMapped
	if entry.ahead.unsaved.IsZero() {
		entry.ahead.unsaved = now
	}
	// The merge has told of the frame. Take that back for a while.
	if entry.ahead.told = told; told == nil {
		entry.ahead.announced = now
	}
}

// extractAhead makes the frame for a time as extractPreviews does for frames
// somebody asked for. It has no container seek to fall back to: that would ask
// the title's source as a play does. took is the time that kept the server
// busy, without that of waiting for the service.
func (t *Thumbnails) extractAhead(ctx context.Context, work *aheadWork, at time.Duration) (frame []byte, took time.Duration, asked bool, err error) {
	opening := ctx
	if !work.spare {
		var cancel context.CancelFunc
		opening, cancel = context.WithTimeout(ctx, t.frameTimeout)
		defer cancel()
	}
	started := time.Now()
	input, closeInput, asked, err := work.open(opening, at)
	if work.spare {
		started = time.Now()
	}
	if err == nil {
		defer closeInput()
		ctx, cancel := context.WithTimeout(ctx, t.frameTimeout)
		defer cancel()
		frame, err = t.extractAheadFrom(ctx, work.src, at, input)
	}
	return frame, time.Since(started), asked, err
}

func (t *Thumbnails) extractAheadFrom(ctx context.Context, src core.TrickplaySource, at time.Duration, input string) ([]byte, error) {
	dir, err := os.MkdirTemp("", "ether-preview-ahead-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	first := func(frames [][]byte, err error) ([]byte, error) {
		if len(frames) == 0 || len(frames[0]) == 0 {
			return nil, cmp.Or(err, core.ErrNotAvailable)
		}
		return frames[0], nil
	}
	if src.Info.KeyframesSource == core.KeyframeIndexMP4STSS {
		return first(t.extractPreviewPackets(ctx, src.Info, []time.Duration{at}, []string{input}, dir))
	}
	const prefix = "keyframe-"
	headers := previewCanSeekFromHeaders(src.Info)
	run := func() error {
		return t.runner.Run(ctx, Command{Path: t.ffmpegPath(), PreviewPriority: true,
			Args: previewCopyArgs(src.Info, []previewSource{{at: at, url: input, clip: true}}, dir, prefix, true, headers)})
	}
	if err = run(); err != nil && headers && ctx.Err() == nil {
		headers = false // unusual headers need the ordinary probe
		err = run()
	}
	if err != nil {
		return nil, err
	}
	if info, err := os.Stat(filepath.Join(dir, prefix+"0.mkv")); err != nil || info.Size() == 0 {
		return nil, errors.Join(errors.New("seek preview produced no keyframe"), err)
	}
	video := src.Info.Video()
	decoder := t.previewDecoder(video)
	decoder.strict = true
	return first(t.decodePreviewClips(ctx, dir, prefix, 1, []int{0}, decoder, headers, false, video))
}
