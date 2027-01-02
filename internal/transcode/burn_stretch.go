package transcode

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/container/ebml"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/subtitles"
)

// The subtitles filter loads its script once, when a run starts. Collecting
// every line of a film for it costs one request to the source per line, more
// than a thousand before the first picture, and a debrid service answers that
// with a pause of minutes. A run therefore burns one stretch of the title: only
// the lines shown in it are read, the run ends where they end, and the next
// run continues there with the next stretch, read while this one was encoded.
const (
	// burnFirstStretch is read while somebody waits for the picture.
	burnFirstStretch = time.Minute
	burnStretchLen   = 5 * time.Minute
	// A track without an index is found by reading the file itself.
	burnUnindexedStretch = 2 * time.Minute
	// Muxers may write a line this much later than the picture it belongs to.
	burnInterleave = 10 * time.Second
	// A line that began this long before a stretch is looked for when the index
	// doesn't say how long its lines are shown.
	burnLookback = 30 * time.Second
	// A run on a script that is already there gets at least this much of it.
	burnMinRest = 20 * time.Second
	// burnReaders bounds the requests in flight.
	burnReaders = 4
	// A source that refused lines is asked again after the time it named, at
	// least after a rest, and by one read ahead at most this often.
	burnRest       = 15 * time.Second
	burnAheadTries = 3
	// A player that already waits for the next piece waits this long for lines.
	burnPatience = 8 * time.Second
)

// burnStretch is the part of the title whose lines a run needs.
type burnStretch struct {
	from, to time.Duration
	index    *burnIndex
	ahead    bool // nobody waits for it yet
}

// burnScript is a stretch that is ready in the session's directory.
type burnScript struct {
	from, to    time.Duration
	path, fonts string
}

// burnTrack is what a session knows about the text track it burns.
type burnTrack struct {
	key     string
	index   *burnIndex
	scripts []burnScript
	ahead   context.CancelFunc // ends the read for the next stretch

	// The source refused lines: why, and when it may be asked again.
	refused error
	retryAt time.Time
	// The last run on this track ends before this segment.
	joinAt, joinTrack int
	waitingSince      time.Time // since when a run waits for lines
	startDue          int       // segment+1 of a start that is due when the source may be asked again
	waits             int       // how often the source refused meanwhile

	// Runs from first to last are one start: each stepped back for its lines and
	// the next one at the same place took over what waited for it.
	first, last int
	steppedBack bool // the last of them did, too
}

// burnWaitError means that a run waits for its lines while the player still has
// something to play.
type burnWaitError struct{ cause error }

func (e *burnWaitError) Error() string { return "waiting for subtitle lines: " + e.cause.Error() }
func (e *burnWaitError) Unwrap() error { return e.cause }

// burnIndex is where a Matroska file keeps the lines of one text track.
type burnIndex struct {
	mu       sync.Mutex
	loaded   bool
	hasLines atomic.Bool // readable while the index is being read
	track    mkvTrack
	scale    uint64
	lines    []indexedLine
	clusters *pgsIndex // without lines: where the clusters are
	segStart int64
	frame    frameDecoding
	head     []byte
	// Lines that stand past the end of the stretch they were read for. The next
	// stretch needs them however long ago they began.
	carried []subtitles.Cue

	fontMu   sync.Mutex
	fontDir  string
	fonts    map[int]bool    // attachments in fontDir
	families map[string]bool // font names already looked for
}

// planTextBurnLocked chooses the stretch for a run at seg and ends the run
// where the stretch does. Without a stretch the whole track is burned.
func (s *Session) planTextBurnLocked(spec *runSpec, rp *runPlan, seg int, warm bool) {
	sub := spec.embeddedTextBurn()
	// The owner's own files answer any number of reads.
	if sub == nil || !isNetworkURL(spec.Input) || strings.HasPrefix(s.releaseID, core.LocalCatalogueSourcePrefix) || spec.LiveInput || spec.ArchiveInput || s.total <= 0 || s.measuredMKV && !s.measuredMKVFull || s.info.Duration <= 0 {
		return
	}
	spec.JoinedRuns = true
	key := fmt.Sprintf("%s\x00%d\x00%s", cmp.Or(s.releaseID, spec.Input), sub.Index, sub.Codec)
	if s.burn == nil || s.burn.key != key {
		if s.burn != nil && s.burn.ahead != nil {
			s.burn.ahead()
		}
		s.burn = &burnTrack{key: key, index: &burnIndex{}}
	}
	if s.burn.ahead != nil && !warm {
		// Somebody may wait for this run. It doesn't wait for a read behind
		// the player's.
		s.burn.ahead()
		s.burn.ahead = nil
	}
	if script := s.burn.scriptFor(spec.Start, s.info.Duration); script != nil {
		spec.TextBurnPath, spec.TextBurnFonts = script.path, script.fonts
		s.endRunAtLocked(rp, seg, script.to)
		return
	}
	length := burnFirstStretch
	if seg > 0 && slices.ContainsFunc(s.burn.scripts, func(b burnScript) bool { return b.to == spec.Start }) {
		length = s.burn.index.stretch()
	}
	spec.burn = s.burnStretchLocked(spec.Start, seg, length)
	s.endRunAtLocked(rp, seg, spec.burn.to)
}

// joinsBurnLocked reports that a run at seg goes on where the last one had to
// end for its lines. Nobody asked for that change, so it keeps what the last run
// had: the picture's quality, the encoder and its place.
func (s *Session) joinsBurnLocked(seg int) bool {
	return s.burn != nil && s.burn.joinAt > 0 && s.burn.joinAt == seg && s.burn.joinTrack == s.wantTrack
}

// stepBackLocked notes that a start gave way before it had an encoder.
func (b *burnTrack) stepBackLocked(run int) {
	if b == nil {
		return
	}
	if b.last != run {
		b.first, b.last = run, run
	}
	b.steppedBack = true
}

// takeOverLocked lets a start go on for the one before it that stepped back.
func (b *burnTrack) takeOverLocked(before, run int, samePlace bool) {
	if b == nil || !b.steppedBack {
		return
	}
	b.steppedBack = false
	if samePlace && b.last == before {
		b.last = run
	}
}

// overtakenLocked reports that another start replaced the one a request waits for.
func (s *Session) overtakenLocked(waitingRun int) bool {
	return waitingRun != 0 && waitingRun != s.runSeq &&
		(s.burn == nil || waitingRun < s.burn.first || s.burn.last != s.runSeq)
}

// waitingStartLocked finds the start that stepped back for its lines if it will
// produce this segment, and how long the source must rest. Several requests can wait
// for it: they start it at its own place and not before that time.
func (s *Session) waitingStartLocked(seg int) (at int, rest time.Duration, ok bool) {
	b := s.burn
	if b == nil || !b.steppedBack || s.wantTrack != s.pendingTrack || seg < s.pendingSegment || seg-s.pendingSegment > s.restartLimit() {
		return seg, 0, false
	}
	now := s.m.now()
	rest = b.retryAt.Sub(now)
	if rest > burnPatience || b.waits >= burnAheadTries {
		rest = 0 // it goes on without lines
	} else if !b.waitingSince.IsZero() {
		rest = min(rest, b.waitingSince.Add(burnPatience).Sub(now))
	}
	return s.pendingSegment, max(0, rest), true
}

// burnRefused decides about a run whose lines can't be read. A session that has
// played nothing yet fails as before and may move to another copy. A film that
// is playing doesn't end for its lines: the run waits for the source as long as
// the player has pieces, then it goes on without lines for a minute.
func (s *Session) burnRefused(ctx context.Context, track *burnTrack, r *run, spec *runSpec, demand bool, cause error) error {
	if track == nil || spec.burn == nil || ctx.Err() != nil {
		return cause
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || !s.playbackDelivered {
		return cause
	}
	now := s.m.now()
	asked := !track.retryAt.After(now) // not turned back without a question
	track.refuseLocked(now, cause, s.m.opts.burnRest)
	wait := track.retryAt.Sub(now)
	waited := !track.waitingSince.IsZero() && now.Sub(track.waitingSince) >= burnPatience || track.waits >= burnAheadTries
	if !demand && !s.runHasUnpublishedFetchLocked(r) || wait <= burnPatience && !waited {
		if track.waitingSince.IsZero() {
			track.waitingSince = now
		}
		if asked {
			track.waits++
		}
		if track.startDue != r.startSeg+1 && track.waits <= burnAheadTries { // then only when the player asks
			track.startDue = r.startSeg + 1
			time.AfterFunc(wait, func() {
				s.mu.Lock()
				defer s.mu.Unlock()
				if track.startDue == r.startSeg+1 {
					track.startDue = 0
				}
				if s.burn == track && s.resumeAt == r.startSeg && !s.closed && !s.pendingStart && (s.cur == nil || s.cur.finished) && s.pausedAt.Load() == 0 {
					if err := s.startRunForLocked(r.startSeg, false, "subtitle lines"); err != nil {
						s.log.Debug("subtitle lines still refused", "segment", r.startSeg, "err", redactScopedCommandError(err, r.spec))
					}
				}
			})
		}
		return &burnWaitError{cause}
	}
	path := filepath.Join(spec.SubtitleDir, "burn-none.ass")
	if err := os.WriteFile(path, []byte(subtitles.ASSHeader), 0o600); err != nil {
		return cause
	}
	spec.TextBurnPath, spec.TextBurnFonts, spec.burn = path, "", nil
	track.waitingSince, track.waits = time.Time{}, 0
	if end := r.startSeg + max(1, int(burnFirstStretch/s.segDur)); end < s.total && (r.planEnd < 0 || end < r.planEnd) {
		r.planEnd = end
	}
	s.log.Warn("the source refuses the subtitle lines; the film goes on without them for a minute", "segment", r.startSeg, "err", redactScopedCommandError(cause, *spec))
	return nil
}

// refuseLocked notes when the source may be asked again. A refusal that is
// already known doesn't move that time.
func (b *burnTrack) refuseLocked(now time.Time, cause error, rest time.Duration) {
	if b.retryAt.After(now) {
		return
	}
	b.refused, b.retryAt = cause, now.Add(rest)
	if at := core.SourceRetryAt(cause); at.After(b.retryAt) {
		b.retryAt = at
	}
}

// refusal is the error to use instead of asking a source again too early.
func (s *Session) burnRefusal(track *burnTrack) error {
	if track == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.playbackDelivered && track.retryAt.After(s.m.now()) {
		return track.refused
	}
	return nil
}

// burnStretchLocked is the stretch from a segment on, up to a segment's start.
func (s *Session) burnStretchLocked(from time.Duration, seg int, length time.Duration) *burnStretch {
	end := seg + 1
	for end < s.total && s.segStart(end)-from < length {
		end++
	}
	to := s.segStart(end)
	if end >= s.total || s.info.Duration-to < length/2 {
		to = s.info.Duration // no short rest at the end
	}
	return &burnStretch{from: from, to: to, index: s.burn.index}
}

func (s *Session) endRunAtLocked(rp *runPlan, seg int, at time.Duration) {
	if at >= s.info.Duration {
		return
	}
	end := seg + 1
	for end < s.total && s.segStart(end) < at {
		end++
	}
	if rp.planEnd < 0 || end < rp.planEnd {
		rp.planEnd = end
	}
}

// scriptFor is the ready script that reaches furthest from at.
func (b *burnTrack) scriptFor(at, duration time.Duration) *burnScript {
	var best *burnScript
	for i := range b.scripts {
		c := &b.scripts[i]
		if c.from <= at && at < c.to && (c.to >= duration || c.to-at >= burnMinRest) && (best == nil || c.to > best.to) {
			best = c
		}
	}
	return best
}

func (s *Session) noteBurnScriptLocked(track *burnTrack, spec *runSpec) {
	if track == nil || spec.burn == nil || spec.TextBurnPath == "" {
		return
	}
	track.waitingSince, track.waits = time.Time{}, 0
	if !slices.ContainsFunc(track.scripts, func(b burnScript) bool { return b.path == spec.TextBurnPath }) {
		track.scripts = append(track.scripts, burnScript{from: spec.burn.from, to: spec.burn.to, path: spec.TextBurnPath, fonts: spec.TextBurnFonts})
	}
}

// readBurnAhead gets the next stretch ready once a run is halfway through its
// own, so that the next run doesn't wait for the source. It runs with the
// encoder's lifetime and gives way to the player's reads. A track without an
// index is not read ahead: that would read the film twice at the same time.
func (s *Session) readBurnAhead(r *run, track *burnTrack, work *encoderWork, readTimeout time.Duration, lease core.EncoderInputLease) {
	defer work.finish()
	if !track.index.hasLines.Load() {
		return
	}
	var stop <-chan struct{}
	if s.encoder != nil {
		stop = s.encoder.cancel
	}
	ctx, cancel := stopContext(stop)
	defer cancel()
	s.mu.Lock()
	for {
		if s.closed || s.cur != r || s.burn != track || r.planEnd <= 0 || r.finished && r.err != nil {
			s.mu.Unlock()
			return
		}
		if r.produced > 0 && r.next() >= (r.startSeg+r.planEnd)/2 {
			break
		}
		changed := s.changed
		s.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return
		}
		s.mu.Lock()
	}
	at := s.segStart(r.planEnd)
	if track.scriptFor(at, s.info.Duration) != nil || track.ahead != nil || r.planEnd >= s.total {
		s.mu.Unlock()
		return
	}
	spec := r.spec
	spec.Start, spec.TextBurnPath, spec.TextBurnFonts = at, "", ""
	releaseID, ffmpeg := r.releaseID, s.hardware().ffmpeg
	for try := 1; ; try++ {
		spec.burn = s.burnStretchLocked(at, r.planEnd, track.index.stretch())
		spec.burn.ahead = true
		track.ahead = cancel
		early := track.retryAt.After(s.m.now())
		s.mu.Unlock()
		var err error
		if !early {
			err = s.m.prepareTextBurn(ctx, &spec, ffmpeg, spec.SubtitleDir, releaseID, readTimeout, lease)
		}
		s.mu.Lock()
		if ctx.Err() != nil {
			s.mu.Unlock()
			return // the run that needs the lines reads them itself
		}
		track.ahead = nil
		if err == nil && !early {
			s.noteBurnScriptLocked(track, &spec)
			s.mu.Unlock()
			return
		}
		if early {
			try--
		} else {
			track.refuseLocked(s.m.now(), err, s.m.opts.burnRest)
			s.log.Debug("subtitle lines for the next stretch refused", "segment", r.planEnd, "try", try, "again", track.retryAt, "err", redactScopedCommandError(err, spec))
		}
		wait := time.NewTimer(track.retryAt.Sub(s.m.now()))
		s.mu.Unlock()
		if try >= burnAheadTries {
			wait.Stop()
			return
		}
		select {
		case <-wait.C:
		case <-ctx.Done():
			wait.Stop()
			return
		}
		s.mu.Lock()
		if s.closed || s.cur != r || s.burn != track || r.finished && r.err != nil {
			s.mu.Unlock()
			return
		}
	}
}

func (x *burnIndex) stretch() time.Duration {
	if x.hasLines.Load() {
		return burnStretchLen
	}
	return burnUnindexedStretch
}

// load reads the container's index once. A source that fails on the way is
// asked again by the next run; a file without a usable index is not.
func (x *burnIndex) load(ctx context.Context, src io.ReaderAt, size int64, sub core.StreamInfo) error {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.loaded {
		return nil
	}
	layout, err := readSubtitleIndex(ctx, src, size, subtitleIndexMaxCues)
	if err == nil {
		err = x.use(layout, sub)
	}
	if err != nil && !errors.Is(err, errNoSubtitleIndex) && !errors.Is(err, ErrProbeIncomplete) {
		return err
	}
	x.loaded = true
	return nil
}

func (x *burnIndex) use(layout subtitleIndexLayout, sub core.StreamInfo) error {
	track, frame, err := indexedSubtitleTrack(layout.tracks, sub.Index, core.SubtitleCodecName(sub.Codec))
	if err != nil {
		return err
	}
	track.private = slices.Clone(track.private)
	frame.prefix = slices.Clone(frame.prefix)
	x.track, x.frame, x.scale, x.segStart, x.head = track, frame, layout.scale, layout.segmentStart, layout.source.head
	if lines, err := indexedLines(layout.cues, track.number); err == nil {
		verdict, err := layout.subtitleIndexVerdict(track.uid, len(lines))
		if err != nil {
			return err
		}
		if verdict.Fallback == ebml.SubtitleIndexUsable && lines[len(lines)-1].at <= uint64(1<<62)/layout.scale {
			x.lines = lines
			x.hasLines.Store(true)
			return nil
		}
	}
	x.clusters = &pgsIndex{head: x.head, frame: frame, track: track.number, scale: layout.scale,
		start: layout.segmentStart, end: layout.segmentEnd, firstCluster: layout.firstCluster, clusters: pgsClusterCues(layout)}
	return nil
}

// cues reads the lines of a stretch. origin is the file's own start time.
// forward opens a part of the file for one read from its start to its end.
func (x *burnIndex) cues(ctx context.Context, src io.ReaderAt, size int64, from, to, origin time.Duration, forward func(start, end int64) (io.ReaderAt, func())) (mkvTrack, []subtitles.Cue, error) {
	x.mu.Lock()
	lines, clusters := x.lines, x.clusters
	var out []subtitles.Cue
	for _, c := range x.carried {
		if c.Start < from && c.End > from {
			out = append(out, c)
		}
	}
	x.mu.Unlock()
	carried := len(out)
	from, to = max(0, from+origin), to+origin
	add := func(text []byte, at, shown time.Duration) error {
		if shown <= 0 {
			return errNoSubtitleIndex // FFmpeg takes the next line's start.
		}
		if cue := (subtitles.Cue{Start: at - origin, End: at + shown - origin, Text: string(text)}); at < to && at+shown > from && !slices.Contains(out[:carried], cue) {
			out = append(out, cue)
		}
		return nil
	}
	tick := func(n uint64) time.Duration { return time.Duration(n * x.scale) }
	switch {
	case len(lines) > 0:
		want := make([]indexedLine, 0, 64)
		for _, l := range lines {
			at := tick(l.at)
			if at >= to {
				break
			}
			if at >= from || l.duration > 0 && at+tick(l.duration) > from || l.duration == 0 && at+burnLookback > from {
				want = append(want, l)
			}
		}
		if len(want) == 0 {
			break
		}
		r := &blockReader{ctx: ctx, src: src, size: size, head: x.head, segStart: x.segStart, track: x.track.number, frame: x.frame, readers: burnReaders}
		texts, err := r.readAll(want, nativeReadBudget, subtitleIndexDecodedBytes)
		if err != nil {
			return mkvTrack{}, nil, err
		}
		for i, l := range want {
			if err := add(texts[i], tick(l.at), tick(cmp.Or(r.durations[i], l.duration))); err != nil {
				return mkvTrack{}, nil, err
			}
		}
	case clusters != nil:
		begin := max(0, from-textSubtitleWindow)
		start, end := clusters.firstCluster, clusters.end
		for _, c := range clusters.clusters {
			if c.Time <= begin {
				start = c.Offset
			}
			if c.Time > to+burnInterleave {
				end = c.Offset
				break
			}
		}
		if len(clusters.clusters) == 0 || start < clusters.start || end > size || start >= end {
			return mkvTrack{}, nil, errNoSubtitleIndex
		}
		part, done := forward(start, end)
		defer done()
		if err := clusters.eachClusterPacket(ctx, part, size, start, end, begin, to, func(text []byte, shown uint64, at time.Duration) error {
			return add(text, at, tick(shown))
		}); err != nil {
			return mkvTrack{}, nil, err
		}
	default:
		return mkvTrack{}, nil, errNoSubtitleIndex
	}
	slices.SortStableFunc(out, func(a, b subtitles.Cue) int { return cmp.Compare(a.Start, b.Start) })
	x.mu.Lock()
	for _, c := range out {
		if c.End > to-origin && !slices.Contains(x.carried, c) {
			x.carried = append(x.carried, c)
		}
	}
	x.mu.Unlock()
	return x.track, out, nil
}

// forwardRange reads one part of an HTTP input in a single request. Reads go
// forward; the last few kilobytes stay readable, because a block's header is
// looked at before the block.
type forwardRange struct {
	r    burnSubtitleRange
	end  int64
	resp *http.Response
	buf  *bufio.Reader
	at   int64 // file position of the buffer's first byte
}

const (
	forwardRangeBack   = 4 << 10
	forwardRangeBuffer = subtitleBlockMax + 2*forwardRangeBack
)

func (f *forwardRange) ReadAt(p []byte, off int64) (int, error) {
	if f.buf == nil {
		// A block at the end is read with some bytes behind it.
		resp, _, err := f.r.open(f.r.ctx, off, min(f.r.size, f.end+subtitleBlockRead)-1)
		if err != nil {
			return 0, err
		}
		f.resp, f.buf, f.at = resp, bufio.NewReaderSize(resp.Body, forwardRangeBuffer), off
	}
	if off < f.at || len(p) > forwardRangeBuffer-forwardRangeBack {
		return 0, errNoSubtitleIndex
	}
	for skip := off - f.at - forwardRangeBack; skip > 0; {
		n, err := f.buf.Discard(int(min(skip, 1<<20)))
		f.at, skip = f.at+int64(n), skip-int64(n)
		if err != nil {
			return 0, err
		}
	}
	lead := int(off - f.at)
	b, err := f.buf.Peek(lead + len(p))
	n := copy(p, b[min(lead, len(b)):])
	if n == len(p) {
		err = nil
	}
	return n, err
}

func (f *forwardRange) close() {
	if f.resp != nil {
		_ = f.resp.Body.Close()
	}
}
