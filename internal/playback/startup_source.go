package playback

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	startupCandidateIdle    = 4 * time.Second
	startupFirstByte        = 3 * time.Second // for a picked copy, once it is open
	startupCandidateLimit   = 12 * time.Second
	startupSelectionTimeout = 18 * time.Second
)

func (m *Manager) startupContext(ctx context.Context, caps core.ClientCaps, foreground bool) (context.Context, context.CancelFunc) {
	if !foreground || !boundedStartup(ctx, caps) {
		return context.WithTimeout(ctx, m.opts.PrepareTimeout)
	}
	ctx, cancelAll := context.WithTimeoutCause(ctx, m.opts.PrepareTimeout, core.ErrPlaybackSourceTimeout)
	arrival := new(startupArrival)
	ctx = context.WithValue(core.WithLocalStartupWait(arrival.watch(ctx)), startupArrivalKey{}, arrival)
	ctx, cancel := core.WithLocalStartupTimeoutUnless(ctx, min(m.opts.PrepareTimeout, startupSelectionTimeout), core.ErrPlaybackSourceTimeout, arrival.until)
	return ctx, func() { cancel(); cancelAll() }
}

// waitSourceRest waits once, at the end of a Play that found nothing, for an account
// that only rests: copies that hang bring it there, and then it refuses the good one
// too. A rest that leaves no time to open a copy is not waited for.
func (m *Manager) waitSourceRest(ctx context.Context, s *session, started time.Time, err error) bool {
	if m.deps.WaitSourceRest == nil || s.exact || !core.ExplicitPlay(ctx) || !boundedStartup(ctx, s.caps) || ctx.Err() != nil ||
		!errors.Is(err, core.ErrNotAvailable) && !errors.Is(err, core.ErrSourceUnavailable) && !errors.Is(err, core.ErrMoreCandidates) {
		return false
	}
	ctx, cancel := context.WithDeadline(ctx, started.Add(startupSelectionTimeout-startupCandidateIdle))
	defer cancel()
	begun := time.Now()
	if !m.deps.WaitSourceRest(ctx) {
		return false
	}
	m.log.InfoContext(ctx, "an account rested while Play looked for a copy; looking once more", "session", s.id, "waited", time.Since(begun), "err", err)
	return true
}

// startupArrival is when a Play last received something of any copy. While a
// copy still arrives, the Play that somebody waits for goes on.
type startupArrival struct {
	last   atomic.Int64
	opened atomic.Int64 // when a copy last opened, before a byte of it came
	began  atomic.Int64 // when the copy that is being opened was chosen, 0 before
	quiet  atomic.Int64 // the same for the first of the copies that sent nothing in a row
	read   atomic.Bool  // that copy has been read; what is left does not depend on it
	gaveUp atomic.Bool  // one of the copies since quiet was given up, for it sent nothing
	files  core.LocalFileWatch
}

func (a *startupArrival) note(int) { a.last.Store(time.Now().UnixNano()) }

type (
	startupArrivalKey struct{}
	startupOpenedKey  struct{}
)

// watch lets the work under the returned context tell a what opens.
func (a *startupArrival) watch(ctx context.Context) context.Context {
	return context.WithValue(core.WithLocalFileWatch(ctx, &a.files), startupOpenedKey{}, a)
}

// coming reports that a copy still gets somewhere. A debrid service that has just handed
// out the link has sent nothing of the file yet: that counts like a received byte.
func (a *startupArrival) coming(now time.Time) bool {
	opened := a.opened.Load()
	return a.read.Load() || now.Before(a.until()) || opened != 0 && now.Before(time.Unix(0, opened).Add(startupFirstByte))
}

// nothingRead reports that no copy sent a byte lately and no own file waits for its disk.
// One that only opened counts as silent: what depends on it opens another copy beside it
// and ends none.
func (a *startupArrival) nothingRead(now time.Time) bool {
	return !a.read.Load() && !now.Before(a.until()) && !a.files.Pending()
}

// chose notes that a copy is about to be opened.
func (a *startupArrival) chose(now time.Time) {
	a.read.Store(false)
	a.began.Store(now.UnixNano())
	if quiet := a.quiet.Load(); quiet == 0 || a.last.Load() > quiet || a.opened.Load() > quiet && !a.gaveUp.Load() {
		a.quiet.Store(now.UnixNano())
		a.gaveUp.Store(false)
	}
}

// silent reports that nothing has come since the time in from for as long as a Play
// waits for one copy.
func (a *startupArrival) silent(from *atomic.Int64, now time.Time, patience time.Duration) bool {
	began := from.Load()
	return began != 0 && now.Sub(time.Unix(0, began)) >= patience && !a.coming(now) && !a.files.Pending()
}

// whileComing ends the returned context once the copies since the time in from are silent.
// settled stops the watch and leaves the context to what opened under it.
func (a *startupArrival) whileComing(ctx context.Context, from *atomic.Int64) (watched context.Context, cancel context.CancelFunc, settled func()) {
	ctx, cancel = context.WithCancel(context.WithValue(ctx, startupReadKey{}, a))
	open := make(chan struct{})
	go func() {
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		// Who waits for the copies in a row does not wait for the next one after the first
		// was given up, though that one may just have been opened.
		given := func() bool { return from == &a.quiet && a.gaveUp.Load() && a.nothingRead(time.Now()) }
		for !a.silent(from, time.Now(), startupCandidateIdle) && !given() {
			select {
			case <-ctx.Done():
				return
			case <-open:
				return
			case <-tick.C:
			}
		}
		cancel()
	}()
	return ctx, cancel, sync.OnceFunc(func() { close(open) })
}

type startupReadKey struct{}

// noteSourceRead says that a copy whose silence would end its open has been read.
func noteSourceRead(ctx context.Context) {
	if a, ok := ctx.Value(startupReadKey{}).(*startupArrival); ok {
		a.read.Store(true)
	}
}

func noteSourceOpened(ctx context.Context) {
	if a, ok := ctx.Value(startupOpenedKey{}).(*startupArrival); ok {
		a.opened.Store(time.Now().UnixNano())
	}
}

// startupArriving reports that a copy still arrives for the Play of ctx.
func startupArriving(ctx context.Context) bool {
	a, _ := ctx.Value(startupArrivalKey{}).(*startupArrival)
	return a != nil && time.Now().Before(a.until())
}

func (a *startupArrival) until() time.Time {
	last := a.last.Load()
	if last == 0 {
		return time.Time{}
	}
	return time.Unix(0, last).Add(startupCandidateIdle)
}

func boundedStartup(ctx context.Context, caps core.ClientCaps) bool {
	return !caps.Download && !caps.OriginalDownload && !core.IsBackgroundAnalysis(ctx)
}

var (
	errStartupStalled = errors.New("playback candidate stalled")
	errStartupCeiling = errors.New("playback candidate reached its time limit")
)

type startupAttemptKey struct{}
type startupProbeOnlyKey struct{}
type playHealthBudgetKey struct{}
type raceDeliversKey struct{}

func hasPlayHealthBudget(ctx context.Context) bool {
	ok, _ := ctx.Value(playHealthBudgetKey{}).(bool)
	return ok
}

func withPlayHealthBudget(ctx context.Context) context.Context {
	return context.WithValue(ctx, playHealthBudgetKey{}, true)
}

type startupAttempt struct {
	arrival  *startupArrival
	delivers *atomic.Bool // of its race: this copy has sent something
	mu       sync.Mutex
	arrived  time.Time
	last     time.Time
	diskWait time.Duration
	phase    string
	received int64
	read     int64
}

func noteStartupPhase(ctx context.Context, phase string) {
	if attempt, ok := ctx.Value(startupAttemptKey{}).(*startupAttempt); ok {
		attempt.mu.Lock()
		attempt.phase = phase
		attempt.mu.Unlock()
	}
}

func noteStartupAdvance(ctx context.Context) {
	if attempt, ok := ctx.Value(startupAttemptKey{}).(*startupAttempt); ok {
		attempt.advance(ctx, 0, 0)
	}
}

func (a *startupAttempt) advance(ctx context.Context, received, read int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if ctx.Err() == nil {
		a.last = time.Now()
		a.diskWait, _ = core.LocalStartupWaitTime(ctx)
		a.received += int64(received)
		a.read += int64(read)
		if received > 0 {
			a.arrived = a.last
			if a.delivers != nil {
				a.delivers.Store(true)
			}
			if a.arrival != nil {
				a.arrival.note(received)
			}
		}
	}
}

// arriving reports that the copy still delivers.
func (a *startupAttempt) arriving() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return time.Since(a.arrived) < startupCandidateIdle
}

// startupAttemptContext bounds one copy. waited is how long it sent nothing before.
func startupAttemptContext(parent context.Context, waited time.Duration) (context.Context, *startupAttempt, context.CancelFunc) {
	a := &startupAttempt{last: time.Now().Add(-waited), phase: "open"}
	a.arrival, _ = parent.Value(startupArrivalKey{}).(*startupArrival)
	a.delivers, _ = parent.Value(raceDeliversKey{}).(*atomic.Bool)
	a.diskWait, _ = core.LocalStartupWaitTime(parent)
	hard, cancelHard := core.WithLocalStartupTimeout(parent, startupCandidateLimit, errStartupCeiling)
	lead, _ := parent.Value(startupLeadKey{}).(*startupLead)
	base := hard
	if lead != nil {
		base = parent
	}
	attempt, cancelIdle := context.WithCancelCause(base)
	stopLead := func() {}
	if lead != nil {
		stopLead = lead.watch(a, attempt, cancelIdle, hard)
	}
	var timer *time.Timer
	a.mu.Lock()
	timer = time.AfterFunc(startupCandidateIdle-waited, func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		if attempt.Err() != nil {
			return
		}
		waited, pending := core.LocalStartupWaitTime(parent)
		if pending {
			timer.Reset(250 * time.Millisecond)
			return
		}
		if remaining := time.Until(a.last.Add(startupCandidateIdle + waited - a.diskWait)); remaining > 0 {
			timer.Reset(remaining)
			return
		}
		cancelIdle(errStartupStalled)
	})
	a.mu.Unlock()
	progress := &core.SourceProgress{
		Answered: func() { a.advance(attempt, 0, 0) },
		Received: func(n int) { a.advance(attempt, n, 0) },
		Read:     func(n int) { a.advance(attempt, 0, n) },
	}
	ctx := context.WithValue(core.WithSourceProgress(attempt, progress), startupAttemptKey{}, a)
	return ctx, a, func() {
		stopLead()
		// Serialize cancellation with a possible timer reset.
		a.mu.Lock()
		cancelIdle(nil)
		timer.Stop()
		a.mu.Unlock()
		cancelHard()
	}
}

type startupTimeout struct {
	rule     string
	phase    string
	received int64
	read     int64
	arriving bool
}

func (a *startupAttempt) timeout(ctx context.Context) (startupTimeout, bool) {
	var rule string
	switch cause := context.Cause(ctx); {
	case errors.Is(cause, errStartupStalled):
		rule = "stalled"
	case errors.Is(cause, errStartupCeiling):
		rule = "ceiling"
	default:
		return startupTimeout{}, false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return startupTimeout{rule: rule, phase: a.phase, received: a.received, read: a.read, arriving: time.Since(a.arrived) < startupCandidateIdle}, true
}

// Confirm local readability while the clients still use the normal pending
// preparation path. Once a generation is published, its delivery watchdog
// uses the ordinary startup stall deadline.
func readLocalStartup(ctx context.Context, src core.MediaSource) error {
	local, ok := sharedInner(src).(core.LocalStartupReader)
	if !ok || !core.LocalStartupIOAllowed(ctx) {
		return nil
	}
	noteStartupPhase(ctx, "read_opening")
	if err := local.ReadLocalStartup(ctx); err != nil {
		return err
	}
	noteStartupAdvance(ctx)
	return nil
}

func (m *Manager) openInitialGeneration(ctx context.Context, s *session, res *core.Resolution, fallback func(int64) core.MediaInfo, cached *probeCache) (*generation, error) {
	if !boundedStartup(ctx, s.caps) {
		return m.openGenerationRetryDatabase(ctx, s, res, fallback, cached)
	}
	if s.caps.Protocol == "webdav" {
		// WebDAV polls a shared preparation. Its flight deadline bounds
		// opening, and the candidate watchdog starts at the media probe.
		ctx = context.WithValue(ctx, startupProbeOnlyKey{}, true)
		return m.openGenerationRetryDatabase(ctx, s, res, fallback, cached)
	}
	attempt, progress, cancel := startupAttemptContext(ctx, res.SilentFor)
	defer cancel()
	g, err := m.openGenerationRetryDatabase(attempt, s, res, fallback, cached)
	return m.finishStartupAttempt(attempt, progress, s, res, g, err)
}

func (m *Manager) finishStartupAttempt(attempt context.Context, progress *startupAttempt, s *session, res *core.Resolution, g *generation, err error) (*generation, error) {
	if errors.Is(err, core.ErrSampledArticlesAbsent) {
		return g, err
	}
	timedOut, expired := progress.timeout(attempt)
	if !expired {
		return g, err
	}
	if g != nil {
		m.dropGeneration(g)
	}
	m.noteSlowStartupSource(attempt, s, res, timedOut)
	if timedOut.arriving {
		return nil, core.ErrPlaybackSourceArriving
	}
	return nil, core.ErrPlaybackSourceTimeout
}

func (m *Manager) noteSlowStartupSource(ctx context.Context, s *session, res *core.Resolution, timeout startupTimeout) {
	var releaseID, label string
	if res != nil {
		releaseID, label = res.Release.ID, timelineReleaseName(res.Release)
	}
	m.log.InfoContext(ctx, "playback candidate deadline expired", "session", s.id, "release", releaseID,
		"phase", timeout.phase, "rule", timeout.rule, "bytes_received", timeout.received, "bytes_read", timeout.read)
	message := core.CopyCheckTimeoutMessage
	if releaseID != "" {
		message = "Candidate failed: " + label
	}
	m.recordTimelineContext(ctx, s, TimelineEvent{
		Kind:    "source_startup_timeout",
		Level:   "warn",
		Failing: true,
		Message: message,
		Detail:  fmt.Sprintf("%s|%d|%d", timeout.rule, timeout.received, timeout.read),
	})
}
