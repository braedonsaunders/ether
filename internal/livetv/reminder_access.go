package livetv

import (
	"context"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

func (s *Service) newReminder(ctx context.Context, u *core.User, id string) (reminderMark, error) {
	if strings.HasPrefix(id, "gap:") {
		return reminderMark{}, core.ErrNotFound
	}
	var p Programme
	var c Channel
	var err error
	var key string
	if raw, event := strings.CutPrefix(id, "event:"); event {
		cut := strings.LastIndexByte(raw, ':')
		if cut <= 0 {
			return reminderMark{}, core.ErrNotFound
		}
		c, err = s.AllowedChannel(ctx, u, raw[:cut])
		if err != nil {
			return reminderMark{}, err
		}
		p, key, _ = reminderOccurrence(c, id)
		if p.ID != id || !s.eventListed(ctx, c) || !s.allowedProgramme(ctx, u, c, &p) {
			return reminderMark{}, core.ErrNotFound
		}
		if _, covered, err := s.programmeAt(ctx, c, p.Start); err != nil {
			return reminderMark{}, err
		} else if covered {
			return reminderMark{}, core.ErrNotFound
		}
	} else {
		p, c, err = s.guideAiring(ctx, u, id)
		if err != nil {
			return reminderMark{}, err
		}
	}
	if p.ID != id || strings.TrimSpace(p.Item.Title) == "" || !p.End.After(p.Start) || p.standIn {
		return reminderMark{}, core.ErrNotFound
	}
	original := dvrProgramme(p, "")
	original.Summary, original.Thumb = "", ""
	return reminderMark{ID: randomID(), Occurrence: key, ProgrammeID: id, ChannelID: c.ID, Start: p.Start.UTC(), End: p.End.UTC(), Original: original, Key: p.Item.Key, EnforcementRating: p.Item.EnforcementRating}, nil
}

// A replacement may be visible even when the original is now restricted.
// Check both, including for uncertain questions, without disclosing either.
func (s *Service) reminderChannel(ctx context.Context, u *core.User, m *reminderMark) (Channel, error) {
	c, err := s.AllowedChannel(ctx, u, m.ChannelID)
	if err != nil {
		return Channel{}, err
	}
	o := m.Original
	original := Programme{ID: o.ID, ChannelID: c.ID, Start: o.Start, End: o.End, Item: Item{Title: o.Title, ShowTitle: o.ShowTitle, Rating: o.Rating, Genres: o.Genres, Key: m.Key, EnforcementRating: m.EnforcementRating}}
	if !s.allowedProgramme(ctx, u, c, &original) {
		return Channel{}, core.ErrNotFound
	}
	p, ok, err := s.programmeAt(ctx, c, m.Start)
	if err != nil {
		return Channel{}, err
	}
	if ok && !s.allowedProgramme(ctx, u, c, &p) {
		return Channel{}, core.ErrNotFound
	}
	if m.Occurrence != "" {
		event, key, _ := reminderOccurrence(c, m.Occurrence)
		if key != m.Occurrence || event.ID != m.ProgrammeID || !event.Start.Equal(m.Start) || ok {
			m.Uncertain = true
		}
	}
	if !m.Uncertain && m.Occurrence == "" && (!ok || !m.sameSlot(dvrProgramme(p, ""))) {
		m.Uncertain = true
	}
	return c, nil
}
