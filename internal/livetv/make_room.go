package livetv

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// Who may be ended for a press is decided here and nowhere else, whatever the press lacks
// and whatever app it comes from. Nobody who is watching is, nor is a running recording.
// In this order:
//
//	a) what nobody waits for: spare lines and outputs without a viewer, any number of them;
//	b) the old channel of the same device, where the app names its device;
//	c) of apps that don't name it, with the same sign-in and address: the channel or film
//	   that nobody has asked for for longest, once it counts as left;
//	d) for a line or a converting place, the channel of anybody that is paused longest;
//	e) for a line, one whose provider has sent nothing for iptvStartMax.
//
// Of b to e a press ends one, whatever limits it meets on its way. A running channel that
// opens its input again is no press: it gets a and d.

// need is what a start lacks: a line of a provider account, a converting place, or a place
// among its viewer's streams.
type need struct {
	account string // of this provider account
	channel string // for this channel, whose own output stays
	encoder bool
	app     string // among the streams of this list or sign-in only
	own     bool   // from nobody else, if the press ends a channel for it
	gone    bool   // from nobody else but an app that no longer asks for anything
}

// ofViewer reports that a place among the viewer's streams is lacking.
func (n need) ofViewer() bool { return n.account == "" && !n.encoder }

// pressOf is the press a start belongs to; nil for a channel that runs already.
func pressOf(ctx context.Context) *deviceSwitch {
	tx, _ := ctx.Value(deviceSwitchKey{}).(*deviceSwitch)
	return tx
}

// makeRoom ends the first that may be ended for n, and reports whether it did: the caller
// asks for its place again then.
func (s *Service) makeRoom(ctx context.Context, n need) bool {
	again, _ := s.makesRoom(ctx, n)
	return again
}

// makesRoom is makeRoom. waited tells that nothing ended: the press only had to wait to see
// what it has, and a place may have come free by itself meanwhile.
func (s *Service) makesRoom(ctx context.Context, n need) (again, waited bool) {
	if ctx.Err() != nil {
		return false, false
	}
	if n.encoder {
		if s.broadcasts.makeRoom(ctx, nil) {
			return true, false
		}
	} else if n.account != "" {
		if s.inputRelay.taps.endSpares(ctx, n.account) || s.preemptIdleProvider(ctx, n.account, n.channel) {
			return true, false
		}
	}
	if wakingLive(ctx) {
		return false, false
	}
	tx, stream := pressOf(ctx), n.ofViewer()
	if tx == nil || recorderOf(ctx) != nil {
		return !stream && !n.own && s.endLongestPaused(ctx, n, false), false
	}
	tx.ending.Lock() // several inputs may be tried for one press
	defer tx.ending.Unlock()
	if tx.ended.Load() {
		return false, false
	}
	old, waited, unsure := tx.endOld(ctx, n)
	if !old && (waited || unsure) {
		return !unsure && ctx.Err() == nil, true
	}
	if old || !stream && !n.own && (s.endLongestPaused(ctx, n, false) || n.account != "" && !n.gone && s.endLongestPaused(ctx, n, true)) {
		tx.ended.Store(true)
		if n.encoder {
			s.broadcasts.yieldIdleForCapacity(ctx, nil)
		} else {
			s.preemptIdleProvider(ctx, n.account, n.channel)
		}
		return true, false
	}
	return false, false
}

// endOld is b or c. While the device's old channel is busy and may hold what is lacking, it
// waits. unsure tells that it never came to know: then nobody else's channel ends either.
func (tx *deviceSwitch) endOld(ctx context.Context, n need) (ended, waited, unsure bool) {
	if lookAlike(tx.caps) {
		return tx.endLeft(ctx, n), false, false
	}
	s := tx.s
	s.mu.Lock()
	var old []*session
	on, unsure := tx.previousOnLocked(n)
	for unsure && len(on) == 0 && !tx.patience.over() {
		s.mu.Unlock()
		waited = true
		goes := tx.patience.pause(ctx)
		s.mu.Lock()
		if !goes {
			break
		}
		on, unsure = tx.previousOnLocked(n)
	}
	for _, ss := range on {
		if ss = s.takeLocked(ctx, ss.info.ID); ss != nil {
			old = append(old, ss)
		}
	}
	s.mu.Unlock()
	if len(old) > 0 {
		tx.patience.ends(ctx, func() { tx.closePrevious(old) })
		return true, waited, unsure
	}
	// The old channel may be read by another server, which this one ends nothing of
	// until it has admitted the new one. A full line is not admitted before.
	ended = !unsure && n.account != "" && !tx.callerHandover && !tx.caps.GuidePreview && tx.caps.ClientID != "" &&
		s.o.AwayStreams != nil && s.o.AwayStreams.EndAwayLine(ctx, tx.userID, tx.caps, n.account, tx.pressed)
	return ended, waited, unsure
}

// has reports that ending ss would give n. Caller holds ss.mu.
func (n need) hasLocked(ss *session) bool {
	if ss.parked() {
		return false
	}
	switch {
	case n.encoder:
		return ss.encoderWorkLocked() != nil
	case n.account != "":
		return ss.holdsAccountLocked(n.account)
	case n.app != "":
		return ss.caps.App == n.app
	}
	return true
}

// previousOnLocked is what this device had before that n could come from, and does not keep.
// unsure tells of a channel that is busy just now and may be on that account or on another.
// Caller holds s.mu.
func (tx *deviceSwitch) previousOnLocked(n need) (on []*session, unsure bool) {
	for id := range tx.previous {
		old := tx.s.sessions[id]
		if old == nil || old.parked() || isHandoverLiveSession(old, tx.userID, tx.caps, tx.callerHandover) {
			continue
		}
		if n != (need{channel: n.channel}) {
			if old.mu.TryLock() { // one that starts or ends just now is this device's too
				has := n.hasLocked(old)
				old.mu.Unlock()
				if !has {
					continue
				}
			} else if old.ready && n.account != "" { // its channel doesn't change any more
				if may, only := old.info.Channel.onAccount(n.account); !only {
					unsure = unsure || may
					continue
				}
			}
		}
		on = append(on, old)
	}
	return on, unsure
}

// onAccount reports whether any, and whether every input of c is on a provider account.
func (c Channel) onAccount(account string) (may, only bool) {
	if len(c.StreamSources) == 0 {
		return c.SourceID == account, c.SourceID == account
	}
	only = true
	for _, src := range c.StreamSources {
		on := providerSourceID(c, src) == account
		may, only = may || on, only && on
	}
	return may, only
}

// lookAlike reports an app that doesn't say which device it is. Two televisions with the
// same M3U or Xtream address look the same, and a television that changes the channel
// looks like another one.
func lookAlike(caps core.ClientCaps) bool {
	return caps.Protocol == "m3u" || caps.Protocol == "xtream"
}

// quietLeast is how long nobody has to have asked for anything of a channel before it
// counts as left. A player asks for the playlist at least once per target duration.
const quietLeast = 4 * time.Second

// leaver is a channel or film of the same sign-in and address as a press.
type leaver struct {
	id   string
	film bool
	away bool          // on another server
	idle bool          // a film as one file of any app of the viewer, which nobody takes
	busy bool          // something of it is under way
	in   time.Duration // until it counts as left, if nobody asks for it until then
}

// filmLeavers is what the playback engine knows of films: those of a list or sign-in at one
// address, and without an address those as one file that nobody takes anything of.
type filmLeavers interface {
	FilmLeavers(viewer int64, ip string, pressed time.Time) []core.FilmLeaver
	EndFilmLeaver(ctx context.Context, id string, viewer int64, ip string, pressed time.Time) bool
}

// AwayStreams is what the servers of a cluster know of what a viewer plays on the others.
type AwayStreams interface {
	// EndAwayLine ends what this device watches elsewhere on a line of account.
	EndAwayLine(ctx context.Context, viewer int64, caps core.ClientCaps, account string, pressed time.Time) bool
	LeftAway(ctx context.Context, viewer int64, caps core.ClientCaps) []core.FilmLeaver
	EndLeftAway(ctx context.Context, viewer int64, caps core.ClientCaps, id string) bool
}

// leavers lists what this viewer may have left that n could come from, the one left
// longest first. A film holds no line of a TV provider.
func (tx *deviceSwitch) leavers(ctx context.Context, n need) (all []leaver) {
	s, like := tx.s, lookAlike(tx.caps)
	if like {
		s.mu.Lock()
		for _, old := range s.sessions {
			if l, ok := tx.leaverLocked(old, n); ok {
				all = append(all, l)
			}
		}
		s.mu.Unlock()
	}
	films, ok := s.o.Playback.(filmLeavers)
	if ok = ok && n.ofViewer(); ok && like {
		for _, f := range films.FilmLeavers(tx.userID, tx.caps.ClientIP, tx.pressed) {
			if f.Client != tx.caps.ClientID && f.App == tx.caps.App {
				all = append(all, leaver{id: f.ID, film: true, busy: f.Busy, in: f.LeftIn})
			}
		}
	}
	if ok {
		for _, f := range films.FilmLeavers(tx.userID, "", tx.pressed) {
			if f.Client != tx.caps.ClientID && (n.app == "" || f.App == n.app) {
				all = slices.DeleteFunc(all, func(l leaver) bool { return l.film && l.id == f.ID && (l.busy || l.in > f.LeftIn) })
				if !slices.ContainsFunc(all, func(l leaver) bool { return l.id == f.ID }) {
					all = append(all, leaver{id: f.ID, film: true, idle: true, in: f.LeftIn})
				}
			}
		}
	}
	if like && s.o.AwayStreams != nil && n.ofViewer() {
		for _, f := range s.o.AwayStreams.LeftAway(ctx, tx.userID, tx.caps) {
			all = append(all, leaver{id: f.ID, away: true, busy: f.Busy, in: f.LeftIn})
		}
	}
	slices.SortStableFunc(all, func(a, b leaver) int {
		if a.busy != b.busy {
			return map[bool]int{false: -1, true: 1}[a.busy]
		}
		return cmp.Compare(a.in, b.in)
	})
	return all
}

// askedFrom notes where the app of ss is now; address is where it was last.
func (ss *session) askedFrom(ctx context.Context) {
	if ip := core.AskedFrom(ctx); ip != "" {
		ss.from.Store(&ip)
	}
}

func (ss *session) address() string {
	if ip := ss.from.Load(); ip != nil {
		return *ip
	}
	return ss.caps.ClientIP
}

// leaverLocked looks at one channel. One that came after this press isn't its to end, nor is
// one that another press has been promised. Caller holds s.mu.
func (tx *deviceSwitch) leaverLocked(old *session, n need) (leaver, bool) {
	l := leaver{id: old.info.ID}
	if l.id == tx.id || old.parked() || old.info.UserID != tx.userID || old.recorder != nil || !lookAlike(old.caps) || old.caps.App != tx.caps.App || old.address() != tx.caps.ClientIP ||
		old.pressed.After(tx.pressed) || old.promised != nil && old.promised != tx && old.promised.waits() {
		return l, false
	}
	if !old.mu.TryLock() {
		l.busy = true
		return l, true
	}
	defer old.mu.Unlock()
	if !old.ready || old.closed || !n.hasLocked(old) {
		return l, false
	}
	if l.busy = old.activeReads.Load() > 0 || old.pendingDeliveries.Load() > 0; l.busy {
		return l, true
	}
	after := max(quietLeast, 2*tx.s.latencyPolicy().SegmentDuration())
	if old.owned != nil {
		after = max(after, old.owned.tl.targetDuration()+2*time.Second)
	}
	last := old.readyAt
	if heard := old.heard.Load(); heard != nil {
		last = maxTime(last, *heard)
	}
	l.in = after - tx.s.clockNow().Sub(last)
	if old.signs.left.Load() != 0 { // the app itself closed its one long answer
		l.in = 0
	}
	return l, true
}

// endLeft is c: it ends the one this press was promised, or else the one left longest.
func (tx *deviceSwitch) endLeft(ctx context.Context, n need) bool {
	left := slices.DeleteFunc(tx.leavers(ctx, n), func(l leaver) bool { return l.busy || l.in > 0 })
	slices.SortStableFunc(left, func(a, b leaver) int {
		if (a.id == tx.promise) == (b.id == tx.promise) {
			return 0
		} else if a.id == tx.promise {
			return -1
		}
		return 1
	})
	s := tx.s
	for _, l := range left {
		if l.away {
			if ctx.Err() == nil && s.o.AwayStreams.EndLeftAway(ctx, tx.userID, tx.caps, l.id) {
				return true
			}
			continue
		}
		if l.film {
			address := tx.caps.ClientIP
			if l.idle {
				address = ""
			}
			if s.o.Playback.(filmLeavers).EndFilmLeaver(ctx, l.id, tx.userID, address, tx.pressed) {
				return true
			}
			continue
		}
		s.mu.Lock()
		old := s.sessions[l.id]
		if old != nil {
			// Its viewer may have come back since it was looked at.
			if now, ok := tx.leaverLocked(old, n); !ok || now.busy || now.in > 0 {
				old = nil
			} else {
				old = s.takeLocked(ctx, l.id)
			}
		}
		s.mu.Unlock()
		if old == nil {
			continue
		}
		tx.patience.ends(ctx, func() { tx.closePrevious([]*session{old}) })
		if s.o.SessionExpired != nil {
			s.o.SessionExpired(l.id) // whoever keeps its address asks anew
		}
		return true
	}
	return false
}

// endLeftFor ends what the viewer has left meanwhile, if this press has ended nothing yet.
func (tx *deviceSwitch) endLeftFor(ctx context.Context, n need) bool {
	tx.ending.Lock()
	defer tx.ending.Unlock()
	if tx.ended.Load() || !tx.endLeft(ctx, n) {
		return false
	}
	tx.ended.Store(true)
	return true
}

// lateStop is how late an app may tell that it has left its old channel, or a last piece
// may still be on its way.
const lateStop = time.Second

// leaving is the wait of a start for a channel that its viewer may have left. Each one is
// waited for once, until it counts as left: whoever asks for it meanwhile is watching.
type leaving struct {
	mu    sync.Mutex
	only  bool // wait for an app that ends its own; nobody else is meant to
	until time.Time
	seen  map[string]bool
}

// placeComes is how long the place of what a press has ended may need until it is free.
const placeComes = 5 * time.Second

func (w *leaving) ended() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.seen == nil {
		w.seen = map[string]bool{}
	}
	w.until = maxTime(w.until, time.Now().Add(placeComes))
}

// worth reports whether waiting on for n still makes sense.
func (w *leaving) worth(ctx context.Context, tx *deviceSwitch, n need) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := time.Now()
	if w.seen == nil {
		w.seen, w.until = map[string]bool{}, now.Add(lateStop)
	}
	if w.only {
		return now.Before(w.until)
	}
	idle := now
	for _, l := range tx.leavers(ctx, n) {
		if l.idle { // as soon as something is taken it is watched, and no longer waited for
			if !tx.ended.Load() {
				idle = maxTime(idle, now.Add(l.in+stopLook))
			}
			continue
		}
		if !l.busy && !w.seen[l.id] {
			w.seen[l.id] = true
			w.until = maxTime(w.until, now.Add(max(l.in, 0)+stopLook))
		}
	}
	if in := tx.goneSoon(n); in > 0 {
		idle = maxTime(idle, now.Add(in+stopLook))
	}
	return now.Before(maxTime(w.until, idle))
}

// goneSoon is when somebody else's app may give n to this press, which ends one at most.
func (tx *deviceSwitch) goneSoon(n need) time.Duration {
	if n.account == "" || n.own || tx.ended.Load() {
		return 0
	}
	return tx.s.goneSoon(n)
}

// mayLeave reports that n could come from a channel this viewer has left or may leave soon.
func (tx *deviceSwitch) mayLeave(ctx context.Context, n need) bool {
	return len(tx.leavers(ctx, n)) > 0
}

// streams counts what the viewer of this press watches beside it, and how much they may:
// where the list or sign-in has a limit of its own that is reached, what plays of that. Films
// are looked at anew each time: one may have ended since. A press that shares the place of a
// recording adds nothing to its viewer's.
func (tx *deviceSwitch) streams() (count func() (playing, limit int, n need)) {
	var films []*core.PlaySession
	if tx.s.o.Playback != nil {
		films = tx.s.o.Playback.Sessions()
	}
	return func() (int, int, need) { // caller holds s.mu
		if app := tx.appStreamsLocked(films); tx.caps.AppLimit > 0 && app >= tx.caps.AppLimit {
			return app, tx.caps.AppLimit, need{app: tx.caps.App}
		}
		if tx.limit <= 0 || tx.shared != nil {
			return 0, 1, need{}
		}
		return tx.s.activeStreamCountLocked(tx.userID, tx.caps.MultiviewGroup, tx.caps.ClientID, films, map[string]bool{tx.id: true}), tx.limit, need{}
	}
}

// appStreamsLocked counts the other players of this press's list or sign-in. Caller holds
// s.mu.
func (tx *deviceSwitch) appStreamsLocked(films []*core.PlaySession) int {
	if tx.caps.App == "" {
		return 0
	}
	players := map[string]bool{}
	for id, ss := range tx.s.sessions {
		if id != tx.id && ss.info.UserID == tx.userID && ss.caps.App == tx.caps.App && !ss.paused.yielded.Load() {
			players[ss.caps.ClientID] = true
		}
	}
	for _, f := range films {
		if core.SessionCountsForLimit(f) && f.UserID == tx.userID && f.PlaybackGroup == "" && f.Client.App == tx.caps.App && f.ClientID != tx.caps.ClientID {
			players[f.ClientID] = true
		}
	}
	return len(players)
}

// lockLookAlike is lockAdmission for an app that doesn't say which device it is. Where the
// viewer has as many streams as they may, and one may have been left, the new channel opens
// beside it if a line may be free: settle makes the place once there is a picture. Without
// such a line, or while every channel is being watched, the start waits.
func (tx *deviceSwitch) lockLookAlike(ctx context.Context, viewer string, limit int, c Channel) error {
	s := tx.s
	tx.limit, tx.viewer = limit, viewer
	var w leaving
	for last := false; ; {
		count := tx.streams()
		s.mu.Lock()
		if err := ctx.Err(); err != nil {
			s.mu.Unlock()
			return err
		}
		if limit > 0 {
			tx.shared = tx.sharedPlaceLocked(ctx, c)
		}
		playing, most, n := count()
		if playing < most {
			return nil
		}
		s.mu.Unlock()
		if playing == most && s.lineMayBeFree(ctx, c) {
			for _, l := range tx.leavers(ctx, n) {
				if l.busy {
					break
				}
				s.mu.Lock()
				if old := s.sessions[l.id]; old != nil || l.film || l.away {
					if old != nil {
						if _, ok := tx.leaverLocked(old, n); !ok {
							s.mu.Unlock()
							continue
						}
						old.promised = tx
					}
					tx.promise, tx.beside = l.id, true
					return nil
				}
				s.mu.Unlock()
			}
		}
		if last {
			return &core.ViewerStreamLimitError{Viewer: viewer, InUse: playing, Limit: most}
		}
		last = tx.nothingComes(ctx, &w, n)
	}
}

// lineMayBeFree reports that a channel can open without anybody else ending: a source has
// a line left, needs none, or nobody told how many it has.
func (s *Service) lineMayBeFree(ctx context.Context, c Channel) bool {
	accounts := channelAccounts(c)
	return len(accounts) == 0 || slices.ContainsFunc(accounts, func(account string) bool {
		limit := s.sourceConnectionLimit(ctx, account)
		return limit <= 0 || s.inputRelay.taps.inUse(account) < limit
	})
}

// settle makes the place of a start that opened beside a channel its viewer had left, and
// takes it with admit.
func (tx *deviceSwitch) settle(ctx context.Context, admit func() error) error {
	if !tx.beside {
		return nil
	}
	s := tx.s
	var w leaving
	for last := false; ; {
		count := tx.streams()
		s.mu.Lock()
		if err := ctx.Err(); err != nil { // whoever gave up takes no place from anybody
			s.mu.Unlock()
			return err
		}
		tx.shareLocked(ctx)
		playing, most, n := count()
		s.mu.Unlock()
		if playing < most {
			err := admit()
			if !errors.Is(err, core.ErrStreamLimit) || errors.As(err, new(*core.ServerStreamLimitError)) {
				return err
			}
		}
		if last {
			return &core.ViewerStreamLimitError{Viewer: tx.viewer, InUse: playing, Limit: most}
		}
		last = tx.nothingComes(ctx, &w, n)
	}
}

// nothingComes makes place for n or waits a moment for it, and reports when neither helps.
// The streams are counted once more after that: what it waited for may have ended by itself.
func (tx *deviceSwitch) nothingComes(ctx context.Context, w *leaving, n need) bool {
	if tx.s.makeRoom(ctx, n) {
		w.ended()
		return false
	}
	return !w.worth(ctx, tx, n) || tx.patience.over() || !tx.patience.pause(ctx)
}

// OpenFilm opens a film of an app that doesn't say which device it is, with open. Where its
// viewer has as many streams as they may and has left one, the film opens beside it, and
// that one ends once the film is there. Any other app's films go straight to open.
func (s *Service) OpenFilm(ctx context.Context, u *core.User, caps core.ClientCaps, open func(context.Context) error) error {
	if u == nil {
		return open(ctx)
	}
	ctx, tx := s.beginDeviceSwitch(ctx, u.ID, caps, rand.Text())
	defer tx.abort()
	tx.archive = true // no recording has a place for it
	if !lookAlike(caps) {
		err := open(ctx)
		limit, own := u.StreamLimit, map[string]bool{}
		if s.o.StreamLimit != nil {
			limit = s.o.StreamLimit(u)
		}
		s.mu.Lock()
		for id, old := range s.sessions {
			own[id] = switchConflicts(old.info.UserID, old.caps, tx.userID, tx.caps)
		}
		s.mu.Unlock()
		for errors.Is(err, core.ErrStreamLimit) && !errors.As(err, new(*core.ServerStreamLimitError)) && tx.idleEnds(ctx, limit, own) {
			err = open(ctx)
		}
		return err
	}
	if err := tx.lockAdmission(ctx, u, Channel{}); err != nil {
		return err
	}
	s.mu.Unlock()
	opening := ctx
	if tx.beside {
		opening = core.WithPlaceLater(ctx)
	}
	if err := open(opening); err != nil {
		return err
	}
	return tx.settle(ctx, func() error { return nil })
}

// idleEnds waits for a film of the viewer that nobody takes anything of, and ends it. It
// reports whether the viewer's streams are to be counted again: that film ended, another
// stream has, or it has waited. own are those that this press replaces.
func (tx *deviceSwitch) idleEnds(ctx context.Context, limit int, own map[string]bool) (again bool) {
	var w leaving
	for tx.mayLeave(ctx, need{}) && ctx.Err() == nil {
		if limit > 0 && tx.playing(own) < limit { // the place is there: nothing has to end
			if tx.patience.over() {
				again, tx.lastAsk = !tx.lastAsk, true
				return again
			}
			return tx.patience.pause(ctx)
		}
		if tx.endLeftFor(ctx, need{}) {
			return true
		}
		if !w.worth(ctx, tx, need{}) || tx.patience.over() {
			break
		}
		again = tx.patience.pause(ctx)
	}
	return again
}

// playing counts what the viewer of an app that names its device watches beside own.
func (tx *deviceSwitch) playing(own map[string]bool) int {
	s := tx.s
	var films []*core.PlaySession
	if s.o.Playback != nil {
		films = s.o.Playback.Sessions()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.activeStreamCountLocked(tx.userID, tx.caps.MultiviewGroup, tx.caps.ClientID, films, own)
}

// Running reports a channel that plays, or whose viewer may still come back to it.
func (s *Service) Running(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions[id] != nil
}

// waits reports a press that is still under way. Caller holds s.mu.
func (tx *deviceSwitch) waits() bool { return !tx.over }

// startWithEncoder starts again once there is a converting place for it.
func (s *Service) startWithEncoder(ctx context.Context, start func() error) error {
	err := start()
	for errors.Is(err, transcode.ErrTooManyTranscodes) && s.makeRoom(ctx, need{encoder: true}) {
		err = start()
	}
	return err
}
