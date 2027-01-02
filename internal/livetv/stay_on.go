package livetv

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// channelsSaved follows a change of stored channels that somebody may be watching.
// Whoever watches or has paused stays on: only a channel that is gone, off the air, of
// another kind or with another provider now ends, and so it does when its provider's login
// changed (loginReplaced). A new address is for the next opening of the input, where it is read again
// (withStoredInputs). One that the owner gave replaces the running input at once.
// An own channel takes its new look and rules along to its next programme.
func (s *Service) channelsSaved(ids []string, byOwner bool) {
	running := s.runningKinds()
	for _, id := range ids {
		kind, ok := running[id]
		if !ok {
			continue
		}
		c, err := s.storedChannelSoon(s.serviceContext(), id)
		switch {
		case errors.Is(err, core.ErrNotFound), err == nil && (!c.Enabled || c.Kind != kind || slices.ContainsFunc(s.playsOf(id), func(was Channel) bool { return providerChanged(was, c) })):
			s.invalidate(id, "")
		case err != nil: // no answer says nothing against those who watch
		default:
			if kind == "virtual" {
				s.broadcasts.follow(c)
			} else if byOwner {
				s.moveInputs(c)
			}
			s.endRefused(id)
		}
	}
}

// loginReplaced ends every play of a channel that takes an input from the provider entry
// source, whose login is another one now. Address, login and account belong together, and
// a play that goes on would bring the old ones next to the new.
func (s *Service) loginReplaced(source string) {
	uses := func(c Channel) bool {
		return c.SourceID == source || slices.ContainsFunc(c.StreamSources, func(src StreamSource) bool { return src.AuthSourceID == source })
	}
	for id := range s.runningKinds() {
		c, err := s.storedChannelSoon(s.serviceContext(), id)
		if err == nil && uses(c) || slices.ContainsFunc(s.playsOf(id), uses) {
			s.invalidate(id, "")
		}
	}
}

// playsOf is the channel as each of its plays opened it.
func (s *Service) playsOf(id string) []Channel {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Channel
	for _, ss := range s.sessions {
		if ss.info.Channel.ID == id && !ss.ephemeral {
			out = append(out, ss.info.Channel)
		}
	}
	return out
}

// providerChanged reports whether the channel, or an input that it still has, belongs to
// another provider entry now.
func providerChanged(was, now Channel) bool {
	if was.SourceID != now.SourceID {
		return true
	}
	return slices.ContainsFunc(now.StreamSources, func(src StreamSource) bool {
		i := slices.IndexFunc(was.StreamSources, func(old StreamSource) bool { return old.ID == src.ID })
		return i >= 0 && providerSourceID(was, was.StreamSources[i]) != providerSourceID(now, src)
	})
}

// runningKinds is the kind of every channel with a viewer or a running output.
func (s *Service) runningKinds() map[string]string {
	out := map[string]string{}
	r := &s.broadcasts
	r.mu.Lock()
	for key, b := range r.outputs {
		if out[key.channelID] = "virtual"; b.providerBacked {
			out[key.channelID] = "iptv"
		}
	}
	r.mu.Unlock()
	s.mu.Lock()
	for _, ss := range s.sessions {
		out[ss.info.Channel.ID] = ss.info.Channel.Kind
	}
	s.mu.Unlock()
	return out
}

// endRefused ends who may no longer watch a saved channel. Where that hangs on the app,
// it is told with its next request.
func (s *Service) endRefused(id string) {
	s.mu.Lock()
	var watching []*session
	for _, ss := range s.sessions {
		if ss.info.Channel.ID == id {
			watching = append(watching, ss)
		}
	}
	s.mu.Unlock()
	refused := func(ss *session, u *core.User) bool {
		ctx, cancel := context.WithTimeout(s.serviceContext(), 2*time.Second)
		defer cancel()
		_, err := s.mayGoOn(ctx, ss, u)
		// A read that failed can look like a no.
		return (errors.Is(err, core.ErrUnauthorized) || errors.Is(err, core.ErrNotFound)) && ctx.Err() == nil && s.o.DB.PingContext(ctx) == nil
	}
	for _, ss := range watching {
		ss.mu.Lock()
		u, ready := ss.user, ss.ready && !ss.closed && !ss.ephemeral
		ss.mu.Unlock()
		if !ready || !refused(ss, &u) || !refused(ss, &u) {
			continue
		}
		s.sessionLog(ss).Info("live session ended", "reason", "the viewer may not watch the channel as it was saved")
		if s.stop(ss.info.ID, &u, true, false) == nil && s.o.SessionExpired != nil {
			s.o.SessionExpired(ss.info.ID)
		}
	}
}

func (r *broadcastRegistry) follow(c Channel) {
	r.mu.Lock()
	var planners []*scheduleBroadcastPlanner
	for key, b := range r.outputs {
		if p, ok := b.planner.(*scheduleBroadcastPlanner); ok && key.channelID == c.ID {
			planners = append(planners, p)
		}
	}
	r.mu.Unlock()
	for _, p := range planners {
		p.follow(c)
	}
}

// heldAiring is the rest of the title that was on when its channel was saved, with its
// breaks. It runs to its end, whatever the new schedule has at that time.
type heldAiring struct {
	channel Channel
	parts   []Programme
}

func (h *heldAiring) end() time.Time { return h.parts[len(h.parts)-1].End }

// holdAiring reads the title that is on from the guide as it was before the save.
func (p *scheduleBroadcastPlanner) holdAiring(now time.Time) *heldAiring {
	guide := &p.s.virtualGuide
	guide.mu.RLock()
	entry := guide.entries[p.channel.ID]
	guide.mu.RUnlock()
	if entry == nil {
		return nil
	}
	parts := entry.playback.slice(p.channel.ID, now, now.Add(8*time.Hour))
	if len(parts) == 0 || parts[0].Item.Key == 0 || parts[0].Start.After(now) {
		return nil
	}
	last := 0
	for i := 1; i < len(parts); i++ {
		if parts[i].Item.Key == 0 {
			continue
		}
		if parts[i].Item.Key != parts[0].Item.Key || parts[i].sourceOffset <= parts[last].sourceOffset {
			break
		}
		last = i
	}
	return &heldAiring{channel: entry.playbackChannel, parts: slices.Clone(parts[:last+1])}
}

// afterHeld is the schedule ps, begun with what is left of the title that is held.
func (p *scheduleBroadcastPlanner) afterHeld(ctx context.Context, ps []Programme, now, until time.Time) []Programme {
	p.mu.Lock()
	held := p.held
	if held != nil && !now.Before(held.end()) {
		held, p.held = nil, nil
	}
	p.mu.Unlock()
	if held == nil {
		return ps
	}
	var left []Programme
	for _, part := range held.parts {
		if part.End.After(now) && part.Start.Before(until) {
			left = append(left, part)
		}
	}
	left = p.s.prepareBroadcastSchedule(ctx, held.channel, now, left, true)
	for _, next := range ps {
		if next.End.After(held.end()) {
			left = append(left, next)
		}
	}
	return left
}

// moveInputs asks each running input of the channel that is no longer stored as it was
// opened to be opened again.
func (s *Service) moveInputs(c Channel) {
	r := &s.inputRelay
	r.mu.Lock()
	grants := maps.Clone(r.bySess)
	r.mu.Unlock()
	for ss, g := range grants {
		ss.mu.Lock()
		moved := ss.info.Channel.ID == c.ID && !ss.ephemeral && inputMoved(c, ss.inputSource)
		ss.mu.Unlock()
		if moved {
			g.moved.Store(true)
		}
	}
	s.direct.mu.Lock()
	defer s.direct.mu.Unlock()
	for _, sh := range s.direct.channels {
		if sh.p != nil && sh.p.c.ID == c.ID && !sh.p.ephemeral {
			sh.p.look.Store(true)
		}
	}
}

func inputMoved(c Channel, src StreamSource) bool {
	now, ok := storedInput(c, src.ID)
	if !ok || now.URL != cmp.Or(src.streamOpenURL, src.URL) {
		return true
	}
	// An add-on's answer replaces the headers of its input.
	return src.streamOpenURL == "" && !maps.Equal(now.Headers, src.Headers)
}

func storedInput(c Channel, id string) (StreamSource, bool) {
	for _, src := range c.StreamSources {
		if src.ID == id && src.Enabled {
			return src, true
		}
	}
	return StreamSource{}, false
}

// withStoredInputs is c with the inputs that are stored for it now. A source can give
// them new addresses at every refresh, on any server, while somebody watches. Whoever
// opens an input once more takes it from here. Without an answer c stays as it is, and so
// it does when the channel is with another provider now: channelsSaved ends such a play,
// but only on the server that saved it, and the others must not mix the two.
func (s *Service) withStoredInputs(ctx context.Context, c Channel) Channel {
	if c.ID == "" || c.Kind != "iptv" || c.tuneInputs {
		return c
	}
	now, err := s.storedChannelSoon(ctx, c.ID)
	if err != nil || now.Kind != "iptv" || now.SourceID != c.SourceID || normalizeStreamSources(&now) != nil {
		return c
	}
	c.StreamSources, c.StreamURL, c.OwnerStreamSources = now.StreamSources, now.StreamURL, now.OwnerStreamSources
	return c
}

func (s *Service) storedChannelSoon(ctx context.Context, id string) (Channel, error) {
	if s.o.DB == nil {
		return Channel{}, core.ErrNotAvailable
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	return s.Channel(ctx, id)
}

// runningInput is src with the address at which the same channel already runs. After a
// refresh the stored one can differ, and opening it, too, would take another place at
// the provider for the same picture. One on another account is not the same: another
// server can have moved the channel (see withStoredInputs).
func (s *Service) runningInput(c Channel, src StreamSource) StreamSource {
	account := providerSourceID(c, src)
	r := &s.inputRelay
	r.mu.Lock()
	grants := maps.Clone(r.bySess)
	r.mu.Unlock()
	for ss, g := range grants {
		if g.ctx.Err() != nil || g.finite || g.needsStreamRenewal(s.clockNow()) {
			continue
		}
		ss.mu.Lock()
		at := ss.inputSource
		same := ss.info.Channel.ID == c.ID && !ss.ephemeral && !ss.closed && providerSourceID(ss.info.Channel, at) == account
		ss.mu.Unlock()
		// One that stands still, that nobody reads for a moment or that is opened once
		// more has its place at the provider, too.
		if h, ok := s.inputHealth(ss); same && at.runs(src) && (!ok || !h.Failed && (h.Connected || h.LiveSocket || h.Kind == "ts" && h.Reconnects == 0)) {
			src.URL, src.Headers = at.URL, at.Headers
			return src
		}
	}
	s.direct.mu.Lock()
	shared := slices.Collect(maps.Values(s.direct.channels))
	s.direct.mu.Unlock()
	for _, sh := range shared {
		if sh.p == nil || sh.p.c.ID != c.ID || sh.p.ephemeral || sh.p.look.Load() || sh.ctx.Err() != nil {
			continue
		}
		if at := sh.p.opened.Load(); at != nil && at.runs(src) && providerSourceID(sh.p.c, *at) == account && sh.tl.started() && !sh.tl.onSlate() {
			src.URL, src.Headers = at.URL, at.Headers
			return src
		}
	}
	return src
}

// runs reports the input src, opened at an address of its own. One that an add-on opens
// gets its address from the add-on each time.
func (at StreamSource) runs(src StreamSource) bool {
	return at.ID == src.ID && at.URL != "" && at.streamOpenURL == ""
}
