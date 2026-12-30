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

// Previews ahead of time. One worker for the whole server makes frames that
// nobody has asked for, while something plays. It stands behind everything
// else: a frame somebody asks for, a play that starts and a conversion that
// needs the processor end its frame at once, and after each frame it rests
// longer than the decoder ran. Without a play, or with the setting off, there
// is no worker.

const (
	aheadRest       = 4                      // times as long as the frame took
	aheadIdle       = 10 * time.Second       // until the next look when there was nothing to do
	aheadWatch      = 100 * time.Millisecond // between two questions whether the frame in work may go on
	aheadSave       = 5 * time.Minute        // a save writes all frames of the title
	aheadAnnounce   = time.Minute            // each new revision makes apps load their sheets again
	aheadFetchTries = 5                      // fetches that sent anything for one mark in a play
	aheadGiveUp     = 4                      // failed frames of a title that gave none
	aheadStored     = 10 * time.Second       // for reading another program's preview

	aheadSetup time.Duration = -1 // stands for the setup among the marks of a fetch
)

// PreviewAhead is where frames ahead of time come from. A store that has Held
// needs the other functions too, except Fetch, Setup, Own, Stored, Playing and Idle.
type PreviewAhead struct {
	Spacing time.Duration // between two frames, a multiple of the store's grid; 0 is off
	// MayWork says whether a frame may be made beside what the server does
	// now. It is asked before anything is looked at, and again and again while
	// a frame is in work.
	MayWork func(video *core.StreamInfo) bool
	// MaySave can skip persistence without preventing frame extraction.
	MaySave func() bool
	// WatchPlayback cancels an ahead frame as soon as a play starts.
	WatchPlayback func(context.Context) (context.Context, context.CancelFunc)
	// HeldParts is a cheap number that changes when more of a title gets here.
	HeldParts func(input string) int
	// Held returns the question whether the frame for a time can be made from
	// what is already here, or nil when no frame of the title can be. busy: a
	// frame somebody asked for is in the way, so nil says nothing.
	Held func(input string) (has func(at time.Duration) bool, busy bool)
	// HeldInput offers the keyframe for a time from what is already here.
	HeldInput func(ctx context.Context, input string, at time.Duration) (string, func(), error)
	// Fetch asks for missing pieces. It returns the number of requests
	// sent, including redirects, even on error. Each fetch that sent anything uses one try.
	Fetch func(ctx context.Context, input string, at time.Duration) (int, error)
	// Setup looks for the decoder's setup of an MP4 whose facts lack it, in
	// what is here. With fetch it may ask for one missing piece like Fetch,
	// once in a play. The next report brings what was found.
	// errors.ErrUnsupported: there is none.
	Setup func(ctx context.Context, input string, fetch bool) (int, error)
	// Own returns the key of a local file that may have frames made ahead of
	// time, for whole minutes only, whether that may happen now, and how long
	// the local files still rest. It must not wait for the file. Without Own no
	// local file has any.
	Own func(input string) (key string, now bool, rest time.Duration)
	// Missing hears for which of these minutes no frame is there yet.
	Missing func(input string, minutes []time.Duration)
	// Stored is ThumbOptions.StoredPreview within the limits of such a file.
	// errors.ErrUnsupported: this file can't be asked ahead of time.
	Stored func(ctx context.Context, input string) (string, error)
	// Playing breaks ties between viewers of the same copy.
	Playing func(input string) bool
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
	cancel  context.CancelFunc // ends the frame in work
	wake    chan struct{}      // something ended or began
	restore chan struct{}      // at most one speculative disk read, even after cancellation
	stored  chan struct{}      // the same in another program's folder
}

// aheadTitle is something that plays now.
type aheadTitle struct {
	src        core.TrickplaySource
	position   time.Duration
	looked     [2]aheadLook           // last empty looks for minutes and finer frames
	tried      map[time.Duration]bool // marks that failed get no other try in this play
	fetches    map[time.Duration]int  // held frames remain eligible after the last fetch
	setbacks   map[time.Duration]int  // fetches that left the asked range incomplete
	setups     map[string]aheadSearch // for the setup, by the play's input
	fetchAfter time.Time              // or the end of a local file's rest
	full       bool
	failed     int // frames in a row, until one works
	worked     bool
	turn       uint64
	left       bool
}

// aheadSearch is how far the search for a play's setup is. Viewers of one title
// share its pictures, but each play has its own try.
type aheadSearch int

const (
	setupMayFetch aheadSearch = iota
	setupHeldOnly
	setupOver
)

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
	unsaved    time.Time              // since when some are not on disk
	pending    map[time.Duration]bool // generated ahead, unrequested and not yet stored
	rough      map[time.Duration]bool // of a local file: the keyframe before the mark, not the mark itself
	toneMapped bool
	told       *aheadTold // while some are held back, what apps were told before
	announced  time.Time
}

// markRough: whoever points at a local file gets each mark exactly. So a rough
// frame answers for its own mark only, and a better one replaces it.
func (a *aheadFrames) markRough(at time.Duration) {
	if a.rough == nil {
		a.rough = make(map[time.Duration]bool)
	}
	a.rough[at] = true
}

type aheadTold struct {
	coverage time.Duration
	slots    []byte
	revision uint64
}

func newPreviewAhead(o PreviewAhead) previewAhead {
	return previewAhead{PreviewAhead: o, titles: map[string]*aheadTitle{}, parting: map[string]*thumbEntry{}, wake: make(chan struct{}, 1), restore: make(chan struct{}, 1), stored: make(chan struct{}, 1)}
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

// TrickplayAheadFollowing reports whether the worker still follows this
// position. A settings change, end of play or another viewer can replace it.
func (t *Thumbnails) TrickplayAheadFollowing(key, input string, at time.Duration) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	title := t.ahead.titles[key]
	return t.aheadOnLocked() && title != nil && !title.left && title.src.InputURL == input && title.position == at
}

// TrickplayAheadOwn returns the key to follow a play of this local file with,
// or "" to leave it alone.
func (t *Thumbnails) TrickplayAheadOwn(input string) string {
	if t.ahead.Own == nil || !t.TrickplayAhead() {
		return ""
	}
	key, _, _ := t.ahead.Own(input)
	return key
}

func (t *Thumbnails) aheadOnLocked() bool {
	return t.previewDisk != nil && t.demand && !t.disabled && !t.closed && t.ahead.Held != nil && t.ahead.Spacing > 0 && t.ahead.Spacing%t.interval == 0
}

// SetPreviewAhead changes the spacing from the next frame on. Zero ends the
// worker; the frames it made stay.
func (t *Thumbnails) SetPreviewAhead(spacing time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if spacing != t.ahead.Spacing && t.ahead.Fetch != nil {
		t.ahead.yieldLocked()
	}
	t.ahead.Spacing = spacing
	if !t.aheadOnLocked() {
		t.ahead.leaveAllLocked()
	}
}

// LeaveTrickplayAhead says that nobody plays the title any more. Frames that
// somebody has asked for are still made.
func (t *Thumbnails) LeaveTrickplayAhead(releaseID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ahead.leaveLocked(releaseID)
}

// followPlay notes where a viewer is and starts the worker if there is none.
// Two viewers share frames. Prefer a playing viewer, then the last report.
func (t *Thumbnails) followPlay(src core.TrickplaySource) {
	if src.LocalLifetime != nil && t.TrickplayAheadOwn(src.InputURL) != src.ReleaseID {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.aheadOnLocked() {
		return
	}
	title := t.ahead.titles[src.ReleaseID]
	if playing := t.ahead.Playing; playing != nil && title != nil && !title.left && title.src.InputURL != src.InputURL {
		// Never call playback under the thumbnail lock. A newer report
		// or a settings change can arrive while we ask.
		previous := title.src.InputURL
		t.mu.Unlock()
		keep := !playing(src.InputURL) && playing(previous)
		t.mu.Lock()
		if keep || !t.aheadOnLocked() || title.left || t.ahead.titles[src.ReleaseID] != title || title.src.InputURL != previous {
			return
		}
	}
	if title == nil || title.left {
		title = &aheadTitle{tried: map[time.Duration]bool{}, fetches: map[time.Duration]int{}, setbacks: map[time.Duration]int{}, setups: map[string]aheadSearch{}}
		t.ahead.titles[src.ReleaseID] = title
		t.ahead.wakeLocked()
	}
	title.src, title.position = src, src.AvailableUntil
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
		took, made := time.Duration(0), false
		// Whole minutes across all titles take priority over finer
		// steps. Without fetching, keep the original single pass.
		first := heldMinutes
		if t.ahead.Fetch == nil {
			first = heldFrames
		}
		for pass := first; pass <= heldFrames && !made; pass++ {
			for _, key := range keys {
				if took, made = t.aheadFrame(key, pass); made {
					break
				}
			}
		}
		if made {
			rested = time.Now().Add(aheadRest * took)
			continue
		}
		if t.ahead.Idle != nil {
			t.ahead.Idle()
		}
		delay := aheadIdle
		t.mu.Lock()
		for _, title := range t.ahead.titles {
			if !title.fetchAfter.IsZero() {
				delay = min(delay, time.Until(title.fetchAfter))
			}
		}
		t.mu.Unlock()
		t.restAhead(delay)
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
	t.persistEntry(key, entry, toneMapped, true)
	t.mu.Lock()
	t.ahead.key = ""
}

// aheadOrder sorts the marks that have no frame: those of whole minutes
// first, so that a slow server has something everywhere, then the ones
// between, each time the nearest to the viewer first.
func aheadOrder(missing []time.Duration, position time.Duration) {
	aheadOrderBy(missing, position, core.TrickplayCoarseInterval, nil)
}

func aheadOrderBy(missing []time.Duration, position, first time.Duration, setbacks map[time.Duration]int) {
	slices.SortFunc(missing, func(a, b time.Duration) int {
		if n := cmp.Compare(setbacks[a], setbacks[b]); n != 0 {
			return n
		}
		if ca, cb := a%first != 0, b%first != 0; ca != cb {
			if ca {
				return 1
			}
			return -1
		}
		return cmp.Or(cmp.Compare((a-position).Abs(), (b-position).Abs()), cmp.Compare(b, a))
	})
}

type aheadPass int

const (
	heldMinutes aheadPass = iota
	fetchMinutes
	heldFrames
)

func (t *Thumbnails) aheadMissing(key string, title *aheadTitle, src core.TrickplaySource, pass aheadPass) []time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	own := src.LocalLifetime != nil
	var frames map[time.Duration][]byte
	if entry := t.entries[key]; entry != nil {
		if entry.dead || entry.local && !own {
			return nil
		}
		frames = entry.frames
	}
	if !t.aheadOnLocked() || title.left {
		return nil
	}
	var missing []time.Duration
	spacing := t.ahead.Spacing
	if own || pass != heldFrames {
		spacing = core.TrickplayCoarseInterval
	}
	for _, at := range intervalSlots(src.Info.Duration, spacing) {
		if at%t.ahead.Spacing != 0 || pass == fetchMinutes && title.fetches[at] >= aheadFetchTries {
			continue
		}
		if pass == heldFrames && t.ahead.Fetch != nil && at%core.TrickplayCoarseInterval == 0 {
			continue
		}
		if len(frames[at]) == 0 && !title.tried[at] {
			missing = append(missing, at)
		}
	}
	if pass == fetchMinutes {
		aheadOrderBy(missing, title.position, 10*time.Minute, title.setbacks)
	} else {
		aheadOrder(missing, title.position)
	}
	return missing
}

// aheadFrame makes one frame of a title. ok is false when there was nothing
// to do, or no leave to do it.
func (t *Thumbnails) aheadFrame(key string, pass aheadPass) (took time.Duration, ok bool) {
	fetch := pass == fetchMinutes
	slot := 0
	if pass == heldFrames {
		slot = 1
	}
	t.mu.Lock()
	title, asked := t.ahead.titles[key], len(t.running) > 0
	own := title != nil && title.src.LocalLifetime != nil
	if own && (fetch || pass == heldFrames && t.ahead.Fetch != nil) {
		t.mu.Unlock()
		return 0, false // all in the first pass
	}
	if title == nil || title.left || fetch && (title.full || time.Now().Before(title.fetchAfter)) {
		t.mu.Unlock()
		return 0, false
	}
	if fetch || own {
		title.fetchAfter = time.Time{}
	}
	src, last, gaveUp := title.src, title.looked[slot], title.failed >= aheadGiveUp && !title.worked
	look := aheadLook{input: src.InputURL, position: title.position, spacing: t.ahead.Spacing}
	t.mu.Unlock()
	if !t.aheadCurrent(key, title, src) || asked || gaveUp || src.Info.KeyframesSource == "" {
		return 0, false
	}
	if src.Info.KeyframesSource == core.KeyframeIndexMP4STSS && indexedPreviewVideo(src.Info) == nil {
		if src.LocalLifetime != nil || t.ahead.Setup == nil || pass == heldFrames && t.ahead.Fetch != nil || !LacksPreviewSetup(src.Info) {
			return 0, false // only a seek in the container could make these
		}
		return 0, t.findAheadSetup(key, title, src, look, fetch)
	}
	video := src.Info.Video()
	if !fetch {
		look.parts = t.ahead.HeldParts(src.InputURL)
		if look == last {
			return 0, false
		}
	}
	resting := func() bool {
		if !own {
			return false
		}
		_, _, rest := t.ahead.Own(src.InputURL)
		if rest <= 0 {
			return false
		}
		// The other titles go on meanwhile.
		t.mu.Lock()
		title.fetchAfter = time.Now().Add(rest)
		t.mu.Unlock()
		return true
	}
	mayWork := func() bool {
		if !t.ahead.MayWork(video) {
			return false
		}
		if !own {
			return true
		}
		_, now, _ := t.ahead.Own(src.InputURL)
		return now
	}
	if !mayWork() || resting() {
		return 0, false
	}
	held, busy := t.ahead.Held(src.InputURL)
	if held == nil {
		t.mu.Lock()
		defer t.mu.Unlock()
		if !fetch && !busy {
			title.looked[slot] = look
		}
		return 0, false
	}
	pick := func() (time.Duration, bool) {
		missing := t.aheadMissing(key, title, src, pass)
		if own && t.ahead.Missing != nil {
			t.ahead.Missing(src.InputURL, missing)
		}
		for _, at := range missing {
			if held(at) != fetch {
				return at, true
			}
		}
		if !fetch {
			t.mu.Lock()
			title.looked[slot] = look
			t.mu.Unlock()
		}
		return 0, false
	}
	if _, ok := pick(); !ok {
		return 0, false
	}
	// Only now the title takes a place in memory.
	ctx, done, ok := t.claimAhead(key, src.Info.Duration)
	if !ok {
		return 0, false
	}
	defer done()
	ctx, stop := t.watchAhead(ctx, mayWork)
	defer stop()
	toneMapped := keepsHDR(video)
	if own && !t.loadStoredAhead(ctx, src) {
		resting()
		return 0, false
	}
	t.mu.Lock()
	restored := t.entries[key].previewRestored
	t.mu.Unlock()
	if !restored && !t.restorePreviewFrom(ctx, key, toneMapped, false, t.readAheadPreview) {
		t.mu.Lock()
		if ctx.Err() == nil && !title.left {
			title.failed++
		}
		t.mu.Unlock()
		return 0, false
	}
	at, ok := pick() // some may have been on disk
	if !ok || !mayWork() {
		return 0, false
	}
	if ctx.Err() != nil {
		return 0, false
	}
	if fetch {
		ready := t.fetchAhead(ctx, title, look, at, func(ctx context.Context) (int, error) {
			return t.ahead.Fetch(ctx, look.input, at)
		}, held)
		if !ready || !mayWork() || !t.aheadCurrent(key, title, src) {
			return 0, true
		}
	}
	started := time.Now()
	frame, opening, err := t.extractHeldPreview(ctx, src, at)
	took = time.Since(started)
	if own {
		took -= opening // the file has its own rest, and streamed titles wait for the decoder's alone
	}
	if left, ok := errors.AsType[*leftBehind](err); ok {
		// This worker stays occupied until the old decoder is really gone.
		// Closing the store does not have to wait for an unresponsive driver.
		select {
		case <-left.gone:
		case <-t.ctx.Done():
		}
		return 0, false
	}
	t.log.Debug("seek preview made ahead", "key", key, "slot", at, "position", look.position, "elapsed", took, "bytes", len(frame), "err", err)
	if ctx.Err() != nil || !t.aheadCurrent(key, title, src) {
		return 0, false // it gave way, and may try again
	}
	if own && errors.Is(err, core.ErrPreviewBusy) {
		resting() // with the picture half read
		return 0, false
	}
	if len(frame) == 0 && !own {
		// What is no longer here says nothing about the frame.
		if held, _ = t.ahead.Held(src.InputURL); held == nil || !held(at) {
			return took, true
		}
	}
	t.publishAhead(key, title, src.Info, at, frame, toneMapped, fetch)
	return took, true
}

// findAheadSetup looks for what the title's facts lack. It returns true when it
// has spent the title's turn on a fetch.
func (t *Thumbnails) findAheadSetup(key string, title *aheadTitle, src core.TrickplaySource, look aheadLook, fetch bool) bool {
	video := src.Info.Video()
	if !t.ahead.MayWork(video) {
		return false
	}
	if !fetch {
		look.parts = t.ahead.HeldParts(src.InputURL)
	}
	t.mu.Lock()
	search := title.setups[src.InputURL]
	skip := search == setupOver || fetch && search != setupMayFetch
	if !fetch {
		skip = skip || look == title.looked[0]
		title.looked[0] = look
	}
	t.mu.Unlock()
	if skip {
		return false
	}
	ctx, done, ok := t.claimAhead(key, src.Info.Duration)
	if !ok {
		return false
	}
	defer done()
	ctx, stop := t.watchAhead(ctx, func() bool { return t.ahead.MayWork(video) })
	defer stop()
	ask := func(ctx context.Context) (int, error) {
		return t.ahead.Setup(ctx, src.InputURL, fetch)
	}
	if fetch {
		found := t.fetchAhead(ctx, title, look, aheadSetup, ask, func(time.Duration) bool { return true })
		t.mu.Lock()
		if found {
			search = setupOver // the next report brings it
		} else if title.fetches[aheadSetup] > 0 {
			search = setupHeldOnly
		}
		delete(title.fetches, aheadSetup)
		delete(title.setbacks, aheadSetup)
		t.mu.Unlock()
	} else {
		if _, err := ask(ctx); errors.Is(err, errors.ErrUnsupported) {
			search = setupOver
		}
	}
	t.mu.Lock()
	title.setups[src.InputURL] = search
	t.mu.Unlock()
	return fetch
}

// fetchAhead spends the turn before giving the source a chance to yield.
// The source sets the pace. Leave its gap free for held frames and
// count only the decoder's time towards the rest.
func (t *Thumbnails) fetchAhead(ctx context.Context, title *aheadTitle, look aheadLook, at time.Duration, ask func(context.Context) (int, error), held func(time.Duration) bool) bool {
	t.mu.Lock()
	if title.left || title.src.InputURL != look.input || look.spacing != t.ahead.Spacing {
		t.mu.Unlock()
		return false
	}
	t.ahead.turnLocked(title)
	t.mu.Unlock()

	sent, err := ask(ctx)
	ready := err == nil && ctx.Err() == nil && held(at)
	t.mu.Lock()
	defer t.mu.Unlock()
	if sent > 0 {
		title.fetches[at]++
		if !ready {
			// A silent or interrupted place falls behind. A keyframe that
			// turned out to be longer keeps its turn for the rest.
			title.setbacks[at]++
		}
	}
	switch next := core.SourceRetryAt(err); {
	case errors.Is(err, core.ErrPreviewFull):
		title.full = true
	case errors.Is(err, errors.ErrUnsupported):
		title.fetches[at] = aheadFetchTries
	case !next.IsZero():
		title.fetchAfter = next
		if !title.fetchAfter.After(time.Now()) {
			title.fetchAfter = time.Now().Add(aheadWatch)
		}
	case sent == 0 && errors.Is(err, context.Canceled):
		// A play cut in before anything was sent. The pace covers the dial.
		title.fetchAfter = time.Now().Add(time.Second)
	case errors.Is(err, core.ErrDebridThrottled), errors.Is(err, core.ErrPreviewRefused), sent == 0 && !ready:
		title.fetchAfter = time.Now().Add(aheadIdle)
	default:
		title.looked = [2]aheadLook{}
	}
	return ready
}

// A filesystem call can outlive cancellation. Only the optional reader
// remains in that case, and a later restore cannot start another disk read.
func (t *Thumbnails) readAheadPreview(ctx context.Context, path string) (*BIF, error) {
	select {
	case t.ahead.restore <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	type result struct {
		bif *BIF
		err error
	}
	finished := make(chan result, 1)
	go func() {
		defer func() { <-t.ahead.restore }()
		bif, err := t.readPreviewContext(ctx, path)
		if bif != nil && ctx.Err() == nil {
			_ = os.Chtimes(path, time.Now(), time.Now())
		}
		finished <- result{bif, err}
	}()
	select {
	case result := <-finished:
		return result.bif, result.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// loadStoredAhead is loadStoredPreview for the worker. Where another program's
// preview covers the title, nothing is left to make. It returns false when the
// frame in work has to wait, but never waits for a folder that hangs.
func (t *Thumbnails) loadStoredAhead(ctx context.Context, src core.TrickplaySource) bool {
	if t.storedPreview == nil || t.ahead.Stored == nil {
		return true
	}
	t.mu.Lock()
	loaded := t.entries[src.ReleaseID].storedLoaded
	known := t.storedPathLocked(src)
	path, done := known.path, known.done
	t.mu.Unlock()
	if loaded {
		return true
	}
	if !done {
		var err error
		path, err = t.ahead.Stored(ctx, src.InputURL)
		if errors.Is(err, errors.ErrUnsupported) {
			return true // whoever points asks for it
		}
		if err != nil {
			return false
		}
		t.knowStoredPath(known, path)
	}
	if path == "" {
		return true
	}
	select {
	case t.ahead.stored <- struct{}{}:
	default:
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, aheadStored)
	defer cancel()
	finished := make(chan *BIF, 1)
	go func() {
		defer func() { <-t.ahead.stored }()
		bif, err := t.readPreviewContext(ctx, path)
		if err != nil {
			t.log.Debug("read stored seek previews", "err", err)
		}
		finished <- bif
	}()
	select {
	case <-ctx.Done():
		return false
	case bif := <-finished:
		if ctx.Err() != nil {
			return false
		}
		if bif != nil && bif.Len() != 0 {
			t.useStoredPreview(src, bif)
		}
		return true
	}
}

// aheadCurrent ends the work for a title whose source is gone or whose local
// file is to be left alone, unless another viewer has come with another one.
func (t *Thumbnails) aheadCurrent(key string, title *aheadTitle, src core.TrickplaySource) bool {
	if previewSourceCurrent(t.ctx, src) && (src.LocalLifetime == nil || t.TrickplayAheadOwn(src.InputURL) == key) {
		return true
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.ahead.titles[key] == title && title.src.InputURL == src.InputURL {
		t.ahead.leaveLocked(key)
	}
	return false
}

// claimAhead takes the title into work unless somebody waits for a frame.
func (t *Thumbnails) claimAhead(key string, duration time.Duration) (ctx context.Context, done func(), ok bool) {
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
	t.ahead.key, t.ahead.cancel = key, cancel
	t.evictLocked(key)
	return ctx, func() {
		cancel()
		t.mu.Lock()
		defer t.mu.Unlock()
		t.ahead.key, t.ahead.cancel = "", nil
	}, true
}

// watchAhead ends the frame in work when something else needs the server.
func (t *Thumbnails) watchAhead(ctx context.Context, mayWork func() bool) (context.Context, context.CancelFunc) {
	endPlaybackWatch := func() {}
	if watch := t.ahead.WatchPlayback; watch != nil {
		ctx, endPlaybackWatch = watch(ctx)
	}
	ctx, cancel := context.WithCancel(ctx)
	t.wg.Go(func() {
		tick := time.NewTicker(aheadWatch)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if !mayWork() {
					cancel()
					return
				}
			}
		}
	})
	return ctx, func() {
		cancel()
		endPlaybackWatch()
	}
}

func (a *previewAhead) turnLocked(title *aheadTitle) {
	a.turns++
	title.turn = a.turns
}

// publishAhead stores a frame for every mark that shows its keyframe, or notes
// that it failed. A frame that is there already stays.
func (t *Thumbnails) publishAhead(key string, title *aheadTitle, info core.MediaInfo, at time.Duration, frame []byte, toneMapped, fetched bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !fetched {
		t.ahead.turnLocked(title)
	}
	if !t.aheadOnLocked() || title.left {
		return
	}
	if title.failed++; len(frame) != 0 {
		title.failed, title.worked = 0, true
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
	spacing := t.ahead.Spacing
	if entry.local {
		spacing = core.TrickplayCoarseInterval // the marks between stay exact
	}
	for _, mark := range intervalSlots(info.Duration, spacing) {
		if mark != at && (keyframe < 0 || previewKeyframeIndex(info.Keyframes, mark+start) != keyframe) {
			continue
		}
		if t.mergePreviewFrameLocked(key, mark, frame) {
			if entry.ahead.pending == nil {
				entry.ahead.pending = make(map[time.Duration]bool)
			}
			entry.ahead.pending[mark] = true
			if entry.local {
				entry.ahead.markRough(mark)
			}
			stored = true
		} else if len(entry.frames[mark]) == 0 {
			title.tried[mark] = true
		}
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

// extractHeldPreview makes the frame for a time from bytes that are already
// here, as extractPreviews does for frames somebody asked for. It has no
// container seek to fall back to: that would ask the title's source.
func (t *Thumbnails) extractHeldPreview(ctx context.Context, src core.TrickplaySource, at time.Duration) (frame []byte, opening time.Duration, err error) {
	ctx, cancel := context.WithTimeout(ctx, t.frameTimeout)
	defer cancel()
	started := time.Now()
	input, closeInput, err := t.ahead.HeldInput(ctx, src.InputURL, at)
	opening = time.Since(started)
	if err != nil {
		return nil, opening, err
	}
	defer closeInput()
	frame, err = t.decodeHeldPreview(ctx, src, at, input)
	return frame, opening, err
}

func (t *Thumbnails) decodeHeldPreview(ctx context.Context, src core.TrickplaySource, at time.Duration, input string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(t.cacheDir, 0700); err != nil {
		return nil, err
	}
	// Leave room for the single copied frame, decoder output and optional LUT.
	if !t.previewDisk.hasDiskRoom(20 << 20) {
		return nil, core.ErrNotAvailable
	}
	dir := filepath.Join(t.cacheDir, aheadPreviewScratch)
	if err := os.Mkdir(dir, 0700); err != nil {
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
	err := run()
	if err != nil && headers && ctx.Err() == nil {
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
