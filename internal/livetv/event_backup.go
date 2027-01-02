package livetv

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// The same game at two providers backs each other up, on top of the matching by
// name. It takes the same two sides and the same start: similar words alone are
// no match. A name gives the start when it says the day and the time zone (or
// the owner set the channel's), otherwise only the guide does.

type namedGame struct {
	sides  [2]string
	region string
	start  time.Time // zero when the name gives no time
	dated  bool
	zoned  bool // start is a known instant, not a time of day somewhere
}

// gameOf reads the game a channel's name announces.
func gameOf(c Channel, now time.Time) (namedGame, bool) {
	raw := c.sourceName()
	seen := now
	if c.EventSeen != 0 {
		seen = time.Unix(c.EventSeen, 0).UTC()
	}
	zone, set := time.UTC, false
	if z, err := time.LoadLocation(c.Timezone); c.Timezone != "" && err == nil {
		zone, set = z, true
	}
	l := readChannelLabel(raw, seen, zone)
	if l.Empty || l.Radio || l.Continuous || l.EventTitle == "" {
		return namedGame{}, false
	}
	sides, ok := gameSides(l.EventTitle)
	return namedGame{sides: sides, region: strings.ToUpper(l.Region), start: l.Start, dated: l.dated, zoned: l.zoned || set}, ok
}

// gameSides are the two sides a title names, in one form and order.
func gameSides(title string) ([2]string, bool) {
	parts := eventVersus.Split(normalizedSlotText(title), -1)
	if len(parts) != 2 || emptyEventText(parts[0]) || emptyEventText(parts[1]) {
		return [2]string{}, false
	}
	sides := [2]string{foldProgrammeTitle(parts[0]), foldProgrammeTitle(parts[1])}
	if sides[0] == "" || sides[1] == "" {
		return [2]string{}, false
	}
	slices.Sort(sides[:])
	return sides, true
}

// fromName reports that the name alone says when the game is.
func (g namedGame) fromName() bool { return g.dated && g.zoned && !g.start.IsZero() }

// startFromGuide is when the channel's guide has this game, in minutes: a
// programme of the same two sides and nothing more. A time of day in the name
// has to agree with it. Without a zone it still has its minutes (zones differ by
// quarter hours) and, with a day, is at most 14 hours off.
func (g namedGame) startFromGuide(guide []autoProgSlot) (int64, bool) {
	for _, p := range guide {
		if p.sides != g.sides {
			continue
		}
		if !g.start.IsZero() {
			off := p.startMin - g.start.Unix()/60
			if g.zoned && off%(24*60) != 0 || !g.zoned && (off%15 != 0 || g.dated && max(off, -off) > 14*60) {
				continue
			}
		}
		return p.startMin, true
	}
	return 0, false
}

// gameKeys maps the channels whose game and start are both known to them.
func gameKeys(all []Channel, guides map[guideKey][]autoProgSlot, now time.Time) map[string]string {
	keys := map[string]string{}
	for _, c := range all {
		g, ok := gameOf(c, now)
		if !ok {
			continue
		}
		start := g.start.Unix() / 60
		if !g.fromName() {
			if start, ok = g.startFromGuide(guides[guideKey{source: guideSource(c), guide: strings.TrimSpace(c.GuideID)}]); !ok {
				continue
			}
		}
		keys[c.ID] = g.sides[0] + "\x00" + g.sides[1] + "\x00" + strconv.FormatInt(start, 10)
	}
	return keys
}

// sameGame reports two providers' channels of one game. Two stated regions have
// to agree: their commentary differs.
func sameGame(a, b Channel, games map[string]string, now time.Time) bool {
	if games[a.ID] == "" || games[a.ID] != games[b.ID] || a.SourceID == b.SourceID {
		return false
	}
	x, _ := gameOf(a, now)
	y, _ := gameOf(b, now)
	return x.region == "" || y.region == "" || x.region == y.region
}

// shownUnder returns the channel c stands under as a backup of the same game.
// Whoever has that one in their list sees the game once.
func (s *Service) shownUnder(ctx context.Context, c Channel) (Channel, bool) {
	if c.EventPrimary == "" || c.Tidy == nil || c.Tidy.Event == nil || frontend.ProviderAirings(ctx) {
		return Channel{}, false
	}
	first, ok := s.cachedChannelByID(c.EventPrimary)
	if !ok {
		var err error
		if first, err = s.Channel(ctx, c.EventPrimary); err != nil {
			return Channel{}, false
		}
	}
	if !slices.ContainsFunc(first.StreamSources, func(src StreamSource) bool { return src.Enabled && src.AutoFrom == c.ID }) {
		return Channel{}, false
	}
	idx, err := s.cachedOwnerGroupIndex(ctx)
	if err != nil {
		return Channel{}, false
	}
	if idx != nil {
		first.HiddenApps = idx.effectiveHiddenApps(first) // a group's rule too
	}
	first = s.tidyIndex.Load().show(first)
	return first, first.EventPrimary == "" && first.Tidy != nil && first.Tidy.Event != nil
}
