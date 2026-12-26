package playback

import (
	"context"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
)

// A server that asks Ether to come back at a named time still has the film.
// Another copy is looked for at once, but when there is none the film goes on
// from the player's buffer and the read is made again after that time.
const (
	// maxRefusalWait outlasts a lockout of nearly a minute without a time: a
	// server that names none is asked again after 30 and after 60 seconds.
	maxRefusalWait = 75 * time.Second
	// An encoder's input gives up after 30 seconds of silence.
	maxEncoderRefusalWait = core.PlayerRefusalWait
	// After a few short waits the server is asked more rarely.
	quickRefusalTries = 3
	refusalRest       = 5 * time.Second
	outageRetry       = time.Second // most errors of a server are over by then
	// A look for another copy opens all that failed before once more.
	refusalLookAgain = 30 * time.Second
)

// refusalWait bounds the waits of one response, from the first refusal on.
// Bytes that arrive start it anew.
type refusalWait struct {
	limit time.Duration
	since time.Time
	tries int
}

func (w *refusalWait) progress() { *w = refusalWait{limit: w.limit} }

// looksForAnother reports whether it is time to look for another copy, once for
// all who read this one. A player that gives up on a quiet response asks again soon.
func (g *generation) looksForAnother(now time.Time) bool {
	looked := g.refusalLooked.Load()
	return (looked == 0 || now.UnixNano()-looked >= int64(refusalLookAgain)) && g.refusalLooked.CompareAndSwap(looked, now.UnixNano())
}

// refusal is the place where a copy's server refused, and since when. It belongs to the
// copy: a player that gives up on a quiet response asks again, often from a place that
// is still here, and gets no new time by that.
type refusal struct {
	at          int64
	since, last time.Time
}

// refused notes a refusal at an offset and returns when the first of them was.
func (g *generation) refused(at int64, now time.Time) time.Time {
	g.mu.Lock()
	defer g.mu.Unlock()
	if r := &g.refusal; r.since.IsZero() || now.Sub(r.last) > maxRefusalWait {
		*r = refusal{at: at, since: now}
	} else {
		r.at = max(r.at, at)
	}
	g.refusal.last = now
	return g.refusal.since
}

// served ends the refusal when the bytes at its place have arrived, or when a response
// that was refused itself gets any: a player reads several places at once and drops some.
func (g *generation) served(start, end int64, wasRefused bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if wasRefused || start <= g.refusal.at && g.refusal.at < end {
		g.refusal = refusal{}
	}
}

// allows returns how long to wait before the source may be read again.
func (w *refusalWait) allows(now time.Time, err error) (time.Duration, bool) {
	until := core.SourceRetryAt(err)
	if until.IsZero() || !errors.Is(err, debrid.ErrRateLimited) || errors.Is(err, debrid.ErrProviderMediaRefused) || permanentSourceFailure(err) {
		return 0, false
	}
	if w.since.IsZero() {
		w.since = now
	}
	wait := max(0, until.Sub(now))
	if w.tries >= quickRefusalTries {
		wait = max(wait, refusalRest)
	}
	if now.Add(wait).Sub(w.since) > w.limit {
		return 0, false
	}
	return wait, true
}

// rests is allows for a server that answers with errors and names no time.
func (w *refusalWait) rests(now time.Time) (time.Duration, bool) {
	wait := refusalRest
	if w.tries < quickRefusalTries {
		wait = outageRetry
	}
	return wait, !now.Add(wait).After(w.since.Add(w.limit))
}

// outlast waits until g may be read again. It returns false when the viewer
// has left or another copy has taken over.
func (m *Manager) outlast(ctx context.Context, s *session, g *generation, w *refusalWait, wait time.Duration) bool {
	defer core.SourceWaits(ctx)()
	w.tries++
	// A short read failure before the refusal may have armed limitDirectRetry,
	// which ends the film after 25 seconds without bytes. This wait has its own end.
	g.mu.Lock()
	g.retryEpoch++
	g.retryPending = false
	g.mu.Unlock()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	var stopped, retired <-chan struct{}
	if s.stopCtx != nil {
		stopped = s.stopCtx.Done()
	}
	if g.ctx != nil {
		retired = g.ctx.Done()
	}
	select {
	case <-timer.C:
	case <-ctx.Done():
		return false
	case <-stopped:
		return false
	case <-retired:
		return false
	}
	// The search for another copy may take longer than the wait.
	for g.backgroundFailover.Load() {
		if err := sleepWithin(ctx, retired, 50*time.Millisecond); err != nil {
			return false
		}
	}
	if s.isClosed() || s.current() != g || ctx.Err() != nil {
		return false
	}
	g.mu.Lock()
	if errors.Is(g.readFailure, debrid.ErrRateLimited) || errors.Is(g.readFailure, core.ErrSourceUnavailable) && !permanentSourceFailure(g.readFailure) {
		g.readFailure = nil // it is over; the next failure speaks for itself
	}
	g.mu.Unlock()
	return true
}

func sleepWithin(ctx context.Context, retired <-chan struct{}, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-retired:
		return errRetired
	}
}

// noteRefusalWait tells the owner why the film is quiet.
func (m *Manager) noteRefusalWait(s *session, g *generation, err error, wait time.Duration) {
	m.log.Info("no other copy; waiting for the source", "session", s.id, "release", g.releaseID(), "wait_ms", wait.Milliseconds(), "err", err)
}

// copyEncoderInput is copyFrom for an encoder. A refusal with a near end does
// not end the response: the search for another copy runs beside it, and
// without one the encoder gets its next bytes after the wait.
func (m *Manager) copyEncoderInput(ctx context.Context, w writerTo, g *generation, start, length int64) (written int64, rerr, werr error) {
	s := g.sess
	refusals := refusalWait{limit: maxEncoderRefusalWait}
	for {
		n, rerr, werr := w(ctx, g, start+written, length-written)
		written += n
		if n > 0 {
			refusals.progress()
		}
		if rerr == nil || werr != nil || ctx.Err() != nil {
			return written, rerr, werr
		}
		wait, ok := refusals.allows(m.now(), rerr)
		if !ok || !s.isRegistered() || s.caps.BroadcastBitrateKbps > 0 {
			m.noteEncoderReadFailure(ctx, g, start+written, rerr)
			return written, rerr, nil
		}
		m.noteRefusalWait(s, g, rerr, wait)
		if g.looksForAnother(m.now()) {
			g.noteReadFailure(rerr)
			m.backgroundFailover(s, g, g.timeMapSnapshot().TimeAt(start+written))
		}
		if !m.outlast(ctx, s, g, &refusals, wait) {
			return written, rerr, nil
		}
	}
}

// writerTo copies length bytes of g's source from off.
type writerTo func(ctx context.Context, g *generation, off, length int64) (written int64, rerr, werr error)
