package cachefill

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// followState keeps the shelf up to date with the household's shows between
// full passes. Its maps are guarded by Manager.mu.
type followState struct {
	// following holds the shows on some household viewer's Continue Watching.
	following map[core.RatingKey]bool
	// playable and watched queue what happened since the last check; noted
	// signals them.
	playable         map[core.RatingKey]time.Time
	playableOverflow bool
	watched          map[viewing]time.Time
	noted            chan struct{}
	// owed holds what the next pass has to serve: an episode to fetch, or a
	// show whose next episodes to plan. A shared shelf keeps it in the
	// database instead, for whichever node gets the turn.
	owed map[core.RatingKey]time.Time
}

type viewing struct {
	viewer int64
	key    core.RatingKey
}

// maxNoted bounds the events queued between checks. After a larger burst of
// new episodes (an upgrade reopening every gate) each followed show is planned.
const maxNoted = 1 << 16

// followsHousehold reports whether the shelf keeps up with the household's
// shows. Pinned titles alone don't need that.
func followsHousehold(c config.Cache) bool {
	return !c.DisableSpeculation && c.Mode != "off" && c.PreloadEnabled && c.PreloadBudgetBytes > 0
}

func (m *Manager) follows(show core.RatingKey) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.following[show]
}

// learnFollowing fills in the followed shows of a shelf from before they were
// recorded. It plans and fetches nothing, and reports whether it did so.
func (m *Manager) learnFollowing(ctx context.Context, cfg config.Cache) (bool, error) {
	m.mu.Lock()
	known := m.following != nil
	m.mu.Unlock()
	if known || !followsHousehold(cfg) {
		return false, nil
	}
	s, err := m.learn(ctx, cfg)
	if err != nil {
		return false, err
	}
	m.mu.Lock()
	m.following = s.onDeck
	m.mu.Unlock()
	return true, nil
}

func (m *Manager) signalNoted() {
	select {
	case m.noted <- struct{}{}:
	default:
	}
}

// NotePlayable queues episodes the availability gate just made playable. It
// never blocks: the manager looks at the queue between passes, so a running
// fill is left alone.
func (m *Manager) NotePlayable(keys []core.RatingKey) {
	if m == nil || len(keys) == 0 || !followsHousehold(m.deps.Config()) {
		return
	}
	now := m.deps.Now()
	m.mu.Lock()
	for _, k := range keys {
		if k.Kind() != core.KindEpisode {
			continue
		}
		if len(m.playable) >= maxNoted {
			m.playableOverflow = true
			break
		}
		if m.playable == nil {
			m.playable = map[core.RatingKey]time.Time{}
		}
		m.playable[k] = now
	}
	m.mu.Unlock()
	m.signalNoted()
}

// NoteWatched queues an episode a viewer stopped or finished, so a show they
// have just started is followed. It never blocks.
func (m *Manager) NoteWatched(viewer int64, key core.RatingKey) {
	if m == nil || key.Kind() != core.KindEpisode || !followsHousehold(m.deps.Config()) {
		return
	}
	now := m.deps.Now()
	m.mu.Lock()
	// Another node may have changed what a shared shelf follows.
	known := m.deps.Shared == nil && !key.Allocated() && m.following[rootKey(key)]
	if len(m.watched) < maxNoted && !known {
		if m.watched == nil {
			m.watched = map[viewing]time.Time{}
		}
		m.watched[viewing{viewer, key}] = now
	}
	m.mu.Unlock()
	m.signalNoted()
}

// followedShows returns the shows whose new episodes the shelf fetches.
// Another node may have run the last pass of a shared shelf.
func (m *Manager) followedShows(ctx context.Context) (map[core.RatingKey]bool, error) {
	if m.deps.Shared == nil {
		m.mu.Lock()
		defer m.mu.Unlock()
		return maps.Clone(m.following), nil
	}
	b, _, err := m.deps.Shared.load(ctx)
	if err != nil || len(b) == 0 {
		return nil, err
	}
	var doc struct {
		Following []core.RatingKey `json:"following"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, err
	}
	following := make(map[core.RatingKey]bool, len(doc.Following))
	for _, k := range doc.Following {
		following[k] = true
	}
	return following, nil
}

// checkNoted turns the queued events into owed keys and reports whether there
// were any: new episodes of followed shows, and shows a household viewer has
// started. The rest is dropped. A failed read leaves the queue for the next
// timer tick.
func (m *Manager) checkNoted(ctx context.Context) bool {
	cfg := m.deps.Config()
	m.mu.Lock()
	if !followsHousehold(cfg) {
		// Turning preloading on again runs a full pass of its own.
		m.playable, m.playableOverflow, m.watched = nil, false, nil
	}
	playable, overflow, watched := maps.Clone(m.playable), m.playableOverflow, maps.Clone(m.watched)
	m.mu.Unlock()
	if len(playable) == 0 && len(watched) == 0 {
		return false
	}
	owed, err := m.owedBy(ctx, cfg, playable, overflow, watched)
	if err == nil && len(owed) > 0 {
		err = m.owe(ctx, owed)
	}
	if err != nil {
		m.deps.Logger.Debug("check followed shows", "err", err)
		return false
	}
	// An event reported again during the check stays queued.
	m.mu.Lock()
	defer m.mu.Unlock()
	maps.DeleteFunc(m.playable, func(k core.RatingKey, at time.Time) bool { return playable[k].Equal(at) })
	maps.DeleteFunc(m.watched, func(v viewing, at time.Time) bool { return watched[v].Equal(at) })
	if overflow {
		m.playableOverflow = false
	}
	return len(owed) > 0
}

func (m *Manager) owedBy(ctx context.Context, cfg config.Cache, playable map[core.RatingKey]time.Time, overflow bool, watched map[viewing]time.Time) (map[core.RatingKey]time.Time, error) {
	following, err := m.followedShows(ctx)
	if err != nil {
		return nil, err
	}
	owed := map[core.RatingKey]time.Time{}
	if overflow {
		now := m.deps.Now()
		for show := range following {
			owed[show] = now
		}
	}
	if len(watched) > 0 && m.deps.Household != nil {
		users, err := m.household(ctx, cfg)
		if err != nil {
			return nil, err
		}
		watched = maps.Clone(watched)
		maps.DeleteFunc(watched, func(v viewing, _ time.Time) bool {
			return !slices.ContainsFunc(users, func(u core.User) bool { return u.ID == v.viewer })
		})
	}
	var keys []core.RatingKey
	if len(following) > 0 && !overflow {
		keys = slices.Collect(maps.Keys(playable))
	}
	for v := range watched {
		keys = append(keys, v.key)
	}
	if len(keys) == 0 {
		return owed, nil
	}
	positions, err := m.episodePositions(ctx, keys)
	if err != nil {
		return nil, err
	}
	if !overflow {
		for k, at := range playable {
			if following[positions[k].show] {
				owed[k] = at
			}
		}
	}
	for v, at := range watched {
		if show := positions[v.key].show; show != 0 && !following[show] && owed[show].Before(at) {
			owed[show] = at
		}
	}
	return owed, nil
}

func (m *Manager) owe(ctx context.Context, keys map[core.RatingKey]time.Time) error {
	if m.deps.Shared != nil {
		if err := m.deps.Shared.owe(ctx, keys); err != nil {
			return err
		}
		m.deps.Shared.wake(false)
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.owed == nil {
		m.owed = map[core.RatingKey]time.Time{}
	}
	maps.Copy(m.owed, keys)
	return nil
}

// owedKeys returns what this pass has to serve. Nothing is owed while the
// shelf doesn't follow the household.
func (m *Manager) owedKeys(ctx context.Context, cfg config.Cache) (map[core.RatingKey]time.Time, error) {
	var owed map[core.RatingKey]time.Time
	if m.deps.Shared != nil {
		var err error
		if owed, err = m.deps.Shared.owed(ctx); err != nil {
			return nil, err
		}
	} else {
		m.mu.Lock()
		owed = maps.Clone(m.owed)
		m.mu.Unlock()
	}
	if !followsHousehold(cfg) && len(owed) > 0 {
		return nil, m.settleOwed(ctx, owed, nil)
	}
	return owed, nil
}

// settleOwed drops served keys, except those kept for another try.
func (m *Manager) settleOwed(ctx context.Context, owed map[core.RatingKey]time.Time, later map[core.RatingKey]bool) error {
	served := maps.Clone(owed)
	maps.DeleteFunc(served, func(k core.RatingKey, _ time.Time) bool { return later[k] })
	if len(served) == 0 {
		return nil
	}
	if m.deps.Shared != nil {
		return m.deps.Shared.settle(ctx, served)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	maps.DeleteFunc(m.owed, func(k core.RatingKey, at time.Time) bool {
		seen, ok := served[k]
		return ok && !at.After(seen)
	})
	return nil
}

// owedPlan plans only the shows with something owed: an owed episode if it is
// among the next ones of some viewer, or all of the next ones of a show that
// was just started. It reads no catalogue page and no other show.
func (m *Manager) owedPlan(ctx context.Context, cfg config.Cache, owed map[core.RatingKey]time.Time) (selectionPlan, error) {
	plan := selectionPlan{Shows: map[core.RatingKey]bool{}, UnavailableShows: map[core.RatingKey]bool{}, Window: map[core.RatingKey]bool{}, OwedLater: map[core.RatingKey]bool{}}
	if len(owed) == 0 {
		return plan, nil
	}
	s, err := m.learn(ctx, cfg)
	if err != nil {
		return plan, err
	}
	positions, err := m.episodePositions(ctx, slices.Collect(maps.Keys(owed)))
	if err != nil {
		return plan, err
	}
	shows := map[core.RatingKey][]core.RatingKey{}
	for k := range owed {
		if show := positions[k].show; show != 0 {
			shows[show] = append(shows[show], k)
		}
	}
	now := m.deps.Now()
	for _, show := range slices.Sorted(maps.Keys(shows)) {
		title, eps, err := m.followedWindow(ctx, cfg, s, show, now)
		if err != nil {
			if ctx.Err() != nil {
				return plan, ctx.Err()
			}
			m.deps.Logger.Debug("skip followed show metadata", "key", show, "err", err)
			plan.UnavailableShows[show] = true
			for _, k := range shows[show] {
				plan.OwedLater[k] = true
			}
			continue
		}
		m.mu.Lock()
		if title == nil {
			delete(m.following, show)
		} else {
			if m.following == nil {
				m.following = map[core.RatingKey]bool{}
			}
			m.following[show] = true
		}
		m.mu.Unlock()
		if title == nil {
			continue
		}
		plan.Shows[show] = true
		reason, codes, args := s.householdReason(show)
		household := 100 * s.direct(*title)
		c := candidate{Title: *title, priority: priorityContinuation, Selection: Selection{Key: show, Score: household, Household: household, Reason: reason, ReasonCodes: codes, ReasonArgs: args}}
		_, started := owed[show]
		for _, ec := range s.episodeCandidates(c, eps) {
			plan.Window[ec.Key] = true
			if _, ok := owed[ec.Key]; ok || started {
				plan.Candidates = append(plan.Candidates, ec)
			}
		}
	}
	return plan, nil
}

// followedWindow returns a show and its next episodes, or no title if nobody
// in the household continues it or it doesn't belong on the shelf.
func (m *Manager) followedWindow(ctx context.Context, cfg config.Cache, s signals, show core.RatingKey, now time.Time) (*core.Title, []core.Title, error) {
	if !s.onDeck[show] || cfg.PreloadContent == "movies" {
		return nil, nil, nil
	}
	t, err := m.deps.Catalog.CachedTitle(ctx, show)
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		return nil, nil, err
	}
	if err != nil || t == nil || t.Adult || !t.IsReleased(now) {
		return nil, nil, nil
	}
	eps, err := m.episodeWindow(ctx, *t, s.cursors[show], cfg)
	return t, eps, err
}

// retryOwed forgets failures recorded before an episode was owed: a source
// missing then says nothing about now. It reports any change.
func (m *Manager) retryOwed(candidates []candidate, owed map[core.RatingKey]time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	changed := false
	for _, c := range candidates {
		at, ok := owed[c.Key]
		if !ok {
			continue
		}
		for _, failures := range []map[core.RatingKey]failure{m.failed, m.prefixFailures} {
			if f, failed := failures[c.Key]; failed && f.need == 0 && !f.at.After(at) {
				delete(failures, c.Key)
				changed = true
			}
		}
	}
	return changed
}
