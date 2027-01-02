package plex

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	clientcaps "github.com/braedonsaunders/ether/internal/frontend/kit/caps"
)

// A Plex client changes the audio or subtitle track of a playing item by
// restarting it: PUT /library/parts/{part}?subtitleStreamID= (or
// audioStreamID=), stop the transcode, then a new decision or part read for
// the same item at the current offset. That restart must play the release the
// viewer was watching. The track ids it names belong to that release, and
// another release has different streams and timing.
//
// Without a pin the restart is an ordinary Auto (or Play Version) request.
// A burned-in subtitle turns direct play into a transcode carrying the
// client's quality bitrate, so source selection drops both the live session
// and the remembered release when either exceeds that bitrate, and the
// resolver picks another release. After a stop, an expired resolver answer
// can pick another release too.
//
// The track change pins the release. Every play of the same version on this
// viewer, client and title then opens that exact release while its session is
// live, or within trackRestartWindow of the change or of the last stop. A
// pinned release that can no longer open falls back through normal version
// admission. Picking another version, or playing again after the window,
// ends the pin.
const trackRestartWindow = 2 * time.Minute

type trackRestart struct {
	// selection is the version the playback asked for ("" = Auto) and
	// release the release it plays.
	selection string
	release   string
	pinned    bool
	at        time.Time
}

type trackRestarts struct {
	mu sync.Mutex
	m  map[playIdentityKey]*trackRestart
}

func newTrackRestarts() *trackRestarts {
	return &trackRestarts{m: map[playIdentityKey]*trackRestart{}}
}

// entryLocked returns k's entry, creating it when there is room after
// dropping idle entries.
func (t *trackRestarts) entryLocked(k playIdentityKey, now time.Time) *trackRestart {
	if e := t.m[k]; e != nil {
		return e
	}
	if len(t.m) >= maxPlayIdentities {
		for key, e := range t.m {
			if now.Sub(e.at) > playIdentityTTL {
				delete(t.m, key)
			}
		}
		if len(t.m) >= maxPlayIdentities {
			return nil
		}
	}
	e := &trackRestart{}
	t.m[k] = e
	return e
}

// admitted records the release a play of selection opened on. Another
// version's release ends a pin.
func (t *trackRestarts) admitted(k playIdentityKey, selection, release string, now time.Time) {
	if t == nil || !k.valid() || release == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	e := t.entryLocked(k, now)
	if e == nil {
		return
	}
	if e.pinned && release == e.release {
		e.at = now
		return
	}
	*e = trackRestart{selection: selection, release: release, at: now}
}

// pin is called on a track change. live is the release the session for k
// reads now ("" when it has already stopped). Without a live session, only a
// play stopped within trackRestartWindow is pinned: a track picked on a
// detail page long after playback ended leaves the next play free.
func (t *trackRestarts) pin(k playIdentityKey, live string, now time.Time) {
	if t == nil || !k.valid() {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	e := t.m[k]
	if live == "" {
		if e == nil || e.release == "" || now.Sub(e.at) > trackRestartWindow {
			return
		}
	} else {
		// With no admission seen, a restart may ask for Auto or for this
		// release by name.
		if e = t.entryLocked(k, now); e == nil {
			return
		}
		e.release = live
	}
	e.pinned, e.at = true, now
}

// stopped records the release a stopping session read (after any failover)
// and restarts the window: a client may stop before it changes the track.
func (t *trackRestarts) stopped(k playIdentityKey, release string, now time.Time) {
	if t == nil || !k.valid() {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	e := t.m[k]
	if e == nil && release != "" {
		e = t.entryLocked(k, now)
	}
	if e == nil {
		return
	}
	if release != "" && !e.pinned {
		e.release = release
	}
	e.at = now
}

// release is the pinned release for a play of selection, if any. live is
// the release the session for k reads now ("" when there is none).
func (t *trackRestarts) release(k playIdentityKey, selection, live string, now time.Time) (string, bool) {
	if t == nil || !k.valid() {
		return "", false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	e := t.m[k]
	if e == nil || !e.pinned {
		return "", false
	}
	if selection != e.selection && selection != e.release {
		e.pinned = false // the viewer picked another version
		return "", false
	}
	if live != e.release && now.Sub(e.at) > trackRestartWindow {
		e.pinned = false // the playback ended; a new play chooses again
		return "", false
	}
	e.at = now
	return e.release, true
}

// lastRelease is the release k last played, when that play was admitted or
// stopped within window of now ("" otherwise).
func (t *trackRestarts) lastRelease(k playIdentityKey, window time.Duration, now time.Time) string {
	if t == nil || !k.valid() {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if e := t.m[k]; e != nil && now.Sub(e.at) <= window {
		return e.release
	}
	return ""
}

func (t *trackRestarts) pending(k playIdentityKey, now time.Time) bool {
	if t == nil || !k.valid() {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	e := t.m[k]
	return e != nil && e.pinned && now.Sub(e.at) <= trackRestartWindow
}

func (s *Server) admittedSession(k playIdentityKey) (*frontend.PlaySession, bool) {
	if pb := s.playback(); pb != nil {
		if id := s.playIDs.admittedPlayID(k); id != "" {
			return pb.Session(id)
		}
	}
	return nil, false
}

// liveRelease is the release the playback session for this viewer, client
// and title reads now (after any failover), or "".
func (s *Server) liveRelease(userID int64, clientID string, key frontend.RatingKey) string {
	if ps := s.livePlay(playIdentityKey{userID: userID, clientID: clientID, key: key}); ps != nil {
		return ps.Resolution.Release.ID
	}
	return ""
}

func (s *Server) livePlay(k playIdentityKey) *frontend.PlaySession {
	pb := s.playback()
	if pb == nil {
		return nil
	}
	ps, ok := s.admittedSession(k)
	if !ok {
		ps, ok = pb.SessionFor(k.userID, k.clientID, k.key)
	}
	if !ok || ps == nil || ps.PreparedOnly || ps.Resolution == nil {
		return nil
	}
	return ps
}

// leavePinned ends the pin when another copy was opened in place of the pinned one.
// Until then every step of the same start asked for the old copy again.
func (s *Server) leavePinned(ik playIdentityKey, ps *frontend.PlaySession) {
	if ps != nil && ps.Resolution != nil && ps.Resolution.Release.ID != "" {
		s.trackRestarts.tookOver(ik, ps.Resolution.Release.ID)
	}
}

// tookOver ends a pin on a copy that playback has left for another one.
func (t *trackRestarts) tookOver(k playIdentityKey, release string) {
	if t == nil || !k.valid() {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if e := t.m[k]; e != nil && e.pinned && e.release != release {
		e.release, e.pinned = release, false
	}
}

// openCause is why a copy can't be opened. What the viewer reads about a version
// does not say it.
func openCause(err error) error {
	if picked := (*frontend.PickedVersionError)(nil); errors.As(err, &picked) && picked.Cause != nil {
		return picked.Cause
	}
	return err
}

// pinnedCopyFailed reports that the pinned copy can't be opened, so that the
// restart chooses again. That includes a copy of which nothing arrived in the
// time a start has. One that is slow but still arrives is waited for, and an
// error that says nothing about the copy, such as a busy database or a viewer
// at the limit of streams, is answered as it is. The caller's own end is for the
// caller to see.
func pinnedCopyFailed(err error) bool {
	cause := openCause(err)
	if errors.Is(cause, frontend.ErrSourceUnavailable) && errors.Is(cause, frontend.ErrPrepareSlow) {
		return true // a host that did not answer in time
	}
	for _, other := range []error{
		frontend.ErrPlaybackSourceArriving, frontend.ErrPreparing, frontend.ErrPrepareSlow, frontend.ErrJobsBusy,
		frontend.ErrStreamLimit, frontend.ErrUnauthorized, frontend.ErrPolicyUnconfirmed,
	} {
		if errors.Is(cause, other) {
			return false
		}
	}
	if frontend.DatabaseBusy(cause) {
		return false
	}
	return versionSourceUnavailable(err) || !errors.Is(err, context.Canceled)
}

// restartRelease is the release a play of selection must open: the pinned
// release (exact) after a track change, else selection itself.
func (s *Server) restartRelease(ik playIdentityKey, selection string) (string, bool) {
	if s.isExpKindKey(ik.key) {
		return selection, false
	}
	live := ""
	if ps := s.livePlay(ik); ps != nil {
		live = ps.Resolution.Release.ID
		if ps.Failovers > 0 {
			s.trackRestarts.tookOver(ik, live)
		}
	}
	if rel, ok := s.trackRestarts.release(ik, selection, live, s.now()); ok {
		return rel, true
	}
	return selection, false
}

// expire drops entries idle for playIdentityTTL.
func (t *trackRestarts) expire(now time.Time) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for k, e := range t.m {
		if now.Sub(e.at) > playIdentityTTL {
			delete(t.m, k)
		}
	}
}

// midStreamCapWindow is how long after a play stopped a capped restart of the
// same title at an offset still counts as the same play.
const midStreamCapWindow = 5 * time.Minute

// midStreamRelease is the release this viewer, client and title are playing
// or stopped playing within midStreamCapWindow.
func (s *Server) midStreamRelease(ik playIdentityKey) string {
	if ik.key.IsPluginKey() {
		return ""
	}
	if rel := s.liveRelease(ik.userID, ik.clientID, ik.key); rel != "" {
		return rel
	}
	return s.trackRestarts.lastRelease(ik, midStreamCapWindow, s.now())
}

// midStreamKeep is the release a mobile client's capped restart keeps: a
// declared-height preference (see sourceSelectionCaps) applies to a new play,
// not to a restart at an offset of the title this client was just playing.
func (s *Server) midStreamKeep(pr *Request, p *playRequest, caps frontend.ClientCaps) string {
	if p.offset <= 0 || caps.PreferredSourceHeight <= 0 || !clientcaps.Mobile(caps) {
		return ""
	}
	return s.midStreamRelease(s.playIdentityFor(pr, p.key))
}
