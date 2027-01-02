package playback

import (
	"cmp"
	"context"
	"errors"
	"sync"
	"syscall"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

const (
	// filmPiecesLeft is how long the app of a film in pieces hasn't asked for one when it
	// counts as left: two pieces and a little more.
	filmPiecesLeft = 2*transcode.DefaultSegmentDuration + 2*time.Second
	// filmFileLeft is the same for a film as one file. An app that has got all it asked for
	// may show that for a while.
	filmFileLeft = 30 * time.Second
	// filmUntaken is how long nobody has taken anything of a film as one file when a newer
	// press of its viewer may have its place. A player with a big stock takes nothing for
	// that long only while it is paused.
	filmUntaken = 45 * time.Second
	// filmQuiet is how long it is when a press begins to wait for that.
	filmQuiet = 15 * time.Second
)

// filmRequests follows what an app asks for of a film. Television apps for lists and
// Xtream sign-ins never say that somebody has left.
type filmRequests struct {
	mu     sync.Mutex
	open   int
	ended  time.Time
	broken bool // the app itself broke the last one off
	pieces bool
	from   string // the address the last one came from

	writing int       // requests whose app takes nothing just now
	taken   time.Time // when something was last taken, or offered
}

// offer notes that something is written to the app, and took that it has gone through.
func (f *filmRequests) offer(now time.Time) {
	f.mu.Lock()
	f.writing++
	f.taken = now
	f.mu.Unlock()
}

func (f *filmRequests) took(n int, now time.Time) {
	f.mu.Lock()
	f.writing--
	if n > 0 {
		f.taken = now
	}
	f.mu.Unlock()
}

// untaken is how long until a newer press of the viewer may have the place of a film as one
// file. It counts for the film, not for one request. An app that waits for Ether watches.
func (f *filmRequests) untaken(started, now time.Time) (in time.Duration, ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pieces || f.open > f.writing {
		return 0, false
	}
	last := started
	if f.taken.After(last) {
		last = f.taken
	}
	quiet := now.Sub(last)
	return max(filmUntaken-quiet, 0), quiet >= filmQuiet
}

// begin notes a request; the function it returns ends it.
func (f *filmRequests) begin(ctx context.Context, oneFile bool, now func() time.Time) func(error) {
	f.mu.Lock()
	f.open++
	f.pieces = !oneFile
	f.from = cmp.Or(core.AskedFrom(ctx), f.from)
	f.mu.Unlock()
	return func(err error) {
		broken := errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNRESET)
		f.mu.Lock()
		f.open--
		f.ended, f.broken = now(), broken
		f.mu.Unlock()
	}
}

// address is where the app is, which started at the address start.
func (f *filmRequests) address(start string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return cmp.Or(f.from, start)
}

// left is how long until the film counts as left, if nobody asks for it until then.
func (f *filmRequests) left(started, now time.Time) (in time.Duration, busy bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	after, last := filmFileLeft, f.ended
	switch {
	case f.open > 0:
		return 0, true
	case last.IsZero():
		last = started
	case f.pieces:
		after = filmPiecesLeft
	case f.broken:
		return 0, false
	}
	return max(after-now.Sub(last), 0), false
}

// neverReports are the apps that don't say what they do with a film. All that is known of
// them is what they ask for and take.
func neverReports(protocol core.Protocol) bool {
	switch protocol {
	case "m3u", "xtream", "stremio", "webdav":
		return true
	}
	return false
}

// filmLeaver reports how long ago the viewer of a press asked for s, if it is a film of
// theirs from before that press that no other app than one of their lists plays. Without an
// address it reports a film as one file, wherever it plays, that nobody takes anything of.
func (s *session) filmLeaver(viewer int64, ip string, pressed, now time.Time) (core.FilmLeaver, bool) {
	if !s.mu.TryLock() { // every film's lock is in hand here
		return core.FilmLeaver{}, false
	}
	defer s.mu.Unlock()
	if s.closed || s.preparedOnly || s.user.ID != viewer || s.startedAt.After(pressed) || !neverReports(s.caps.Protocol) {
		return core.FilmLeaver{}, false
	}
	if ip == "" {
		in, ok := s.asked.untaken(s.startedAt, now)
		return core.FilmLeaver{ID: s.id, Client: s.caps.ClientID, App: s.caps.App, LeftIn: in}, ok
	}
	if s.asked.address(s.caps.ClientIP) != ip || s.caps.Protocol != "m3u" && s.caps.Protocol != "xtream" {
		return core.FilmLeaver{}, false
	}
	in, busy := s.asked.left(s.startedAt, now)
	return core.FilmLeaver{ID: s.id, Client: s.caps.ClientID, App: s.caps.App, Busy: busy, LeftIn: in}, true
}

// FilmLeavers lists the films that a viewer's apps for lists have open at one address, or
// without one those that nobody takes anything of.
func (m *Manager) FilmLeavers(viewer int64, ip string, pressed time.Time) (films []core.FilmLeaver) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	for _, s := range m.sessions {
		if s.ident.decisionHead {
			continue
		}
		if f, ok := s.filmLeaver(viewer, ip, pressed, now); ok {
			films = append(films, f)
		}
	}
	return films
}

// FilmWrites lets the writer of a film as one file tell when its app takes something.
func (m *Manager) FilmWrites(id string) (offer func(), took func(int)) {
	s := m.lookup(id)
	if s == nil {
		return nil, nil
	}
	return func() { s.asked.offer(m.now()) }, func(n int) { s.asked.took(n, m.now()) }
}

// EndFilmLeaver ends such a film, unless its viewer has come back or the press of ctx was
// given up meanwhile.
func (m *Manager) EndFilmLeaver(ctx context.Context, id string, viewer int64, ip string, pressed time.Time) bool {
	m.mu.Lock()
	s := m.sessions[id]
	if s == nil || ctx.Err() != nil {
		m.mu.Unlock()
		return false
	}
	if f, ok := s.filmLeaver(viewer, ip, pressed, m.now()); !ok || f.Busy || f.LeftIn > 0 {
		m.mu.Unlock()
		return false
	}
	g := m.detachSessionLocked(s)
	m.mu.Unlock()
	m.finishSessionStop(context.Background(), s, g)
	return true
}
