package livetv

import (
	"cmp"
	"context"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// viewing is a decision that a viewer may watch what a channel shows now. It
// is made for each request, and one long answer follows it (followRules).
type viewing struct {
	channel   Channel
	policy    Policy
	groups    *ownerGroupIndex // as they were for policy
	programme *Programme       // nil: the guide has none now
	limited   bool             // the programme matters
}

// mayWatch decides about a channel that isn't shared in its converted form.
// core.ErrUnauthorized and core.ErrNotFound are a no; any other error says that
// something could not be read.
func (s *Service) mayWatch(ctx context.Context, ss *session, u *core.User) (viewing, error) {
	var v viewing
	c, err := s.Channel(ctx, ss.info.Channel.ID)
	if err != nil {
		return v, err
	}
	// Who watches a channel that was merged into another one stays on it.
	c.MergedInto = ""
	v.channel = s.personalChannel(ctx, c, u)
	ps, err := s.programmes(ctx, v.channel, s.o.Now(), s.o.Now().Add(time.Second))
	if err != nil {
		return v, err
	}
	if len(ps) > 0 {
		v.programme = &ps[0]
	}
	if ctx, v.policy, err = s.withPolicy(ctx, u); err != nil {
		return v, err
	}
	v.groups, _ = ctx.Value(ownerGroupIndexContextKey{}).(*ownerGroupIndex)
	v.limited = v.policy.needsProgramme(u) || len(v.channel.PINLockedTitles) > 0
	if u != nil && u.ID == ss.info.UserID && ss.ctx != nil && !ss.isClosed() {
		ctx = context.WithValue(ctx, playingChannelKey{}, c.ID)
	}
	if !s.allowed(context.WithValue(ctx, channelPINKey{}, ss.channelPIN), u, v.channel, v.programme) {
		return v, core.ErrUnauthorized
	}
	return v, nil
}

const (
	runningRulesEvery = time.Minute      // how often a long answer is asked about
	runningRulesWait  = 10 * time.Second // for one question
	runningGuideAhead = 3 * time.Hour    // of the guide is kept
	runningGuideGap   = 5 * time.Minute  // without a programme, the last yes counts
)

// runningRules follows the rules for one long answer. It is asked about once a
// minute, and what the guide in memory has next is judged when it begins.
type runningRules struct {
	s     *Service
	ss    *session
	u     *core.User
	view  viewing
	last  *Programme  // the last one that was allowed
	guide []Programme // where the programme matters
	until time.Time   // the guide is known until then
	asked time.Time
	ping  func(context.Context) error
}

// look decides whether the answer goes on. Only a real no ends a picture, and,
// where the programme matters, something that nobody can judge: the database is
// out of reach, and the guide and the rules in memory don't tell.
func (r *runningRules) look(ctx context.Context) bool {
	now := r.s.o.Now()
	known, sure := now.Before(r.until), true
	if r.view.limited && known {
		allowed := false
		if allowed, sure = r.allowsNow(ctx, now); sure && !allowed {
			return false // without waiting for the database
		}
	}
	if known && sure && now.Before(r.asked.Add(runningRulesEvery)) {
		return true
	}
	r.asked = now
	err := r.ask(ctx, now)
	if errors.Is(err, core.ErrUnauthorized) || errors.Is(err, core.ErrNotFound) {
		// A read that failed can look like a no: it counts when the database is
		// there and says so again.
		if !r.away(ctx) {
			again := r.s.newTimer(time.Second)
			defer again.Stop()
			select {
			case <-again.C:
			case <-ctx.Done():
				return true
			}
			err = r.ask(ctx, now)
			return !errors.Is(err, core.ErrUnauthorized) && !errors.Is(err, core.ErrNotFound)
		}
	}
	return err == nil || !r.view.limited || known && sure || r.lastCounts(now) || !r.away(ctx)
}

// lastCounts reports that the last programme that was allowed is on, or ended a
// short while ago and no other is known.
func (r *runningRules) lastCounts(now time.Time) bool {
	p := programmeOn(r.guide, now)
	return r.last != nil && (p == nil || p.Start.Equal(r.last.Start)) && now.Before(r.last.End.Add(runningGuideGap))
}

// ask asks what a request for a piece is asked, about the viewer as of now, and
// reads the guide anew.
func (r *runningRules) ask(ctx context.Context, now time.Time) error {
	ctx, cancel := r.inTime(ctx)
	defer cancel()
	u := r.u
	if r.s.o.CurrentPlay != nil {
		current, err := r.s.o.CurrentPlay(ctx, u, r.ss.caps.Remote, now)
		if errors.Is(err, core.PlaybackPolicyUnavailable) {
			return core.ErrPolicyUnconfirmed
		}
		if err != nil {
			return cmp.Or(ctx.Err(), err)
		}
		u = current
	}
	view, err := r.s.mayWatch(ctx, r.ss, u)
	if ctx.Err() != nil {
		return ctx.Err() // a read that was cut off can look like a no
	}
	if err != nil && !(view.programme == nil && errors.Is(err, core.ErrUnauthorized) && r.inGap(now)) {
		return err
	}
	r.u, r.view = u, view
	if view.programme != nil {
		r.last = view.programme
	}
	if view.limited {
		guide, err := r.s.programmes(ctx, view.channel, now, now.Add(runningGuideAhead))
		if err != nil {
			return err
		}
		r.guide, r.until = guide, now.Add(runningGuideAhead)
	}
	return nil
}

// inTime is a context for one question.
func (r *runningRules) inTime(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	wait := r.s.newTimer(runningRulesWait)
	go func() {
		defer wait.Stop()
		select {
		case <-wait.C:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

// away reports a database that doesn't answer.
func (r *runningRules) away(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return store.IsUnavailable(r.ping(ctx))
}

// inGap is for a time without a programme: it reports that the one before was
// allowed and ended, or left the guide, a short while ago.
func (r *runningRules) inGap(now time.Time) bool {
	if r.last == nil {
		return false
	}
	if now.Before(r.last.End) {
		last := *r.last
		last.End = now
		r.last = &last
	}
	return now.Before(r.last.End.Add(runningGuideGap))
}

// allowsNow judges what the guide in memory has on, by the rules last read. It
// isn't sure when a rating comes from settings that could not be read.
func (r *runningRules) allowsNow(ctx context.Context, now time.Time) (allowed, sure bool) {
	p := programmeOn(r.guide, now)
	if p == nil && r.inGap(now) || p != nil && r.last != nil && p.Start.Equal(r.last.Start) {
		return true, true
	}
	ctx = context.WithValue(contextWithOwnerGroupIndex(ctx, r.view.groups), channelPINKey{}, r.ss.channelPIN)
	if r.view.policy.limitsRating(r.u) {
		ctx, cancel := r.inTime(ctx)
		defer cancel()
		if !r.s.ratingKnown(ctx, r.view.channel, p) {
			return false, false
		}
	}
	if !r.s.allowedCurrentProgramme(context.WithValue(ctx, playingChannelKey{}, r.view.channel.ID), r.u, r.view.channel, p, r.view.policy, nil, false) {
		return false, true
	}
	if p != nil {
		r.last = p
	}
	return true, true
}

// ratingKnown reports that a programme's rating stands on it or on its channel,
// or that the settings it comes from otherwise could be read.
func (s *Service) ratingKnown(ctx context.Context, c Channel, p *Programme) bool {
	if c.Rating != "" || p != nil && (p.Item.Rating != "" || p.Item.EnforcementRating != "") {
		return true
	}
	if _, err := s.sourceEntry(ctx, c.SourceID); err != nil {
		return false
	}
	_, err := s.inheritedGroupRating(ctx, c)
	return err == nil
}

// next is when to look again.
func (r *runningRules) next(now time.Time) time.Time {
	at := r.asked.Add(runningRulesEvery)
	if !r.view.limited {
		return at
	}
	soonest := func(t time.Time) {
		if t.After(now) && t.Before(at) {
			at = t
		}
	}
	for _, p := range r.guide {
		soonest(p.Start)
		soonest(p.End)
	}
	if r.last != nil {
		soonest(r.last.End.Add(runningGuideGap))
	}
	soonest(r.until)
	return at
}

// programmeOn is what a guide in order of start has on at that time.
func programmeOn(guide []Programme, at time.Time) *Programme {
	for i := len(guide) - 1; i >= 0; i-- {
		if !guide[i].Start.After(at) && guide[i].End.After(at) {
			return &guide[i]
		}
	}
	return nil
}

// followRules gives one long answer a context that ends, with the viewer's
// session, when the viewer may no longer watch what is on. linked is that the
// link behind it is asked after the viewer, the login and the channel each
// minute anyway (sessions.heartbeatBinding): only programmes matter then.
func (s *Service) followRules(viewer context.Context, ss *session, u *core.User, linked bool) (context.Context, context.CancelFunc) {
	allowed, end := context.WithCancel(viewer)
	ss.mu.Lock()
	view := ss.viewing
	ss.mu.Unlock()
	if view.channel.Kind != "iptv" || linked && !view.limited {
		return allowed, end // the server's own channels are judged piece by piece
	}
	go func() {
		// The request's own context keeps what was read at its start.
		ctx, cancel := context.WithCancel(core.WithLiveApp(s.serviceContext(), core.LiveApp(viewer)))
		defer cancel()
		defer context.AfterFunc(allowed, cancel)()
		r := &runningRules{s: s, ss: ss, u: u, view: view, last: view.programme, asked: s.o.Now(), ping: s.o.DB.PingContext}
		if view.limited {
			r.asked = time.Time{} // it needs the guide
		}
		for {
			if at, now := r.next(s.o.Now()), s.o.Now(); at.After(now) {
				timer := s.newTimer(at.Sub(now))
				select {
				case <-ctx.Done():
				case <-timer.C:
				}
				timer.Stop()
			}
			goes := ctx.Err() != nil || r.look(ctx)
			if ctx.Err() != nil {
				return // whoever has left was not refused
			}
			if goes {
				continue
			}
			s.sessionLog(ss).Info("live session ended", "reason", "the viewer may not watch what is on")
			end()
			if s.stop(ss.info.ID, u, true, false) == nil && s.o.SessionExpired != nil {
				s.o.SessionExpired(ss.info.ID)
			}
			return
		}
	}()
	return allowed, end
}
