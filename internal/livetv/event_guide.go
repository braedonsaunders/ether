package livetv

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func emptySlot(t *ChannelTidy) bool { return t != nil && t.Event != nil && t.Event.Empty }

// Read real airings with this viewer's usual programme and channel checks.
// Never put a programme title in the shared channel cache. Process only
// mapped placeholders and keep at most one candidate per slot per batch.
func (s *Service) wakeSlots(ctx context.Context, u *core.User, cs []Channel) error {
	if frontend.ProviderAirings(ctx) {
		return nil
	}
	now := s.availabilityNow(ctx)
	ahead, after := s.listingWindow(ctx)
	var batch []Channel
	var positions []int
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		index := make(map[string]int, len(batch))
		for i, c := range batch {
			index[c.ID] = positions[i]
		}
		err := s.ScanGuide(ctx, u, batch, now.Add(-after), now.Add(ahead+time.Millisecond), time.Time{}, false, func(p Programme) error {
			i := index[p.ChannelID]
			c := cs[i]
			title := foldProgrammeTitle(p.Item.Title)
			if p.GuideRepeat || p.GuideGap || p.Item.Slate != "" || !p.End.After(p.Start) || genericProgrammeTitles[title] || title == foldProgrammeTitle(c.sourceName()) || emptyEventText(p.Item.Title) || eventRepeat.MatchString(p.Item.Title) {
				return nil
			}
			// Ordered airings: the latest current game beats a previous one,
			// then the earliest upcoming game beats an ended one.
			e := c.Tidy.Event
			if !e.Empty && p.Start.After(now) && e.End.After(now) {
				return nil
			}
			t := &ChannelTidy{Event: &ChannelEvent{Key: p.ID, Start: p.Start, End: p.End, Title: p.Item.Title}}
			if !ownerNamed(c) {
				t.DisplayName = p.Item.Title
				t.CleanName = true
			}
			cs[i] = withLabel(c, t)
			return nil
		})
		batch = batch[:0]
		positions = positions[:0]
		return err
	}
	for i := range cs {
		if !emptySlot(cs[i].Tidy) || cs[i].GuideID == "" {
			continue
		}
		batch = append(batch, cs[i])
		positions = append(positions, i)
		if len(batch) == 256 {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	return flush()
}

// The editor reviews a draft without installing the resulting guide names.
func (s *Service) previewSlots(ctx context.Context, list []ChannelSummary, next *tidyLookup) (map[string]*ChannelTidy, error) {
	var result map[string]*ChannelTidy
	var batch []Channel
	flush := func() error {
		if err := s.wakeSlots(ctx, &core.User{IsOwner: true}, batch); err != nil {
			return err
		}
		for _, c := range batch {
			if !emptySlot(c.Tidy) {
				if result == nil {
					result = map[string]*ChannelTidy{}
				}
				result[c.ID] = c.Tidy
			}
		}
		batch = batch[:0]
		return nil
	}
	for i := range list {
		row := &list[i]
		if row.GuideID == "" || (!emptySlot(row.Tidy) && !emptySlot(next.byID[row.ID])) {
			continue
		}
		c := channelFromSummary(rawSummary(*row))
		c.Tidy = &ChannelTidy{Event: &ChannelEvent{Empty: true}}
		batch = append(batch, c)
		if len(batch) == 256 {
			if err := flush(); err != nil {
				return nil, err
			}
		}
	}
	err := flush()
	return result, err
}

// Metadata can show a permitted game's name. A saved ID remains valid
// even when the guide is unavailable or no event is listed.
func (s *Service) viewerSlot(ctx context.Context, u *core.User, id string) (Channel, error) {
	c, err := s.DisplayChannel(ctx, id)
	if err != nil || !emptySlot(c.Tidy) {
		return c, err
	}
	one := []Channel{c}
	if s.wakeSlots(ctx, u, one) != nil {
		return c, nil
	}
	return one[0], nil
}
