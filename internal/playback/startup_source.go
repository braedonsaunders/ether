package playback

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	startupCandidateIdle    = 4 * time.Second
	startupCandidateLimit   = 12 * time.Second
	startupSelectionTimeout = 18 * time.Second
)

func (m *Manager) startupContext(ctx context.Context, caps core.ClientCaps, foreground bool) (context.Context, context.CancelFunc) {
	if !foreground || !boundedStartup(ctx, caps) {
		return context.WithTimeout(ctx, m.opts.PrepareTimeout)
	}
	return core.WithLocalStartupTimeout(core.WithLocalStartupWait(ctx), min(m.opts.PrepareTimeout, startupSelectionTimeout), core.ErrPlaybackSourceTimeout)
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
type playHealthDeadlineKey struct{}

func playHealthDeadline(ctx context.Context) time.Time {
	deadline, _ := ctx.Value(playHealthDeadlineKey{}).(time.Time)
	return deadline
}

func withPlayHealthDeadline(ctx context.Context) context.Context {
	return context.WithValue(ctx, playHealthDeadlineKey{}, time.Now().Add(core.PlayStartBudget))
}

func renewPlayHealthDeadline(ctx context.Context) context.Context {
	if deadline := playHealthDeadline(ctx); !deadline.IsZero() && !time.Now().Before(deadline) {
		return withPlayHealthDeadline(ctx)
	}
	return ctx
}

type startupAttempt struct {
	mu       sync.Mutex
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
	}
}

func startupAttemptContext(parent context.Context) (context.Context, *startupAttempt, context.CancelFunc) {
	a := &startupAttempt{last: time.Now(), phase: "open"}
	a.diskWait, _ = core.LocalStartupWaitTime(parent)
	hard, cancelHard := core.WithLocalStartupTimeout(parent, startupCandidateLimit, errStartupCeiling)
	attempt, cancelIdle := context.WithCancelCause(hard)
	var timer *time.Timer
	a.mu.Lock()
	timer = time.AfterFunc(startupCandidateIdle, func() {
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
		Received: func(n int) { a.advance(attempt, n, 0) },
		Read:     func(n int) { a.advance(attempt, 0, n) },
	}
	ctx := context.WithValue(core.WithSourceProgress(attempt, progress), startupAttemptKey{}, a)
	return ctx, a, func() {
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
	return startupTimeout{rule: rule, phase: a.phase, received: a.received, read: a.read}, true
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
	attempt, progress, cancel := startupAttemptContext(ctx)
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
	m.noteSlowStartupSource(s, res, timedOut)
	return nil, core.ErrPlaybackSourceTimeout
}

func (m *Manager) noteSlowStartupSource(s *session, res *core.Resolution, timeout startupTimeout) {
	var releaseID, label string
	if res != nil {
		releaseID, label = res.Release.ID, timelineReleaseName(res.Release)
	}
	m.log.Info("playback candidate deadline expired", "session", s.id, "release", releaseID,
		"phase", timeout.phase, "rule", timeout.rule, "bytes_received", timeout.received, "bytes_read", timeout.read)
	message := core.CopyCheckTimeoutMessage
	if releaseID != "" {
		message = "Candidate failed: " + label
	}
	m.recordTimeline(s, TimelineEvent{
		Kind:    "source_startup_timeout",
		Level:   "warn",
		Failing: true,
		Message: message,
		Detail:  fmt.Sprintf("%s|%d|%d", timeout.rule, timeout.received, timeout.read),
	})
	if releaseID == "" {
		return
	}
	if observer, ok := m.deps.Resolver.(core.PlaybackSourceSpeedObserver); ok {
		// The current selection already excludes the candidate. Persist the
		// routing hint without adding a database wait to the next open.
		release := playbackDeliveryRelease(res, nil)
		m.mu.Lock()
		defer m.mu.Unlock()
		if !m.closed {
			m.wg.Go(func() { observer.ObserveSlowPlaybackSource(s.ident.key, release) })
		}
	}
}
