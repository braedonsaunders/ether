package plex

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/lru"
)

// How long the copies of a picked version have, counted from the press and not from
// each request the app makes for it. A test shortens them.
var (
	// pickedVersionWait is all they get, and what they get while no other version is
	// known to be ready.
	pickedVersionWait = frontend.PickedVersionWait
	// pickedSilentWait is what they get when one is, unless a copy delivers by then.
	pickedSilentWait = frontend.PickedSilentWait
	// pickedDecisionWait is left for the decision when the queue took the rest.
	pickedDecisionWait = time.Second
)

// pressMemory is how long a press may be under way before the next request for the same
// version counts as a new one.
const pressMemory = 15 * time.Second

type pressKey struct {
	playIdentityKey
	selector string
}

type press struct {
	queueItem int64
	*frontend.PickedPress
	gaveWay time.Time // when another copy took over
	copy    string    // that copy, "" for Auto
	session string    // the app's playback it took over in, "" when the app names none
}

// other reports a playback that began after another copy took over in this press: the
// viewer pressed Play again, and gets the version they picked if it plays now.
func (p press) other(session string) bool {
	return !p.gaveWay.IsZero() && p.session != "" && session != "" && p.session != session
}

// pickedPresses knows when a version that is being opened was pressed.
type pickedPresses struct {
	mu    sync.Mutex
	under *lru.Cache[pressKey, press]
}

// remember keeps what plays instead: one press asks for the version it picked twice, once
// for the decision and once for the stream, and must not wait for it twice.
func (p *pickedPresses) remember(k pressKey, copy, session string, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.under == nil {
		return
	}
	if at, ok := p.under.Get(k); ok {
		at.gaveWay, at.copy, at.session = now, copy, session
		p.under.Add(k, at)
	}
}

// instead is what remember kept for this press.
func (p *pickedPresses) instead(k pressKey, session string, now time.Time) (copy string, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.under == nil {
		return "", false
	}
	at, ok := p.under.Get(k)
	return at.copy, ok && !at.gaveWay.IsZero() && now.Sub(at.gaveWay) <= pressMemory && !at.other(session)
}

func (p *pickedPresses) forget(k pressKey) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.under != nil {
		p.under.Remove(k)
	}
}

// began is the press under way. A new queue item is a new press, and so is a new playback.
func (p *pickedPresses) began(k pressKey, queueItem int64, session string, now time.Time) *frontend.PickedPress {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.under == nil {
		p.under = lru.New(lru.Options[pressKey, press]{MaxEntries: 4 * frontend.MaxPlayQueues})
	}
	at, ok := p.under.Get(k)
	if !ok || at.Took(now) > pressMemory || queueItem != 0 && at.queueItem != queueItem || at.other(session) {
		at = press{queueItem: queueItem, PickedPress: frontend.NewPickedPress(now)}
		p.under.Add(k, at)
	}
	return at.PickedPress
}

// end forgets the press, unless it plays another copy: then it asks once more.
func (p *pickedPresses) end(k pressKey) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.under == nil {
		return
	}
	if at, ok := p.under.Get(k); ok && at.gaveWay.IsZero() {
		p.under.Remove(k)
	}
}

type arrivingSource interface {
	SourceArriving(*frontend.User, frontend.RatingKey, frontend.ClientCaps) (arriving, disk bool)
}

// withPickedPatience ends the returned context when the copies of a picked version have
// had their time. A copy that delivers is no broken one: it keeps the full time.
func (s *Server) withPickedPatience(ctx context.Context, pr *Request, key frontend.RatingKey, caps frontend.ClientCaps, pressed *frontend.PickedPress, ready bool) (context.Context, context.CancelFunc) {
	least := pressed.Took(time.Now()) + pickedDecisionWait
	var silent time.Duration
	switch {
	case s.copySilent(pr, key, caps):
		silent = max(min(pickedSilentWait, frontend.SilentTitleWait), least)
	case ready:
		silent = max(pickedSilentWait, least)
	}
	return s.limitPress(ctx, pr, key, caps, pressed, silent, max(pickedVersionWait, least))
}

func (s *Server) copySilent(pr *Request, key frontend.RatingKey, caps frontend.ClientCaps) bool {
	silence, ok := s.playback().(frontend.SilentCopies)
	return ok && silence.CopySilent(pr.User, key, caps)
}

// pickedRelease is the copy behind a selector of the version list.
func (s *Server) pickedRelease(ik playIdentityKey, selector string) frontend.Release {
	if offer, ok := s.issuedVersion(ik, selector); ok {
		return offer.Release
	}
	return frontend.Release{ID: strings.TrimPrefix(selector, releaseChoicePrefix)}
}

// releaseSilent reports a copy that sent nothing in the last minutes.
func (s *Server) releaseSilent(key frontend.RatingKey, release string) bool {
	silence, ok := s.playback().(frontend.SilentCopies)
	return ok && silence.ReleaseSilent(key, release)
}

// noteSilentPick notes a picked copy that was given up because it sent nothing. What opens
// next does not wait for each of the others as long.
func (s *Server) noteSilentPick(pr *Request, key frontend.RatingKey, caps frontend.ClientCaps, selector string, err error) {
	silence, ok := s.playback().(frontend.SilentCopies)
	source, looks := s.playback().(arrivingSource)
	if !ok || !looks || !errors.Is(err, context.Canceled) {
		return
	}
	if arriving, disk := source.SourceArriving(pr.User, key, caps); !arriving && !disk {
		silence.NoteReleaseSilent(pr.User, key, caps, s.pickedRelease(s.playIdentityFor(pr, key), selector))
	}
}

// autoArriving is arrivingSource for the copy that a queue opens for Auto.
type autoArriving interface {
	AutoSourceArriving(*frontend.User, frontend.RatingKey, frontend.ClientCaps) (arriving, disk bool)
}

// limitPress is PickedPress.Limit for the copies this app opens of a title.
func (s *Server) limitPress(ctx context.Context, pr *Request, key frontend.RatingKey, caps frontend.ClientCaps, pressed *frontend.PickedPress, silent, last time.Duration) (context.Context, context.CancelFunc) {
	source, _ := s.playback().(arrivingSource)
	return pressed.Limit(ctx, silent, last, func() (arriving, disk bool) {
		if source == nil {
			return false, false
		}
		return source.SourceArriving(pr.User, key, caps)
	})
}

// readyInstead are the other listed versions that can take over at once, Auto's first.
func (s *Server) readyInstead(ik playIdentityKey, selector string) []frontend.ReleaseVariant {
	rows := s.playIDs.issued(ik, s.now())
	var picked frontend.Release
	if offer, ok := s.issuedVersion(ik, selector); ok {
		picked = offer.Release
	}
	var broken func(frontend.Release) bool
	if health, ok := s.svc().variants.(frontend.VersionSourceHealth); ok {
		broken = func(r frontend.Release) bool { return health.VersionSourceUnavailable(ik.key, r) }
	}
	var ready []frontend.ReleaseVariant
	for _, row := range rows {
		if frontend.ReadyInstead(row, selector, picked, broken) {
			ready = append(ready, row)
		}
	}
	return ready
}
