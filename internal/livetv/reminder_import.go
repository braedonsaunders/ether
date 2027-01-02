package livetv

import (
	"context"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
	"github.com/braedonsaunders/ether/internal/store"
)

func eventReminderID(c Channel, e *ChannelEvent) string {
	return "event:" + c.ID + ":" + stableID(c.ID, normalizedSlotText(e.Title), e.Start.In(zoneOf(c.Timezone)).Format(time.DateOnly))
}

// A new start is confirmed only for the same title, channel and local day.
// A missing or reused slot alone never proves cancellation.
func reminderOccurrence(c Channel, id string) (Programme, string, bool) {
	if c.Tidy == nil || c.Tidy.Event == nil || c.PINLocked || len(c.PINLockedTitles) > 0 {
		return Programme{}, "", false
	}
	e := c.Tidy.Event
	if e.Empty || e.Key == "" || e.InferredStart || !e.End.After(e.Start) {
		return Programme{}, "", false
	}
	if id != eventReminderID(c, e) {
		return Programme{}, "", false
	}
	return Programme{ID: id, GuideGap: true, ChannelID: c.ID, Start: e.Start, End: e.End, Item: Item{Title: c.displayName()}}, id, false
}

func (s *Service) followReminders(ctx context.Context, source string) error {
	now := s.o.Now()
	// Resolve the current mapping by channel primary key. A channel can move
	// between external guides while a reminder is pending.
	d := store.DialectOf(s.o.DB)
	mapping := "coalesce(nullif(" + store.JSONText(d, "c.data", "guideSourceId") + ",'')," + store.JSONText(d, "c.data", "sourceId") + ")"
	rows, err := s.o.DB.QueryContext(ctx, `SELECT DISTINCT viewer_id,channel_id FROM livetv_reminders r
 WHERE expires_ms>? AND EXISTS (SELECT 1 FROM livetv_channels c WHERE c.id=r.channel_id AND (`+mapping+`=? OR `+store.JSONText(d, "c.data", "sourceId")+`=?))`, now.UnixMilli(), source, source)
	if err != nil {
		return err
	}
	viewers := make(map[int64]map[string]bool)
	for rows.Next() {
		var id int64
		var channel string
		if err := rows.Scan(&id, &channel); err != nil {
			rows.Close()
			return err
		}
		if viewers[id] == nil {
			viewers[id] = make(map[string]bool)
		}
		viewers[id][channel] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for id, channels := range viewers {
		for {
			state, err := readReminders(ctx, s.o.DB, id)
			if err != nil {
				return err
			}
			var remove []string
			var save []reminderMark
			for _, m := range state.marks {
				if !channels[m.ChannelID] || !m.expires().After(now) {
					continue
				}
				c, err := s.DisplayChannel(ctx, m.ChannelID)
				if errors.Is(err, core.ErrNotFound) {
					continue
				}
				if err != nil {
					return err
				}
				if (m.Occurrence == "" && guideSource(c) != source) || (m.Occurrence != "" && c.SourceID != source) {
					continue
				}
				p, ok, cancel, err := s.followReminder(ctx, c, m, now)
				if err != nil {
					return err
				}
				if cancel {
					remove = append(remove, m.ID)
					continue
				}
				if ok && m.ProgrammeID == p.ID && m.Start.Equal(p.Start) && m.End.Equal(p.End) && !m.Uncertain || !ok && m.Uncertain {
					continue
				}
				m.Uncertain = !ok
				if ok {
					m.Start, m.End, m.ProgrammeID = p.Start.UTC(), p.End.UTC(), p.ID
				}
				save = append(save, m)
			}
			if len(remove)+len(save) == 0 {
				break
			}
			err = state.commit(ctx, s.o.DB, id, remove, save...)
			if errors.Is(err, core.ErrUnauthorized) {
				break
			} // disabled while its marks are retained
			if err == errReminderConflict {
				continue
			}
			if err != nil {
				return err
			}
			s.changedReminders(id)
			break
		}
	}
	return nil
}

func (s *Service) followReminder(ctx context.Context, c Channel, m reminderMark, now time.Time) (dvr.Programme, bool, bool, error) {
	if m.Occurrence != "" {
		p, key, cancel := reminderOccurrence(c, m.Occurrence)
		return dvrProgramme(p, ""), key == m.Occurrence && p.ID != "", cancel, nil
	}
	ps, err := s.programmes(ctx, c, m.Start.Add(-dvr.DriftWindow), m.Start.Add(dvr.DriftWindow+time.Second))
	if err != nil {
		return dvr.Programme{}, false, false, err
	}
	list := make([]dvr.Programme, 0, len(ps))
	for _, p := range ps {
		current := dvrProgramme(p, "")
		if m.sameSlot(current) {
			return current, true, false, nil
		}
		list = append(list, current)
	}
	original := m.Original
	original.ID, original.Start, original.End = m.ProgrammeID, m.Start, m.End
	p, ok := dvr.ReminderAiring(original, list, now, dvrGuide{s: s})
	return p, ok, false, nil
}

func (m reminderMark) sameSlot(p dvr.Programme) bool {
	original := m.Original
	original.ID, original.Start, original.End = m.ProgrammeID, m.Start, m.End
	return p.ID == m.ProgrammeID && p.End.Equal(m.End) && p.Title == original.Title && dvr.EpisodeKey(p) == dvr.EpisodeKey(original)
}
