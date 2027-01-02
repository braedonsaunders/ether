package livetv

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func (s *Service) Reminders(ctx context.Context, u *core.User, q frontend.ReminderRequest) (frontend.ReminderResult, error) {
	if u == nil || u.ID <= 0 {
		return frontend.ReminderResult{}, core.ErrUnauthorized
	}
	for {
		state, err := readReminders(ctx, s.o.DB, u.ID)
		if err != nil {
			return frontend.ReminderResult{}, err
		}
		before := state.revision
		now := s.o.Now().UTC()
		var expired []string
		for id, m := range state.marks {
			if !m.expires().After(now) {
				expired = append(expired, id)
			}
		}
		if len(expired) > 0 {
			err = state.commit(ctx, s.o.DB, u.ID, expired)
			if err == errReminderConflict {
				continue
			}
			if err != nil {
				return frontend.ReminderResult{}, err
			}
		}
		result, err := s.applyReminder(ctx, u, q, &state, now)
		if state.revision != before {
			s.changedReminders(u.ID)
		}
		if err == errReminderConflict {
			continue
		}
		result.Revision, result.Preferences = state.revision, state.preferences
		finishReminders(&result, s.o.Now().UTC())
		return result, err
	}
}

func (s *Service) applyReminder(ctx context.Context, u *core.User, q frontend.ReminderRequest, state *reminderState, now time.Time) (out frontend.ReminderResult, err error) {
	db := s.o.DB
	switch q.Action {
	case "patch":
		return out, state.patch(ctx, db, u.ID, q.LeadMinutes, q.Mode)
	case "put", "delete":
		var id string
		for _, m := range state.marks {
			if m.ProgrammeID == q.ProgrammeID {
				id = m.ID
				break
			}
		}
		if q.Action == "delete" {
			if id == "" {
				return out, nil
			}
			return out, state.commit(ctx, db, u.ID, []string{id})
		}
		m, err := s.newReminder(ctx, u, q.ProgrammeID)
		if errors.Is(err, core.ErrNotFound) {
			out.Code = "reminder_unavailable"
			return out, nil
		}
		if err != nil {
			return out, err
		}
		if !m.Start.After(s.o.Now()) {
			out.Code = "reminder_started"
			return out, nil
		}
		if id != "" {
			m.ID = id
		} else if len(state.marks) >= 200 {
			out.Code = "reminder_limit"
			return out, nil
		}
		m.Mode = q.Mode
		if m.Mode == "" {
			m.Mode = state.preferences.Mode
		}
		if m.Mode == "switch" {
			if q.Device == "" {
				out.Code = "reminder_unavailable"
				return out, nil
			}
			m.Device = q.Device
		}
		out.Mark = frontend.ReminderMark{ID: m.ID, ProgrammeID: m.ProgrammeID, ChannelID: m.ChannelID, StartsAt: m.Start, EndsAt: m.End, Mode: m.Mode}
		return out, state.commitBefore(ctx, db, u.ID, s.o.Now, m.Start, nil, m)
	case "answer":
		out.Code = "reminder_stale"
	case "list", "snapshot":
	default:
		return out, core.ErrNotFound
	}
	lead := time.Duration(state.preferences.LeadMinutes) * time.Minute
	for _, m := range state.marks {
		next := m.Start.Add(-lead)
		if !next.After(now) {
			next = m.expires()
		}
		if out.Next.IsZero() || next.Before(out.Next) {
			out.Next = next
		}
		if q.Action == "list" {
			if !m.Start.Before(q.Until) || !m.End.After(q.From) {
				continue
			}
		} else if now.Before(m.Start.Add(-lead)) {
			continue
		}
		c, err := s.reminderChannel(ctx, u, &m)
		if errors.Is(err, core.ErrNotFound) {
			continue
		}
		if err != nil {
			return out, err
		}
		if m.Uncertain != state.marks[m.ID].Uncertain {
			if err := state.commit(ctx, db, u.ID, nil, m); err != nil {
				return out, err
			}
			return out, errReminderConflict
		}
		if q.Action == "list" {
			out.ProgrammeIDs = append(out.ProgrammeIDs, m.ProgrammeID)
			continue
		}
		if q.Action == "answer" && m.ID == q.ID && m.Revision == q.Revision {
			out.Code, out.ChannelID = "", m.ChannelID
			return out, state.commitBefore(ctx, db, u.ID, s.o.Now, m.expires(), []string{m.ID})
		}
		mode := "ask"
		if !m.Uncertain && m.Mode == "switch" && m.Device != "" && m.Device == q.Device && now.Before(m.Start) {
			mode = "switch"
		}
		out.Items = append(out.Items, frontend.ReminderItem{
			ID: m.ID, Revision: m.Revision, ProgrammeID: m.ProgrammeID,
			ChannelID: c.ID, ChannelName: c.displayName(), ChannelNumber: c.Number,
			StartsAt: m.Start, ExpiresAt: m.expires(), Mode: mode, Uncertain: m.Uncertain,
		})
	}
	slices.Sort(out.ProgrammeIDs)
	slices.SortFunc(out.Items, func(a, b frontend.ReminderItem) int { return a.StartsAt.Compare(b.StartsAt) })
	return out, nil
}

// Authorization may have crossed the start or expiry while reading the guide.
func finishReminders(out *frontend.ReminderResult, now time.Time) {
	out.Now = now
	out.Items = slices.DeleteFunc(out.Items, func(item frontend.ReminderItem) bool { return !now.Before(item.ExpiresAt) })
	for i := range out.Items {
		if !now.Before(out.Items[i].StartsAt) {
			out.Items[i].Mode = "ask"
		}
	}
}
