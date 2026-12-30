package livetv

import (
	"context"
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/mediacheck"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// Immutable local facts captured by the planner, never a request-side catalogue
// lookup. The pointer is the policy identity carried through the encoder.
type broadcastPolicyTag struct {
	programme Programme
	title     *core.Title
	catalog   bool
}

func (s *Service) programmePolicy(ctx context.Context, p Programme) *broadcastPolicyTag {
	tag, _ := s.askProgrammePolicy(ctx, p)
	return tag
}

// tagProgrammes gives every programme without one its policy. It fails only if the
// database gave no answer: a title that is unknown for that reason is no title that is
// not there, which nobody may see.
func (s *Service) tagProgrammes(ctx context.Context, ps []Programme) error {
	for i := range ps {
		if ps[i].policyTag != nil {
			continue
		}
		tag, err := s.askProgrammePolicy(ctx, ps[i])
		if err != nil {
			return err
		}
		ps[i].policyTag = tag
	}
	return nil
}

func (s *Service) askProgrammePolicy(ctx context.Context, p Programme) (*broadcastPolicyTag, error) {
	tag := &broadcastPolicyTag{programme: p, catalog: s.o.Catalog != nil}
	tag.programme.policyTag = nil
	if p.Item.Key != 0 && s.o.Catalog != nil {
		title, err := s.o.Catalog.Get(ctx, p.Item.Key)
		if store.IsTemporary(err) {
			// Get also asks the metadata provider. Whether the database is silent, only
			// a read of what is stored can say.
			if stored, ok := s.o.Catalog.(interface {
				CachedGet(context.Context, core.RatingKey) (*core.Title, error)
			}); ok {
				title, err = stored.CachedGet(ctx, p.Item.Key)
			}
		}
		if err == nil && title != nil {
			copy := *title
			tag.title = &copy
		} else if err != nil && (store.IsTemporary(err) || s.o.Database != nil && s.o.Database.Down()) {
			return tag, err
		}
	}
	return tag, nil
}

type broadcastViewerPolicy struct {
	read      uint64
	epoch     int64
	revision  uint64
	raw       string
	user      core.User
	channel   Channel
	policy    Policy
	decisions map[*broadcastPolicyTag]bool
}
type broadcastPolicyContextKey struct{}

// rulesQuestion is what a piece of a converted channel asks; the text is the session.
type rulesQuestion string

type broadcastPolicyRequest struct {
	session *session
	policy  broadcastViewerPolicy
}

// One indexed statement observes policy writes from every node and channel
// edits. Parsing and decisions are reused for the life of the viewer session.
func (s *Service) broadcastPolicyContext(ctx context.Context, ss *session, u *core.User) (context.Context, error) {
	return s.readBroadcastPolicy(ctx, ss, u, false)
}

// A tune, or the next segment of a viewer, can arrive after a lineup edit commits
// but before anything has read the new lineup. Read the one channel with its
// policy in the same database snapshot so neither fails on that gap nor uses
// stale rules.
//
// While the database can't be reached, a viewer who has been watching is judged
// by the rules last read, and only that long: a start has none and is refused.
func (s *Service) readBroadcastPolicy(ctx context.Context, ss *session, u *core.User, opening bool) (context.Context, error) {
	if cached, ok := ctx.Value(broadcastPolicyContextKey{}).(broadcastPolicyRequest); ok && cached.session == ss {
		return ctx, nil
	}
	ss.mu.Lock()
	watching := ss.broadcastPolicy.decisions != nil && ss.broadcastPolicy.user.ID == u.ID
	ss.mu.Unlock()
	if !watching {
		return s.loadBroadcastPolicy(ctx, ctx, ss, u, opening)
	}
	if mediacheck.Marked(ctx) {
		rules, err := mediacheck.Ask(ctx, rulesQuestion(ss.info.ID), func(ctx context.Context) (broadcastViewerPolicy, error) {
			next, err := s.loadBroadcastPolicy(ctx, ctx, ss, u, opening)
			if err != nil {
				return broadcastViewerPolicy{}, err
			}
			return next.Value(broadcastPolicyContextKey{}).(broadcastPolicyRequest).policy, nil
		})
		switch {
		case ctx.Err() != nil || err != nil && !store.IsTemporary(err):
			return ctx, err
		case err != nil || mediacheck.Silent(ctx):
			return s.lastBroadcastPolicy(ctx, ss, u), nil
		}
		_, groups := s.getOwnerGroupCacheState()
		return broadcastPolicyFor(contextWithOwnerGroupIndex(ctx, groups), ss, u, rules), nil
	}
	asked, cancel := s.whileReachable(ctx)
	next, err := s.loadBroadcastPolicy(ctx, asked, ss, u, opening)
	givenUp := asked.Err() != nil
	cancel()
	if err == nil || ctx.Err() != nil || !givenUp && !store.IsUnavailable(err) {
		return next, err
	}
	return s.lastBroadcastPolicy(ctx, ss, u), nil
}

// whileReachable is ctx until the database is known to be away: a read that
// hangs on the network then ends, and one that is only slow gets its time.
func (s *Service) whileReachable(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	switch {
	case s.o.Database == nil:
	case s.o.Database.Down():
		cancel()
	default:
		go func() {
			look := time.NewTicker(250 * time.Millisecond)
			defer look.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-look.C:
					if s.o.Database.Down() {
						cancel()
					}
				}
			}
		}()
	}
	return ctx, cancel
}

// lastBroadcastPolicy is the viewer's rules as they were last read. Decisions
// made with them are not kept: what they look up may be out of reach as well.
func (s *Service) lastBroadcastPolicy(ctx context.Context, ss *session, u *core.User) context.Context {
	ss.mu.Lock()
	last := ss.broadcastPolicy
	if reflect.DeepEqual(last.user, *u) {
		last.decisions = maps.Clone(last.decisions)
	} else {
		last.user, last.decisions = *u, map[*broadcastPolicyTag]bool{}
	}
	ss.mu.Unlock()
	_, groups := s.getOwnerGroupCacheState()
	return broadcastPolicyFor(contextWithOwnerGroupIndex(ctx, groups), ss, u, last)
}

func broadcastPolicyFor(ctx context.Context, ss *session, u *core.User, policy broadcastViewerPolicy) context.Context {
	ctx = context.WithValue(ctx, loadedPolicyKey{}, loadedPolicy{id: u.ID, user: u, pol: policy.policy})
	return context.WithValue(ctx, broadcastPolicyContextKey{}, broadcastPolicyRequest{session: ss, policy: policy})
}

// loadBroadcastPolicy reads the rules from the database under asked. The context
// it returns belongs to ctx.
func (s *Service) loadBroadcastPolicy(ctx, asked context.Context, ss *session, u *core.User, opening bool) (context.Context, error) {
	ss.mu.Lock()
	ss.broadcastPolicyRead++
	read := ss.broadcastPolicyRead
	channelID := ss.info.Channel.ID
	ss.mu.Unlock()
	prevGroupRev, prevGroupIdx := s.getOwnerGroupCacheState()
	var epoch int64
	var raw, rawGroups string
	var rawChannel []byte
	const policyColumns = `SELECT generation,COALESCE((SELECT data FROM livetv_policies WHERE user_id=?),'{}'),CASE WHEN generation=? THEN '' ELSE COALESCE((SELECT data FROM livetv_owner_groups WHERE id=1),'[]') END`
	const epochRow = ` FROM livetv_channel_epoch WHERE id=1`
	var err error
	if opening {
		err = s.o.DB.QueryRowContext(asked, policyColumns+`,(SELECT data FROM livetv_channels WHERE id=?)`+epochRow,
			u.ID, prevGroupRev, channelID).Scan(&epoch, &raw, &rawGroups, &rawChannel)
	} else {
		err = s.o.DB.QueryRowContext(asked, policyColumns+epochRow, u.ID, prevGroupRev).Scan(&epoch, &raw, &rawGroups)
	}
	if err != nil {
		return ctx, err
	}
	groupIdx := prevGroupIdx
	if groupIdx == nil || epoch != prevGroupRev {
		decoded, err := s.loadOwnerGroupIndex(asked, epoch, rawGroups)
		if err != nil {
			return ctx, err
		}
		groupIdx = decoded
		s.setOwnerGroupCacheState(epoch, groupIdx)
	}
	s.virtualGuide.mu.RLock()
	revision := s.virtualGuide.revision
	s.virtualGuide.mu.RUnlock()
	var genres Policy
	s.loadViewerGenres(u, &genres)
	stale := func(cache broadcastViewerPolicy) bool {
		return cache.decisions == nil || !slices.Equal(cache.policy.blockedGenres, genres.blockedGenres) || cache.epoch != epoch || cache.revision != revision || cache.raw != raw || !reflect.DeepEqual(cache.user, *u)
	}
	ss.mu.Lock()
	missing := stale(ss.broadcastPolicy) && s.chanSnap.atGeneration(epoch) == nil
	ss.mu.Unlock()
	if missing && !opening {
		return s.loadBroadcastPolicy(ctx, asked, ss, u, true)
	}
	ss.mu.Lock()
	defer ss.mu.Unlock()
	cache := ss.broadcastPolicy
	if stale(cache) {
		var c Channel
		s.chanSnap.mu.Lock()
		current := s.chanSnap.generation == epoch
		at, exists := s.chanSnap.byID[channelID]
		if current && exists {
			c = s.chanSnap.list[at]
		}
		s.chanSnap.mu.Unlock()
		if !current {
			s.wakeVirtualGuide()
			if !opening {
				return ctx, core.ErrNotAvailable // changed again just now
			}
			if len(rawChannel) == 0 {
				return ctx, core.ErrNotFound
			}
			if err := json.Unmarshal(rawChannel, &c); err != nil {
				return ctx, err
			}
		} else if !exists {
			return ctx, core.ErrNotFound
		}
		// Who watches a channel that was merged into another one stays on it.
		c.MergedInto = ""

		var pol Policy
		if err = json.Unmarshal([]byte(raw), &pol); err != nil {
			return ctx, err
		}
		pol.indexChannels()
		pol.blockedGenres = genres.blockedGenres
		cache = broadcastViewerPolicy{epoch: epoch, revision: revision, raw: raw, user: *u, channel: c, policy: pol, decisions: map[*broadcastPolicyTag]bool{}}
	}
	// An earlier lookup that finishes late can serve its own snapshot but
	// must not replace the policy or user already published by a later read.
	if read >= ss.broadcastPolicy.read {
		cache.read = read
		ss.broadcastPolicy = cache
		ss.user = *u
	}
	return broadcastPolicyFor(contextWithOwnerGroupIndex(ctx, groupIdx), ss, u, cache), nil
}
func (s *Service) broadcastTagsAllowed(ctx context.Context, ss *session, tags []any) bool {
	ss.mu.Lock()
	user := ss.user
	ss.mu.Unlock()
	ctx, err := s.broadcastPolicyContext(ctx, ss, &user)
	if err != nil {
		return false
	}
	cache := ctx.Value(broadcastPolicyContextKey{}).(broadcastPolicyRequest).policy
	ctx, cancel := s.whileReachable(ctx)
	defer cancel()
	user = cache.user
	c := cache.channel
	if c.Tidy != nil && c.Tidy.Heading && ss.ctx != nil && !ss.isClosed() {
		ctx = context.WithValue(ctx, playingChannelKey{}, c.ID)
	}
	ctx = context.WithValue(ctx, channelPINKey{}, ss.channelPIN)
	if !channelPINAllows(ctx, c, nil) || s.sourcePaused(ctx, c) {
		return false
	}
	if !c.Enabled || (!user.IsOwner && !cache.policy.Permits(c.ID, c.Private)) || (c.Personal != nil && (s.o.Picker == nil || (cache.policy.Personal != nil && cache.policy.Personal.Enabled != nil && !*cache.policy.Personal.Enabled))) {
		return false
	}
	for _, identity := range tags {
		tag, ok := identity.(*broadcastPolicyTag)
		if !ok {
			return false
		}
		if tag == nil {
			if !s.allowedWithLookup(ctx, &user, c, nil, nil, false) {
				return false
			}
			continue
		} // channel-only screen
		ss.mu.Lock()
		allowed, found := cache.decisions[tag]
		ss.mu.Unlock()
		if !found {
			var lookup func(context.Context, core.RatingKey) (*core.Title, error)
			if tag.catalog {
				lookup = func(context.Context, core.RatingKey) (*core.Title, error) { return tag.title, nil }
			}
			allowed = s.allowedWithLookup(ctx, &user, cache.channel, &tag.programme, lookup, false)
			ss.mu.Lock()
			if len(cache.decisions) >= 2048 {
				clear(cache.decisions)
			}
			if ctx.Err() == nil { // otherwise something may not have been read
				cache.decisions[tag] = allowed
			}
			ss.mu.Unlock()
		}
		if !allowed {
			return false
		}
	}
	return true
}
func (s *Service) broadcastSegmentAllowed(ctx context.Context, ss *session, seg transcode.Segment) bool {
	// Untagged virtual media must never bypass programme restrictions.
	if len(seg.PolicyTags) == 0 {
		return false
	}
	return s.broadcastTagsAllowed(ctx, ss, seg.PolicyTags)
}

// Audience admission is independent of the programme's rating. Checking a
// channel's empty rating first would incorrectly hide a permitted programme.
func (s *Service) audienceAllowed(ctx context.Context, u *core.User, c Channel) bool {
	if u == nil || !c.Enabled || c.MergedInto != "" || !channelPINAllows(ctx, c, nil) || !s.publishedTo(ctx, c) || s.sourcePaused(ctx, c) {
		return false
	}
	_, pol, err := s.withPolicy(ctx, u)
	if err != nil {
		return false
	}
	if c.Personal != nil && (s.o.Picker == nil || (pol.Personal != nil && pol.Personal.Enabled != nil && !*pol.Personal.Enabled)) {
		return false
	}
	if !u.IsOwner && !pol.Permits(c.ID, c.Private) {
		return false
	}
	first, under := s.shownUnder(ctx, c)
	if !under || !s.eventListed(ctx, first) || !s.audienceAllowed(ctx, u, first) {
		return true
	}
	// Left out only where the first one surely is in this viewer's list: an app
	// may hide it, and a limit on programmes is decided for each channel apart.
	_, pol, listed := s.channelPolicy(ctx, u, first)
	return !listed || pol.needsProgramme(u) || len(first.PINLockedTitles) > 0
}
