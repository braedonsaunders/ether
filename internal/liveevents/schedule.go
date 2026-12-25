package liveevents

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	// MaxScheduleDays bounds how far ahead a schedule reaches.
	MaxScheduleDays = 14

	scheduleRefreshAfter = 30 * time.Minute
	scheduleRetryAfter   = time.Minute
)

// scheduleCache keeps each feed's coming events by UTC day. It is separate
// from the hub's event cache: a week of fixtures must not evict the games that
// are on now, reach stream subscribers or drive alerts.
type scheduleCache struct {
	mu       sync.Mutex
	days     map[string]map[string]*scheduleDay // feed key → date
	running  map[string]bool
	revision atomic.Uint64
}

type scheduleDay struct {
	generation uint64
	events     []core.LiveEvent
	// known keeps the events the day has listed. A page, a list or a picture that is
	// already open still finds its event once it has started, without asking a plugin.
	known     map[core.RatingKey]core.LiveEvent
	fetchedAt time.Time
	triedAt   time.Time
}

// Schedule returns the events every active feed lists as not started, for the
// next days, in no particular order. It never waits for a plugin: missing and
// old days are read in the background. pending reports that a day has not been
// read yet.
func (h *Hub) Schedule(ctx context.Context, days int) (events []core.LiveEvent, pending bool) {
	if h == nil || h.source == nil {
		return nil, false
	}
	now := h.clock.Now().UTC()
	days = min(max(days, 1), MaxScheduleDays)
	// Providers date an event by the venue's day, so an evening game in the
	// Americas is listed under the UTC day before the one it starts on.
	first := now.AddDate(0, 0, -1).Format(time.DateOnly)
	dates := make([]string, 0, days+2)
	for i := -1; i <= days; i++ {
		dates = append(dates, now.AddDate(0, 0, i).Format(time.DateOnly))
	}
	feeds := h.Feeds(ctx)

	c := &h.schedule
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.days == nil {
		c.days, c.running = map[string]map[string]*scheduleDay{}, map[string]bool{}
	}
	active := make(map[string]bool, len(feeds))
	for _, feed := range feeds {
		key := feed.Key()
		active[key] = true
		cached := c.days[key]
		if cached == nil {
			cached = map[string]*scheduleDay{}
			c.days[key] = cached
		}
		for date := range cached {
			if date < first {
				delete(cached, date)
			}
		}
		var due []string
		for _, date := range dates {
			day := cached[date]
			if day == nil || day.generation != feed.generation {
				pending = true
				due = append(due, date)
				continue
			}
			for _, event := range day.events {
				events = append(events, event.Clone())
			}
			if now.Sub(day.fetchedAt) >= scheduleRefreshAfter && now.Sub(day.triedAt) >= scheduleRetryAfter {
				due = append(due, date)
			}
		}
		if len(due) > 0 && !c.running[key] && h.beginWork() {
			c.running[key] = true
			go func() {
				defer h.wg.Done()
				h.refreshSchedule(feed, due)
			}()
		}
	}
	for key := range c.days {
		if !active[key] {
			delete(c.days, key)
		}
	}
	return events, pending
}

// beginWork counts a background read that Close waits for. It is false once the
// hub has closed.
func (h *Hub) beginWork() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return false
	}
	h.wg.Add(1)
	return true
}

// ScheduledEvent returns a stored coming event without asking its plugin.
func (h *Hub) ScheduledEvent(ctx context.Context, id string) (core.LiveEvent, bool) {
	event, listed, _ := h.KnownEvent(ctx, id)
	if !listed {
		return core.LiveEvent{}, false
	}
	return event, true
}

// KnownEvent is ScheduledEvent for what is on a screen already: it also finds an event
// that the schedule has listed and doesn't any more, because it has started. listed
// tells the two apart.
func (h *Hub) KnownEvent(ctx context.Context, id string) (event core.LiveEvent, listed, known bool) {
	if h == nil {
		return core.LiveEvent{}, false, false
	}
	pluginID, feedID, _, ok := core.ParseLiveEventID(id)
	if !ok {
		return core.LiveEvent{}, false, false
	}
	feed, ok := h.lookupFeed(ctx, pluginID, feedID)
	if !ok {
		return core.LiveEvent{}, false, false
	}
	key := core.EventKey(id)
	h.schedule.mu.Lock()
	defer h.schedule.mu.Unlock()
	var read time.Time
	for _, day := range h.schedule.days[feed.Key()] {
		if day.generation != feed.generation {
			continue
		}
		for i := range day.events {
			if day.events[i].ID == id && (!listed || day.fetchedAt.After(read)) {
				event, read, listed, known = day.events[i], day.fetchedAt, true, true
			}
		}
		if earlier, ok := day.known[key]; ok && earlier.ID == id && !listed {
			event, known = earlier, true
		}
	}
	if !known {
		return core.LiveEvent{}, false, false
	}
	return event.Clone(), listed, true
}

// ScheduledEventID returns the event a key names, if the schedule has listed
// it. A server that has not read the schedule, such as one that just started or
// another cluster node, starts reading it, so asking again finds the event.
func (h *Hub) ScheduledEventID(ctx context.Context, key core.RatingKey) (string, bool) {
	if h == nil || !key.IsEventKey() {
		return "", false
	}
	if id, ok := h.scheduledEventID(key); ok {
		return id, true
	}
	h.Schedule(ctx, MaxScheduleDays)
	return "", false
}

func (h *Hub) scheduledEventID(key core.RatingKey) (string, bool) {
	h.schedule.mu.Lock()
	defer h.schedule.mu.Unlock()
	for _, feed := range h.schedule.days {
		for _, day := range feed {
			if event, ok := day.known[key]; ok {
				return event.ID, true
			}
		}
	}
	return "", false
}

// ScheduleRevision changes when a background read changed the schedule.
func (h *Hub) ScheduleRevision() uint64 {
	if h == nil {
		return 0
	}
	return h.schedule.revision.Load()
}

func (h *Hub) refreshSchedule(feed FeedInfo, dates []string) {
	c := &h.schedule
	defer func() {
		c.mu.Lock()
		delete(c.running, feed.Key())
		c.mu.Unlock()
	}()
	for _, date := range dates {
		if h.runCtx.Err() != nil {
			return
		}
		events, err := h.readScheduleDay(feed, date)
		now := h.clock.Now()
		c.mu.Lock()
		cached := c.days[feed.Key()]
		if cached == nil {
			c.mu.Unlock()
			return
		}
		day := cached[date]
		if day == nil || day.generation != feed.generation {
			day = &scheduleDay{generation: feed.generation}
			cached[date] = day
		}
		day.triedAt = now
		changed := false
		if err == nil {
			changed = !slices.EqualFunc(day.events, events, sameScheduledEvent)
			day.events, day.fetchedAt = events, now
			if day.known == nil {
				day.known = make(map[core.RatingKey]core.LiveEvent, len(events))
			}
			for _, event := range events {
				day.known[core.EventKey(event.ID)] = event
			}
		}
		c.mu.Unlock()
		if changed {
			c.revision.Add(1)
		}
		if err != nil {
			h.log.Debug("live event schedule read failed", "plugin", feed.PluginID, "feed", feed.FeedID, "date", date, "err", err)
		}
	}
}

func (h *Hub) readScheduleDay(feed FeedInfo, date string) ([]core.LiveEvent, error) {
	h.mu.Lock()
	err := h.checkFeedCallLocked(feed)
	h.mu.Unlock()
	if err != nil {
		return nil, err
	}
	start, err := time.Parse(time.DateOnly, date)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(h.runCtx, defaultCallTimeout)
	defer cancel()
	resp, retryAfter, err := h.callFeedEvents(ctx, feed, EventQuery{
		From: start.Format(time.RFC3339),
		To:   start.Add(24*time.Hour - time.Second).Format(time.RFC3339),
	})
	if err != nil {
		if h.runCtx.Err() == nil && (retryAfter > 0 || errors.Is(err, ErrRateLimited)) {
			h.recordFeedFailure(feed, retryAfter, err)
		}
		return nil, err
	}
	return slices.DeleteFunc(resp.Events, func(event core.LiveEvent) bool { return !notStarted(event) }), nil
}

func notStarted(event core.LiveEvent) bool {
	return event.Status.State == "" || event.Status.State == "pre"
}

func sameScheduledEvent(a, b core.LiveEvent) bool {
	return a.ID == b.ID && a.Start == b.Start && EventTitle(a) == EventTitle(b) && a.Venue == b.Venue && slices.Equal(a.Broadcasts, b.Broadcasts)
}

// UpcomingFilter narrows a schedule to one row.
type UpcomingFilter struct {
	Now   time.Time
	Until time.Time
	// Leagues are ids, short names or names, in any case. Empty is every league.
	Leagues []string
	// Entities limits the events to these favourites when FavoritesOnly is set.
	FavoritesOnly bool
	Entities      []string
	Allowed       func(pluginID string) bool
	Limit         int
}

// SelectUpcoming returns the matching events, soonest first.
func SelectUpcoming(events []core.LiveEvent, f UpcomingFilter) []core.LiveEvent {
	type dated struct {
		event core.LiveEvent
		start time.Time
	}
	var keys []ParsedEntityKey
	for _, raw := range f.Entities {
		if key, ok := ParseEntityKey(raw); ok {
			keys = append(keys, key)
		}
	}
	seen := make(map[string]bool, len(events))
	matched := make([]dated, 0, len(events))
	for _, event := range events {
		start, err := time.Parse(time.RFC3339, event.Start)
		if err != nil || !notStarted(event) || !start.After(f.Now) || start.After(f.Until) || seen[event.ID] || !leagueMatches(event.League, f.Leagues) {
			continue
		}
		if f.FavoritesOnly && !slices.ContainsFunc(keys, func(key ParsedEntityKey) bool { return EventMatchesEntityKey(event, key) }) {
			continue
		}
		if pluginID, _, _ := ParseEventID(event.ID, ""); f.Allowed != nil && !f.Allowed(pluginID) {
			continue
		}
		seen[event.ID] = true
		matched = append(matched, dated{event, start})
	}
	slices.SortFunc(matched, func(a, b dated) int {
		if n := a.start.Compare(b.start); n != 0 {
			return n
		}
		if a.event.Prominence != b.event.Prominence {
			if a.event.Prominence > b.event.Prominence {
				return -1
			}
			return 1
		}
		return strings.Compare(a.event.ID, b.event.ID)
	})
	if f.Limit > 0 && len(matched) > f.Limit {
		matched = matched[:f.Limit]
	}
	out := make([]core.LiveEvent, len(matched))
	for i := range matched {
		out[i] = matched[i].event
	}
	return out
}

func leagueMatches(league core.LiveEventLeague, wanted []string) bool {
	return len(wanted) == 0 || slices.ContainsFunc(wanted, func(name string) bool {
		return strings.EqualFold(name, league.ID) || strings.EqualFold(name, league.Abbr) || strings.EqualFold(name, league.Name)
	})
}
