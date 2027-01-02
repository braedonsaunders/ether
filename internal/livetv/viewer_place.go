package livetv

import (
	"context"
	"sync"
	"sync/atomic"
)

// viewerPlace is one place among the streams a viewer may have at once. A recording and the
// viewer whose recording it is share one while that viewer watches the same channel: it is
// one channel and one line. Whoever of the two ends first leaves it to the other. It is
// shared once, a second television counts as usual.
type viewerPlace struct {
	id    string // of the reservation at the playback engine
	rec   *dvrRecorder
	guest atomic.Pointer[session] // the viewer it belongs to

	mu    sync.Mutex
	holds map[any]bool // the recording and the session that have it reserved
}

func ownPlace(ss *session) *viewerPlace {
	p := &viewerPlace{id: ss.info.ID, rec: ss.recorder}
	if p.rec != nil {
		p.id = "ether-recording-" + p.rec.job.ID
	} else {
		p.guest.Store(ss)
	}
	return p
}

func (ss *session) holder() any {
	if ss.recorder != nil {
		return ss.recorder
	}
	return ss
}

func (ss *session) placeOf() *viewerPlace {
	if p := ss.place.Load(); p != nil {
		return p
	}
	ss.place.CompareAndSwap(nil, ownPlace(ss))
	return ss.place.Load()
}

// reservePlace takes the place of ss with begin, which reserves it under a name. A viewer
// whose shared place has gone to another television meanwhile needs one of their own.
func (ss *session) reservePlace(begin func(id string) error) error {
	p := ss.placeOf()
	if ss.recorder == nil && p.guest.Load() != ss {
		p = ownPlace(ss)
		ss.place.Store(p)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := begin(p.id); err != nil {
		return err
	}
	if p.holds == nil {
		p.holds = map[any]bool{}
	}
	p.holds[ss.holder()] = true
	return nil
}

// endGroup gives a session's place back; that of a recording ends with the recording.
func (ss *session) endGroup(limiter channelLimiter) {
	if ss.recorder == nil {
		ss.placeOf().giveBack(ss, limiter)
	}
}

func (p *viewerPlace) giveBack(who any, limiter channelLimiter) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if delete(p.holds, who); len(p.holds) == 0 {
		limiter.EndChannel(p.id)
	}
}

// sharedPlaceLocked is the place this start can have together with a recording of its own
// viewer, or, if it is the recording's, with that viewer; nil if there is none. Caller holds
// s.mu.
func (tx *deviceSwitch) sharedPlaceLocked(ctx context.Context, c Channel) *viewerPlace {
	s := tx.s
	if tx.caps.MultiviewGroup != "" || tx.archive {
		return nil
	}
	if r := recorderOf(ctx); r != nil {
		if p := r.place.Load(); p != nil {
			return p // it has had one
		}
		for _, ss := range s.sessions {
			if ss.info.UserID != tx.userID || ss.info.Channel.ID != c.ID || ss.recorder != nil || ss.caps.MultiviewGroup != "" || ss.paused.yielded.Load() {
				continue
			}
			if p := ss.placeOf(); p.rec == nil && p.guest.Load() == ss {
				return p
			}
		}
		return nil
	}
	if s.recorder == nil {
		return nil
	}
	s.recorder.mu.Lock()
	defer s.recorder.mu.Unlock()
	for _, r := range s.recorder.active {
		p := r.place.Load()
		if p == nil || r.userID != tx.userID || r.job.Programme.ChannelID != c.ID {
			continue
		}
		guest := p.guest.Load()
		if guest == nil || s.sessions[guest.info.ID] != guest || guest.paused.yielded.Load() || tx.previous[guest.info.ID] {
			return p
		}
	}
	return nil
}

// shareLocked lets a channel that opened beside the one its viewer had left share the place of
// their recording, once that one has given it up. Caller holds s.mu.
func (tx *deviceSwitch) shareLocked(ctx context.Context) {
	if ss := tx.s.sessions[tx.id]; ss != nil && tx.limit > 0 && tx.shared == nil {
		if tx.shared = tx.sharedPlaceLocked(ctx, ss.info.Channel); tx.shared != nil {
			ss.place.Store(tx.shared)
			tx.shared.guest.Store(ss)
		}
	}
}

// insertLocked publishes the session of an admitted start. Caller holds s.mu.
func (tx *deviceSwitch) insertLocked(ss *session) {
	p := tx.shared
	if p == nil {
		p = ownPlace(ss)
	}
	ss.place.Store(p)
	if r := ss.recorder; r != nil {
		p.rec = r
		r.place.Store(p)
	} else {
		p.guest.Store(ss)
	}
	tx.s.sessions[ss.info.ID] = ss
}

// recordingPlaces are the places of a viewer's recordings that run, also of those that have
// no session just now.
func (d *dvrRuntime) recordingPlaces(userID int64) (places []*viewerPlace) {
	if d == nil {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, r := range d.active {
		if p := r.place.Load(); r.userID == userID && r.running.Load() {
			if p == nil { // it ran before Ether's restart
				p = &viewerPlace{id: "ether-recording-" + r.job.ID, rec: r}
				r.place.Store(p)
			}
			places = append(places, p)
		}
	}
	return places
}
