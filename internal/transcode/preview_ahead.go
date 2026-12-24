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
// falls behind end its frame at once, and after each frame it rests longer
// than the decoder ran. Without a play, or with the setting off, there is no
// worker.

const (
	aheadRest     = 4                // times as long as the frame took
	aheadIdle     = 10 * time.Second // until the next look when there was nothing to do
	aheadSave     = 5 * time.Minute  // a save writes all frames of the title
	aheadAnnounce = time.Minute      // each new revision makes apps load their sheets again
)

// PreviewAhead is where frames ahead of time come from.
type PreviewAhead struct {
	Spacing time.Duration // between two frames, a multiple of the store's grid; 0 is off
	// Capacity admits one frame or refuses at once. Its context ends when
	// something more important needs the processor.
	Capacity func(context.Context) (context.Context, func(), error)
	// Held returns the question whether the frame for a time can be made from
	// what is already here, or nil when no frame of the title can be.
	Held func(input string) func(at time.Duration) bool
	// HeldInput offers the keyframe for a time from what is already here.
	HeldInput func(ctx context.Context, input string, at time.Duration) (string, func(), error)
}

// previewAhead is the worker's state. Thumbnails.mu guards all but the
// functions.
type previewAhead struct {
	PreviewAhead
	titles  map[string]*aheadTitle
	working bool
	turns   uint64
	key     string             // the title in work, which stays in memory
	cancel  context.CancelFunc // ends the frame in work
	wake    chan struct{}
	now     func() time.Time
	// rest waits for d, or for wake if that is not nil.
	rest func(ctx context.Context, d time.Duration, wake <-chan struct{})
}

// aheadTitle is something that plays now.
type aheadTitle struct {
	src       core.TrickplaySource
	position  time.Duration
	tried     map[time.Duration]bool // each mark gets one try in a play
	turn      uint64
	left      bool
	dirty     bool // has frames that are not on disk
	saved     time.Time
	quiet     bool // has frames that no revision told of
	announced time.Time
}

func newPreviewAhead(o PreviewAhead) previewAhead {
	return previewAhead{PreviewAhead: o, titles: map[string]*aheadTitle{}, wake: make(chan struct{}, 1), now: time.Now, rest: aheadWait}
}

func aheadWait(ctx context.Context, d time.Duration, wake <-chan struct{}) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	case <-wake:
	}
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
	return t.demand && !t.disabled && !t.closed && t.ahead.Held != nil && t.ahead.Spacing > 0 && t.ahead.Spacing%t.interval == 0
}

// SetPreviewAhead changes the spacing from the next frame on. Zero ends the
// worker; the frames it made stay.
func (t *Thumbnails) SetPreviewAhead(spacing time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ahead.Spacing = spacing
	if !t.aheadOnLocked() {
		t.ahead.leaveAllLocked()
	}
}

// followPlay notes where a viewer is and starts the worker if there is none.
// Two viewers of the same copy share its frames; the last report counts.
func (t *Thumbnails) followPlay(src core.TrickplaySource) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.aheadOnLocked() || src.LocalLifetime != nil {
		return
	}
	title := t.ahead.titles[src.ReleaseID]
	if title == nil || title.left {
		title = &aheadTitle{tried: map[time.Duration]bool{}, saved: t.ahead.now()}
		t.ahead.titles[src.ReleaseID] = title
	}
	title.src, title.position = src, src.AvailableUntil
	if t.ahead.working {
		t.ahead.wakeLocked()
		return
	}
	t.ahead.working = true
	t.wg.Add(1)
	go t.makeAhead()
}

func (t *Thumbnails) makeAhead() {
	defer t.wg.Done()
	for {
		t.settleAhead()
		t.mu.Lock()
		if len(t.ahead.titles) == 0 {
			t.ahead.working = false
			t.mu.Unlock()
			return
		}
		keys := make([]string, 0, len(t.ahead.titles))
		for key := range t.ahead.titles {
			keys = append(keys, key)
		}
		// Several viewers take turns.
		slices.SortFunc(keys, func(a, b string) int {
			return cmp.Compare(t.ahead.titles[a].turn, t.ahead.titles[b].turn)
		})
		t.mu.Unlock()
		worked := false
		for _, key := range keys {
			took, ok := t.aheadFrame(key)
			if ok {
				t.ahead.rest(t.ctx, aheadRest*took, nil)
				worked = true
				break
			}
		}
		if !worked {
			t.ahead.rest(t.ctx, aheadIdle, t.ahead.wake)
		}
	}
}

// settleAhead saves and announces what is due, and forgets titles that are
// no longer playing.
func (t *Thumbnails) settleAhead() {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.ahead.now()
	for key, title := range t.ahead.titles {
		done := title.left || t.closed
		entry := t.entries[key]
		if entry != nil && title.quiet && (done || now.Sub(title.announced) >= aheadAnnounce) {
			title.quiet, title.announced = false, now
			t.bumpRevisionLocked(entry)
		}
		if entry != nil && title.dirty && (done || now.Sub(title.saved) >= aheadSave) {
			title.dirty, title.saved = false, now
			toneMapped := keepsHDR(title.src.Info.Video())
			t.ahead.key = key
			t.mu.Unlock()
			if t.restorePreview(key, toneMapped) {
				t.persistPreview(key, toneMapped)
			}
			t.mu.Lock()
			t.ahead.key = ""
		}
		// A new play of the title may have taken its place meanwhile.
		if done && t.ahead.titles[key] == title {
			delete(t.ahead.titles, key)
		}
	}
}

// aheadOrder sorts the marks that have no frame: those of whole minutes
// first, so that a slow server has something everywhere, then the ones
// between, each time the nearest to the viewer first.
func aheadOrder(missing []time.Duration, position time.Duration) {
	slices.SortFunc(missing, func(a, b time.Duration) int {
		if ca, cb := a%core.TrickplayCoarseInterval != 0, b%core.TrickplayCoarseInterval != 0; ca != cb {
			if ca {
				return 1
			}
			return -1
		}
		return cmp.Or(cmp.Compare((a-position).Abs(), (b-position).Abs()), cmp.Compare(b, a))
	})
}

func (t *Thumbnails) aheadMissing(key string, title *aheadTitle, src core.TrickplaySource) []time.Duration {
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
	for _, at := range intervalSlots(src.Info.Duration, t.ahead.Spacing) {
		if len(frames[at]) == 0 && !title.tried[at] {
			missing = append(missing, at)
		}
	}
	aheadOrder(missing, title.position)
	return missing
}

// aheadFrame makes one frame of a title. ok is false when there was nothing
// to do, or no leave to do it.
func (t *Thumbnails) aheadFrame(key string) (took time.Duration, ok bool) {
	t.mu.Lock()
	title := t.ahead.titles[key]
	if title == nil || title.left {
		t.mu.Unlock()
		return 0, false
	}
	src, position := title.src, title.position
	t.mu.Unlock()
	if !previewSourceCurrent(t.ctx, src) {
		t.mu.Lock()
		// The last viewer may have been followed by another meanwhile.
		title.left = title.left || title.src.InputURL == src.InputURL
		t.mu.Unlock()
		return 0, false
	}
	if src.Info.KeyframesSource == core.KeyframeIndexMP4STSS && indexedPreviewVideo(src.Info) == nil {
		return 0, false // only a seek in the container could make these
	}
	held := t.ahead.Held(src.InputURL)
	if held == nil {
		return 0, false
	}
	pick := func() (time.Duration, bool) {
		missing := t.aheadMissing(key, title, src)
		index := slices.IndexFunc(missing, held)
		if index < 0 {
			return 0, false
		}
		return missing[index], true
	}
	if _, ok := pick(); !ok {
		return 0, false
	}
	// Only now the title takes a place in memory.
	toneMapped := keepsHDR(src.Info.Video())
	ctx, cancel, ok := t.claimAhead(key, src.Info.Duration)
	if !ok {
		return 0, false
	}
	defer func() {
		cancel()
		t.mu.Lock()
		t.ahead.key, t.ahead.cancel = "", nil
		t.mu.Unlock()
	}()
	if !t.restorePreview(key, toneMapped) {
		return 0, false
	}
	at, ok := pick() // some may have been on disk
	if !ok {
		return 0, false
	}
	if t.ahead.Capacity != nil {
		admitted, release, err := t.ahead.Capacity(ctx)
		if err != nil {
			return 0, false
		}
		defer release()
		ctx = admitted
	}
	started := t.ahead.now()
	frame, err := t.extractHeldPreview(ctx, src, at)
	took = t.ahead.now().Sub(started)
	t.log.Debug("seek preview made ahead", "key", key, "slot", at, "position", position, "elapsed", took, "bytes", len(frame), "err", err)
	if ctx.Err() != nil || !previewSourceCurrent(ctx, src) {
		return 0, false // it gave way, and may try again
	}
	t.publishAhead(key, title, src.Info, at, frame)
	return took, true
}

// claimAhead takes the title into work unless somebody waits for a frame.
func (t *Thumbnails) claimAhead(key string, duration time.Duration) (context.Context, context.CancelFunc, bool) {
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
	return ctx, cancel, true
}

// publishAhead stores a frame for every mark that shows its keyframe. A frame
// that is there already stays.
func (t *Thumbnails) publishAhead(key string, title *aheadTitle, info core.MediaInfo, at time.Duration, frame []byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ahead.turns++
	title.turn = t.ahead.turns
	if !t.aheadOnLocked() || title.left {
		return
	}
	var start time.Duration
	if info.FormatStartTime != nil {
		start = *info.FormatStartTime
	}
	entry := t.entries[key]
	revision, now := entry.revision, t.ahead.now()
	keyframe, stored := previewKeyframeIndex(info.Keyframes, at+start), false
	for _, mark := range intervalSlots(info.Duration, t.ahead.Spacing) {
		if mark != at && (keyframe < 0 || previewKeyframeIndex(info.Keyframes, mark+start) != keyframe) {
			continue
		}
		title.tried[mark] = true
		stored = t.mergePreviewFrameLocked(key, mark, frame) || stored
	}
	if !stored {
		return
	}
	title.dirty = true
	if now.Sub(title.announced) < aheadAnnounce {
		entry.revision, title.quiet = revision, true
		return
	}
	title.announced, title.quiet = now, false
}

// extractHeldPreview makes the frame for a time from bytes that are already
// here, as extractPreviews does for frames somebody asked for. It has no
// container seek to fall back to: that would ask the title's source.
func (t *Thumbnails) extractHeldPreview(ctx context.Context, src core.TrickplaySource, at time.Duration) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, t.frameTimeout)
	defer cancel()
	input, closeInput, err := t.ahead.HeldInput(ctx, src.InputURL, at)
	if err != nil {
		return nil, err
	}
	defer closeInput()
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
	return first(t.decodePreviewClips(ctx, dir, prefix, 1, []int{0}, t.previewDecoder(video), headers, false, video))
}
