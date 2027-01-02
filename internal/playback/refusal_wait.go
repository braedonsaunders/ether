package playback

import (
	"cmp"
	"context"
	"errors"
	"sync"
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
	// An encoder's input gives up after 30 seconds of silence and asks again, twice.
	// So one response stays silent for less, and three make up the whole wait.
	maxEncoderSilence = core.PlayerRefusalWait
	// The time FFmpeg takes to ask again.
	encoderAsksAgain = 10 * time.Second
	// After a few short waits the server is asked more rarely.
	quickRefusalTries = 3
	refusalRest       = 5 * time.Second
	outageRetry       = time.Second // most errors of a server are over by then
	// A look for another copy opens all that failed before once more.
	refusalLookAgain = 30 * time.Second
	// A film that is under way has pictures in store for longer than this. The first
	// refusal this short is waited for: another copy would cut the picture for nothing.
	briefRefusal = 5 * time.Second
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
	// gone is the server's last word when the wait has run out: nobody waits for this
	// copy any more. missed says that the player needed what it still has, and told that
	// this ended the film.
	gone         error
	missed, told bool
}

// refused notes a refusal at an offset and returns when the first of them was. A player
// reads several places at once, and the furthest counts. An encoder reads one after the
// other: the last does, also when somebody has jumped back.
func (g *generation) refused(at int64, now time.Time, encoder bool) time.Time {
	g.mu.Lock()
	defer g.mu.Unlock()
	if r := &g.refusal; r.since.IsZero() || now.Sub(r.last) > maxRefusalWait {
		*r = refusal{at: at, since: now}
	} else if encoder {
		r.at = at
	} else {
		r.at = max(r.at, at)
	}
	g.refusal.last = now
	return g.refusal.since
}

// refuses reports that g's server refuses now, or did when it was last asked.
// A source asks its server again by itself for some seconds before a read fails.
func (g *generation) refuses(now time.Time) bool {
	if src, ok := g.src.(core.RefusingSource); ok && src.Refuses() {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return !g.refusal.since.IsZero() && now.Sub(g.refusal.last) <= maxRefusalWait
}

// giveUp ends the wait of a refusal without the server being back, and reports whether
// this is the first to say so.
func (g *generation) giveUp(err error) (first bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	first, g.refusal.gone = g.refusal.gone == nil, err
	return first
}

// sourceGoneError ends a film that was waited for in vain. The time at which its server
// wanted to be asked again is part of the reason, but nobody asks any more.
type sourceGoneError struct{ cause error }

func (e sourceGoneError) Error() string { return OwnerError(e.cause) }
func (sourceGoneError) Unwrap() error   { return core.ErrSourceUnavailable }

// EncoderInputMissed says that the player needs what a server that didn't come back still
// has. The film ends with that, and it is told once. Until then the player had more to
// play, and the server could have been back in time. A last search for another copy can
// still be running: the film goes on when it finds one, and nothing is told.
func (s *encoderInputScope) EncoderInputMissed() {
	m, g := s.manager, s.session.current()
	if g == nil {
		return
	}
	g.mu.Lock()
	missed := g.refusal.gone != nil && !g.refusal.missed
	g.refusal.missed = g.refusal.gone != nil
	g.mu.Unlock()
	if !missed {
		return
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.wg.Add(1)
	m.mu.Unlock()
	go func() {
		defer m.wg.Done()
		for g.backgroundFailover.Load() { // it has an end of its own
			if sleepWithin(m.ctx, nil, 50*time.Millisecond) != nil {
				return
			}
		}
		if s.session.current() == g && !s.session.isClosed() {
			m.tellSourceGone(s.session, g)
		}
	}()
}

// tellSourceGone tells once that g's server didn't come back, if the player has missed
// something. An app that closes the film before the last search is over saw it break off,
// too: its stop asks here first, because what comes after a stop changes nothing any more.
func (m *Manager) tellSourceGone(s *session, g *generation) {
	g.mu.Lock()
	r := &g.refusal
	cause, tell := r.gone, r.gone != nil && r.missed && !r.told
	r.told = r.told || tell
	g.mu.Unlock()
	if !tell {
		return
	}
	over := sourceGoneError{cause}
	m.log.Error("the source did not come back and there is no other copy", "session", s.id, "release", g.releaseID(), "err", cause)
	m.recordTimeline(s, TimelineEvent{Kind: "failover", Level: "warn", Failing: true, Message: "Playback recovery found no working alternate", Detail: over.Error()})
	m.emitEvent("error", s, over)
}

// served ends the refusal when the bytes at its place have arrived, or when a response
// that was refused itself gets any: a player reads several places at once and drops some.
// It reports whether the film goes on.
func (g *generation) served(start, end int64, wasRefused bool) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if wasRefused || start <= g.refusal.at && g.refusal.at < end {
		g.refusal = refusal{}
	} else if g.refusal.at < end {
		// The player has jumped on and gets something there, so nothing is missing. That
		// can be stored: the time of the wait goes on, and the next refusal ends it again.
		g.refusal.gone, g.refusal.missed = nil, false
	}
	return g.refusal.gone == nil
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

// outage reports an error of the source's server that names no time and is worth asking
// again: the copy itself is well.
func (g *generation) outage(err error) bool {
	retry, ok := g.src.(core.DirectPlayRetrier)
	return ok && retry.RetryDirectPlay() && core.SourceRetryAt(err).IsZero() && errors.Is(err, core.ErrSourceUnavailable) &&
		!permanentSourceFailure(err) && !errors.Is(err, debrid.ErrProviderMediaRefused)
}

// copyEncoderInput is copyFrom for an encoder. A refusal with a near end does
// not end the response: the search for another copy runs beside it, and
// without one the encoder gets its next bytes after the wait.
func (m *Manager) copyEncoderInput(ctx context.Context, w writerTo, g *generation, start, length int64) (written int64, rerr, werr error) {
	s := g.sess
	refusals := refusalWait{limit: maxEncoderSilence}
	// Only the input of the picture has a longer time, and only once there is one, which
	// can be long after this request began. All its requests, of a new encoder too, count
	// together, and the watchers of the encoder ask it.
	var refusal *encoderRefusal
	picture, _ := ctx.Value(encoderInputKey{}).(encoderInputRequestScope)
	if core.IsPlaybackProbe(ctx) {
		picture.scope = nil
	}
	quiet, most := time.Now(), cmp.Or(m.encoderSilence, maxEncoderSilence)
	for {
		n, rerr, werr := w(ctx, g, start+written, length-written)
		written += n
		at := start + written
		if n > 0 {
			refusals.progress()
			quiet = time.Now()
			// What was stored before the refused place says nothing about the server.
			back := g.served(at-n, at, false)
			if picture.scope != nil {
				picture.scope.refusal.bytes(back)
			}
		}
		if rerr == nil || werr != nil || ctx.Err() != nil {
			return written, rerr, werr
		}
		if refusal == nil && picture.scope != nil && s.mediaBytes.Load() > 0 && s.caps.BroadcastBitrateKbps <= 0 {
			refusal, refusals.limit = &picture.scope.refusal, maxRefusalWait
		}
		outage := refusal != nil && g.outage(rerr)
		if outage || refusal != nil && errors.Is(rerr, debrid.ErrRateLimited) {
			refusals.since = g.refused(at, m.now(), true)
		}
		wait, ok := refusals.allows(m.now(), rerr)
		if outage {
			wait, ok = refusals.rests(m.now())
		}
		if !ok || !s.isRegistered() || s.caps.BroadcastBitrateKbps > 0 {
			refusal.waitUntil(time.Time{})
			waited := refusal != nil && !refusals.since.IsZero()
			if !waited {
				m.noteEncoderReadFailure(ctx, g, at, rerr)
				return written, rerr, nil
			}
			refusal.giveUp()
			if g.giveUp(rerr) { // else FFmpeg only asks again after the end
				g.noteReadFailure(rerr)
				m.log.Warn("source read failed; not waiting any longer", "session", s.id, "release", g.releaseID(), "offset", at, "err", rerr)
				m.backgroundLook(s, g, g.timeMapSnapshot().TimeAt(at), true)
			}
			return written, rerr, nil
		}
		m.noteRefusalWait(s, g, rerr, wait)
		brief := refusal != nil && !outage && refusals.tries == 0 && wait <= briefRefusal
		if !brief && g.looksForAnother(m.now()) {
			g.noteReadFailure(rerr)
			m.backgroundLook(s, g, g.timeMapSnapshot().TimeAt(at), true)
		}
		pause := max(0, min(wait, most-time.Since(quiet)))
		refusal.waitUntil(time.Now().Add(pause + encoderAsksAgain))
		if !m.outlast(ctx, s, g, &refusals, pause) {
			refusal.waitUntil(time.Time{})
			return written, rerr, nil
		}
		if pause < wait {
			return written, rerr, nil // the encoder asks again before it gives up
		}
	}
}

// encoderRefusal is until when an encoder's input waits for a source that refuses, over
// the requests that FFmpeg makes meanwhile. A nil one does nothing.
type encoderRefusal struct {
	mu    sync.Mutex
	until time.Time // on the wall clock, for the encoder's watchers
	gone  time.Time // when the wait had last run out; zero while the film goes on
}

// bytes notes that the encoder gets some, and whether they show that the server is back.
func (r *encoderRefusal) bytes(back bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.until = time.Time{}
	if back {
		r.gone = time.Time{}
	}
}

func (r *encoderRefusal) giveUp() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.gone = time.Now()
}

func (r *encoderRefusal) waitUntil(until time.Time) {
	if r != nil {
		r.mu.Lock()
		r.until = until
		r.mu.Unlock()
	}
}

func (r *encoderRefusal) waits(now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return now.Before(r.until)
}

// writerTo copies length bytes of g's source from off.
type writerTo func(ctx context.Context, g *generation, off, length int64) (written int64, rerr, werr error)
