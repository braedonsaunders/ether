package livetv

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type deviceSwitchKey struct{}

var errDeviceSwitchSuperseded = errors.New("live tune superseded")

type deviceSwitch struct {
	s              *Service
	id             string
	userID         int64
	caps           core.ClientCaps
	callerHandover bool
	cancel         context.CancelCauseFunc
	previous       map[string]bool
	pressed        time.Time    // when the request came in
	ending         sync.Mutex   // held while makeRoom decides for it
	ended          atomic.Bool  // a channel or film of somebody has ended for it (makeRoom)
	patience       patience     // how long it has waited
	lastAsk        bool         // it has asked once more after that (idleEnds)
	over           bool         // guarded by s.mu
	archive        bool         // it is no channel, but a programme that is over
	shared         *viewerPlace // it plays what its viewer is recording

	// A start of an app that names no device, at its viewer's limit (lockLookAlike).
	viewer  string
	limit   int
	beside  bool         // it opens beside what its viewer has left, and settles afterwards
	promise string       // that channel or film
	asked   atomic.Int64 // how long providers were asked for their open connections (recheckLogin)
}

func switchConflicts(oldUser int64, old core.ClientCaps, userID int64, caps core.ClientCaps) bool {
	return oldUser == userID && old.ClientID == caps.ClientID &&
		(caps.MultiviewGroup == "" || old.MultiviewGroup != caps.MultiviewGroup || old.MultiviewTile == caps.MultiviewTile)
}

func (s *Service) beginDeviceSwitch(ctx context.Context, userID int64, caps core.ClientCaps, id string) (context.Context, *deviceSwitch) {
	ctx, cancel := context.WithCancelCause(ctx)
	tx := &deviceSwitch{s: s, id: id, userID: userID, caps: caps, callerHandover: core.LiveHandover(ctx), cancel: cancel, pressed: core.Pressed(ctx, s.clockNow())}
	if caps.ClientID != "" && !lookAlike(caps) {
		s.mu.Lock()
		if tx.lateLocked() {
			s.mu.Unlock()
			cancel(errDeviceSwitchSuperseded)
			return ctx, tx
		}
		for oldID, old := range s.deviceSwitches {
			if switchConflicts(old.userID, old.caps, userID, caps) {
				old.cancel(errDeviceSwitchSuperseded)
				delete(s.deviceSwitches, oldID)
			}
		}
		if s.deviceSwitches == nil {
			s.deviceSwitches = make(map[string]*deviceSwitch)
		}
		s.deviceSwitches[id] = tx
		s.mu.Unlock()
	}
	return context.WithValue(ctx, deviceSwitchKey{}, tx), tx
}

// lateLocked reports that this device has pressed again since, and that the later press was
// quicker to get here. Caller holds s.mu.
func (tx *deviceSwitch) lateLocked() bool {
	later := func(user int64, caps core.ClientCaps, pressed time.Time) bool {
		return pressed.After(tx.pressed) && !caps.GuidePreview && switchConflicts(user, caps, tx.userID, tx.caps)
	}
	for _, other := range tx.s.deviceSwitches {
		if later(other.userID, other.caps, other.pressed) {
			return true
		}
	}
	for _, ss := range tx.s.sessions {
		if later(ss.info.UserID, ss.caps, ss.pressed) {
			return true
		}
	}
	return false
}

func (tx *deviceSwitch) abort() {
	tx.cancel(nil)
	tx.s.mu.Lock()
	delete(tx.s.deviceSwitches, tx.id)
	tx.over = true
	tx.s.mu.Unlock()
}

// lockAdmission holds the service lock on success so checking the device
// generation, counting streams and inserting the session form one operation.
func (tx *deviceSwitch) lockAdmission(ctx context.Context, u *core.User, c Channel) error {
	s := tx.s
	s.mu.Lock()
	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return err
	}
	var replaced []*session
	if tx.caps.ClientID != "" && !lookAlike(tx.caps) {
		tx.previous = make(map[string]bool)
		for id, old := range s.sessions {
			if !switchConflicts(old.info.UserID, old.caps, tx.userID, tx.caps) {
				continue
			}
			// A change of multiview group ends that group immediately.
			// Replacements within the same mode can keep the old stream.
			if old.caps.MultiviewGroup != tx.caps.MultiviewGroup {
				delete(s.sessions, id)
				replaced = append(replaced, old)
				continue
			}
			tx.previous[id] = true
		}
	}
	s.mu.Unlock()
	tx.closePrevious(replaced)

	films := func() []*core.PlaySession {
		if s.o.Playback == nil {
			return nil
		}
		return s.o.Playback.Sessions()
	}
	playing := films()
	s.mu.Lock()
	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return err
	}
	limit := u.StreamLimit
	if s.o.StreamLimit != nil {
		limit = s.o.StreamLimit(u)
	}
	if limit > 0 {
		tx.shared = tx.sharedPlaceLocked(ctx, c)
	}
	if (limit > 0 || tx.caps.AppLimit > 0) && lookAlike(tx.caps) {
		s.mu.Unlock()
		return tx.lockLookAlike(ctx, u.Username, limit, c)
	}
	for last := recorderOf(ctx) != nil; limit > 0 && tx.shared == nil && s.activeStreamCountLocked(u.ID, tx.caps.MultiviewGroup, tx.caps.ClientID, playing, tx.previous) >= limit; {
		s.mu.Unlock()
		if last {
			return core.ErrStreamLimit
		}
		last = !tx.idleEnds(ctx, limit, tx.previous) // then this count is the last one
		if err := ctx.Err(); err != nil {
			return err
		}
		playing = films()
		s.mu.Lock()
	}
	return nil
}

// takeShare takes the place of ss among its viewer's streams.
func (ss *session) takeShare(limiter channelLimiter) func() error {
	return func() error {
		if limiter == nil {
			return nil
		}
		ss.mu.Lock()
		reserve := ss.paused.reserve
		ss.mu.Unlock()
		if err := reserve(); err != nil {
			return err
		}
		ss.mu.Lock()
		closed := ss.closed
		ss.reserved = !closed
		ss.mu.Unlock()
		if closed {
			ss.endGroup(limiter)
			return core.ErrNotFound
		}
		return nil
	}
}

// reserve takes the place of a start among its viewer's streams, unless it settles later.
func (tx *deviceSwitch) reserve(ctx context.Context, admit func() error) error {
	if tx.beside {
		return nil
	}
	err := admit()
	if !errors.Is(err, core.ErrStreamLimit) {
		return err
	}
	if tx.s.makeRoom(ctx, need{}) {
		err = admit()
	}
	return err
}

func (tx *deviceSwitch) commit(ctx context.Context, ss *session, archive *catchUpSession) error {
	s := tx.s
	s.mu.Lock()
	ss.mu.Lock()
	vela := ss.velaLive
	ss.mu.Unlock()
	same := map[string]bool{} // what goes on under the public ID it had
	if vela != nil && vela.SessionID != "" {
		for id := range tx.previous {
			if old := s.sessions[id]; old != nil {
				old.mu.Lock()
				same[id] = old.velaLive != nil && old.velaLive.SessionID == vela.SessionID
				old.mu.Unlock()
			}
		}
	}
	ss.mu.Lock()
	if err := ctx.Err(); err != nil { // nothing is waited for after this
		ss.mu.Unlock()
		s.mu.Unlock()
		return err
	}
	if ss.closed || s.sessions[tx.id] != ss {
		ss.mu.Unlock()
		s.mu.Unlock()
		return core.ErrNotFound
	}
	ss.ready, ss.readyAt = true, s.o.Now()
	ss.catchUp = archive
	ss.mu.Unlock()
	var replaced []*session
	for id := range tx.previous {
		if old := s.sessions[id]; old != nil && !(tx.callerHandover && isHandoverLiveSession(old, tx.userID, tx.caps, true)) {
			old.velaReplaced.Store(same[id])
			delete(s.sessions, id)
			replaced = append(replaced, old)
		}
	}
	delete(s.deviceSwitches, tx.id)
	s.mu.Unlock()
	tx.closePrevious(replaced)
	if r, ok := ctx.Value(viewerRouteKey{}).(viewerRoute); ok && r.committed != nil && !tx.callerHandover && !tx.caps.GuidePreview && tx.caps.ClientID != "" && !lookAlike(tx.caps) {
		r.committed(ctx, tx.userID, tx.caps, tx.pressed)
	}
	if vela != nil && vela.SessionID != "" {
		s.emitDirectVelaPlayback(ctx, ss, "SessionStarted", nil)
	}
	return nil
}

func (tx *deviceSwitch) closePrevious(replaced []*session) {
	for _, old := range replaced {
		tx.s.sessionLog(old).Info("live session superseded", "replacement_session", tx.id)
		tx.s.closeReplaced(old)
	}
	if len(replaced) != 0 {
		tx.s.notifySessionsChanged()
	}
}

func (s *Service) closeReplaced(old *session) {
	old.closeWithReason(s, false, true)
	if SessionRoute(old.info.ID) != "" && s.o.SessionExpired != nil {
		s.o.SessionExpired(old.info.ID)
	}
}
