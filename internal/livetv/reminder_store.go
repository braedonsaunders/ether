package livetv

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("livetv_reminders", 1, `CREATE TABLE livetv_reminders(
 viewer_id INTEGER NOT NULL, id TEXT NOT NULL, revision INTEGER NOT NULL,
 channel_id TEXT NOT NULL, expires_ms INTEGER NOT NULL, data TEXT NOT NULL,
 PRIMARY KEY(viewer_id,id));
 CREATE INDEX livetv_reminder_channels ON livetv_reminders(expires_ms,channel_id,viewer_id);`)
}

// The empty id is the viewer's preferences and revision, even after the last answer.
type reminderState struct {
	revision    int64
	preferences frontend.LiveReminderPreferences
	marks       map[string]reminderMark
}

type reminderMark struct {
	ID, ProgrammeID, ChannelID, Device, Mode, Occurrence string
	Revision                                             int64
	Start, End                                           time.Time
	Original                                             dvr.Programme
	Key                                                  core.RatingKey
	EnforcementRating                                    string
	Uncertain                                            bool
}

func (m reminderMark) expires() time.Time {
	if t := m.Start.Add(time.Minute); t.Before(m.End) {
		return t
	}
	return m.End
}

func readReminders(ctx context.Context, db *sql.DB, viewer int64) (reminderState, error) {
	state := reminderState{preferences: frontend.LiveReminderPreferences{LeadMinutes: 5, Mode: "ask"}}
	rows, err := db.QueryContext(ctx, "SELECT id,revision,data FROM livetv_reminders WHERE viewer_id=? ORDER BY id", viewer)
	if err != nil {
		return state, err
	}
	defer rows.Close()
	state.marks = make(map[string]reminderMark)
	for rows.Next() {
		var id string
		var revision int64
		var data []byte
		if err := rows.Scan(&id, &revision, &data); err != nil {
			return state, err
		}
		if id == "" {
			state.revision = revision
			if err := json.Unmarshal(data, &state.preferences); err != nil {
				return state, err
			}
			continue
		}
		var m reminderMark
		if err := json.Unmarshal(data, &m); err != nil {
			return state, err
		}
		state.marks[id] = m
	}
	return state, rows.Err()
}

var errReminderConflict = errors.New("reminders changed")

// Perform guide and policy reads before taking the writer. A losing writer
// must reload the snapshot and revalidate its decision, including item revision.
func (s *reminderState) commit(ctx context.Context, db *sql.DB, viewer int64, remove []string, save ...reminderMark) error {
	return s.commitBefore(ctx, db, viewer, nil, time.Time{}, remove, save...)
}

// A writer may have waited behind another transaction past the last
// legal instant to set a mark or accept an answer.
func (s *reminderState) commitBefore(ctx context.Context, db *sql.DB, viewer int64, clock func() time.Time, deadline time.Time, remove []string, save ...reminderMark) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	prefs, err := json.Marshal(s.preferences)
	if err != nil {
		return err
	}
	data := string(prefs)
	var result sql.Result
	if s.revision == 0 || len(save) > 0 {
		// A purge waiting for the revision row could miss inserts made after
		// its PostgreSQL statement snapshot. Serialize inserts with membership.
		if err := store.LockViewerMembership(ctx, tx); err != nil {
			return err
		}
		var active bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM auth_users WHERE id=? AND active=1)", viewer).Scan(&active); err != nil {
			return err
		}
		if !active {
			return core.ErrUnauthorized
		}
	}
	if s.revision == 0 {
		result, err = tx.ExecContext(ctx, "INSERT INTO livetv_reminders VALUES(?,'',1,'',0,?) ON CONFLICT(viewer_id,id) DO NOTHING", viewer, data)
	} else {
		result, err = tx.ExecContext(ctx, "UPDATE livetv_reminders SET revision=revision+1,data=? WHERE viewer_id=? AND id='' AND revision=?", data, viewer, s.revision)
	}
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return errReminderConflict
	}
	if clock != nil && !clock().Before(deadline) {
		return errReminderConflict
	}
	for _, id := range remove {
		if id == "" {
			return errReminderConflict
		}
		if _, err = tx.ExecContext(ctx, "DELETE FROM livetv_reminders WHERE viewer_id=? AND id=?", viewer, id); err != nil {
			return err
		}
	}
	for i := range save {
		m := &save[i]
		if m.ID == "" {
			return errReminderConflict
		}
		m.Revision = s.revision + 1
		b, err := json.Marshal(m)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO livetv_reminders VALUES(?,?,?,?,?,?)
 ON CONFLICT(viewer_id,id) DO UPDATE SET revision=excluded.revision, channel_id=excluded.channel_id, expires_ms=excluded.expires_ms,data=excluded.data`, viewer, m.ID, m.Revision, m.ChannelID, m.expires().UnixMilli(), string(b)); err != nil {
			return err
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	s.revision++
	for _, id := range remove {
		delete(s.marks, id)
	}
	for _, m := range save {
		s.marks[m.ID] = m
	}
	return nil
}

// A new warning time invalidates outstanding answers. A new default mode
// never changes the device or mode chosen for an existing mark.
func (s *reminderState) patch(ctx context.Context, db *sql.DB, viewer int64, lead int, mode string) error {
	var changed []reminderMark
	if lead != 0 && lead != s.preferences.LeadMinutes {
		s.preferences.LeadMinutes = lead
		for _, m := range s.marks {
			changed = append(changed, m)
		}
	}
	if mode != "" {
		s.preferences.Mode = mode
	}
	return s.commit(ctx, db, viewer, nil, changed...)
}
