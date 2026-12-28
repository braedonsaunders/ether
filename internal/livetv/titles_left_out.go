package livetv

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	// A stand-in isn't on anyway this long before or after.
	standInApart = 6 * time.Hour
	// So many titles are searched for one place at most, one in a round, when none
	// that is known to have a copy can stand in it.
	standInSearches = 2
)

// withoutCopies handles the titles that are known to have no copy on a channel
// that plays its list over and over. Another title stands in each one's place, so that
// no time in the guide moves. None is left out of the plan: what says that there is no
// copy is a search in the background, which asks less than Play does and can be wrong.
func (s *Service) withoutCopies(ctx context.Context, c Channel, ps []Programme) error {
	replaced, searched := false, false
	for _, p := range ps {
		if p.Item.Key == 0 || p.sourceOffset != 0 || !p.Start.After(s.o.Now()) || !s.unready(p.Item.Key) {
			continue
		}
		item, ok, unknown := s.standInFor(ctx, c, p)
		if !ok && !searched && unknown.Key != 0 && s.readinessWatched(c.ID) && s.searchStandIn(p) {
			searched = true
			s.checkReady(ctx, unknown.Key)
			item, ok = unknown, s.isReady(unknown.Key)
		}
		if ok {
			sub, _ := joinStandIn(p, item, p.Start)
			sub.standIn = true
			s.latchProgramme(sub)
			replaced = true
		}
	}
	if replaced && s.recorder != nil {
		s.recorder.Replan() // no recording is made of a stand-in
	}
	if !s.lengthsReady() {
		return nil
	}
	return s.takeBack(ctx, c)
}

// standInFor is the ready title of the channel that fits best into a programme's
// place, and the one that fits best of those nobody knows about. It asks nobody.
func (s *Service) standInFor(ctx context.Context, c Channel, p Programme) (best Item, ok bool, unknown Item) {
	place, lengths := p.End.Sub(p.Start), s.knownChannelLengths(c.ID)
	near := map[core.RatingKey]bool{}
	for _, other := range s.readinessSchedule(c, p.Start.Add(-standInApart), p.End.Add(standInApart)) {
		near[other.Item.Key] = true
	}
	cost, unknownCost := time.Duration(-1), time.Duration(-1)
	for _, item := range c.Items {
		if near[item.Key] || lengths.out(item.Key) {
			continue
		}
		over := time.Duration(lengths.at(item, p.Start).DurationMS)*time.Millisecond - place
		misses := -over
		if over > 0 {
			misses = 3 * over // its end would be cut off
		}
		if cost >= 0 && misses >= cost {
			continue
		}
		known, ready := false, false
		if s.o.Availability != nil {
			known, ready = s.o.Availability.Available(ctx, item.Key)
		}
		if known && ready {
			best, cost, ok = item, misses, true
		} else if !known && !s.unready(item.Key) && (unknownCost < 0 || misses < unknownCost) {
			unknown, unknownCost = item, misses
		}
	}
	return best, ok, unknown
}

// searchStandIn counts a search for a title that can stand in this place, and
// reports whether it may be done.
func (s *Service) searchStandIn(p Programme) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.standInSearches == nil {
		s.standInSearches = map[string]placeSearches{}
	}
	for key, place := range s.standInSearches {
		if place.start.Before(s.o.Now()) {
			delete(s.standInSearches, key)
		}
	}
	key := programmeReadinessKey(p)
	place := s.standInSearches[key]
	if place.searches >= standInSearches {
		return false
	}
	s.standInSearches[key] = placeSearches{p.Start, place.searches + 1}
	return true
}

type placeSearches struct {
	start    time.Time
	searches int
}

// takeBack brings back the titles that a beta of 0.4.2 left out of the plan, from the
// next night on.
func (s *Service) takeBack(ctx context.Context, c Channel) error {
	lengths, titles, now := s.knownChannelLengths(c.ID), c.titles(), s.o.Now()
	change := map[core.RatingKey]time.Duration{}
	for key, title := range titles {
		if !lengths.out(key) {
			continue
		}
		facts, err := s.titleFacts(ctx)
		if err != nil {
			return err
		}
		if change[key] = facts[key].length; change[key] == 0 {
			change[key] = time.Duration(title.DurationMS) * time.Millisecond
		}
	}
	if len(change) == 0 {
		return nil
	}
	if _, err := s.setLengths(ctx, c.ID, lengths.nextGiven(now, zoneOf(c.Timezone)), change); err != nil {
		return err
	}
	s.o.Logger.Info("titles are back in a channel's plan", "channel", c.ID, "titles", len(change))
	s.planChanged()
	return nil
}

func (s *Service) isReady(key core.RatingKey) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.readyTitles[key]
}

func (s *Service) unready(key core.RatingKey) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	ready, known := s.readyTitles[key]
	return known && !ready
}
