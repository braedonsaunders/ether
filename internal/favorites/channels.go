package favorites

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("favorites_plex_channels", 1, `CREATE TABLE favorites_plex_channels (
		viewer_id BIGINT NOT NULL, channel_id TEXT NOT NULL,
		PRIMARY KEY(viewer_id,channel_id)
	);`)
	store.RegisterViewerTable("favorites_plex_channels", "favorites_plex_channels", "viewer_id", store.ViewerMergeMove, "channel_id")
}

// ChannelIDs reads membership for a known viewer. Callers must recheck
// channel admission before projecting a channel on any surface.
func ChannelIDs(ctx context.Context, db *sql.DB, viewerID int64, limit int) ([]string, error) {
	query := `SELECT subject_id FROM favorites_items WHERE viewer_id=? AND kind='channel' ORDER BY subject_id`
	args := []any{viewerID}
	if limit > 0 {
		query += " LIMIT ?"
		args = append(args, limit)
	}
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// choseChannels is beside a viewer's KindChannel among favorites_kind_revisions once they
// have changed their list here themselves.
const choseChannels Kind = "channel-own"

// channelChoice is whether they have. Version 0.4.2 didn't note it: there it is a star that
// isn't from Plex, one from Plex that was taken away here, or a list that was changed and
// has none of either.
const channelChoice = `SELECT EXISTS(SELECT 1 FROM favorites_kind_revisions WHERE viewer_id=?1 AND kind='channel-own')
	OR EXISTS(SELECT 1 FROM favorites_items i WHERE i.viewer_id=?1 AND i.kind='channel'
		AND NOT EXISTS(SELECT 1 FROM favorites_plex_channels p WHERE p.viewer_id=i.viewer_id AND p.channel_id=i.subject_id))
	OR EXISTS(SELECT 1 FROM favorites_plex_channels p WHERE p.viewer_id=?1
		AND NOT EXISTS(SELECT 1 FROM favorites_items i WHERE i.viewer_id=p.viewer_id AND i.kind='channel' AND i.subject_id=p.channel_id))
	OR EXISTS(SELECT 1 FROM favorites_kind_revisions WHERE viewer_id=?1 AND kind='channel')
		AND NOT EXISTS(SELECT 1 FROM favorites_plex_channels WHERE viewer_id=?1)
		AND NOT EXISTS(SELECT 1 FROM favorites_items WHERE viewer_id=?1 AND kind='channel')`

func channelsChosen(ctx context.Context, db store.Querier, viewerID int64) (chosen bool, err error) {
	err = db.QueryRowContext(ctx, channelChoice, viewerID).Scan(&chosen)
	return chosen, err
}

// EveryChannel is every channel that some viewer has in their list, read at once.
func EveryChannel(ctx context.Context, db *sql.DB) ([]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT DISTINCT subject_id FROM favorites_items WHERE kind='channel'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// ChannelList is a viewer's list of channels, with what they changed and what isn't stored
// yet. Until they have changed it themselves it has the owner's marks. A star that came from
// their Plex account is no change of theirs, and stands beside the marks.
func ChannelList(ctx context.Context, db *sql.DB, lists core.WaitingLists, viewerID int64, marks func() ([]string, error)) ([]string, error) {
	var waiting map[string]core.ListChange
	if lists != nil {
		waiting = lists.WaitingList(viewerID, core.FavoritesList)
	}
	// Asked before the list is read: a first change stored in between is in both then.
	chosen, err := channelsChosen(ctx, db, viewerID)
	if err != nil {
		return nil, err
	}
	ids, err := ChannelIDs(ctx, db, viewerID, 0)
	if err != nil {
		return nil, err
	}
	if !chosen {
		marked, err := marks()
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			if !slices.Contains(marked, id) {
				marked = append(marked, id)
			}
		}
		ids = marked
	}
	if len(waiting) == 0 {
		return ids, nil
	}
	entries := make([]Entry, len(ids))
	for i, id := range ids {
		entries[i] = Entry{Subject: Subject{KindChannel, id}}
	}
	ids = ids[:0:0]
	for _, entry := range withWaiting(waiting, KindChannel, entries) {
		ids = append(ids, entry.Subject.ID)
	}
	return ids, nil
}

// marksNote is what is noted with a change of a channel by somebody who has made none yet:
// the owner's marks that they saw. They become the viewer's own with it (adoptMarks), when
// it is stored, for one star more or less mustn't take the others away.
func (s *Service) marksNote(ctx context.Context, viewer *core.User) (note string, marks []string, err error) {
	if s.o.OwnerChannels == nil {
		return "", nil, nil
	}
	if chosen, err := channelsChosen(ctx, s.o.DB, viewer.ID); err != nil || chosen {
		return "", nil, err
	}
	if marks, err = s.o.OwnerChannels(ctx, viewer); err != nil || len(marks) == 0 {
		return "", nil, err
	}
	body, err := json.Marshal(marks)
	return string(body), marks, err
}

// adoptMarks stores them, in the transaction of the change and before it, and notes that the
// list is the viewer's own from now on. Whoever reads a list asks again which channels are
// open to them, so one that is closed just now stays in it.
func adoptMarks(ctx context.Context, tx *sql.Tx, viewerID int64, note string, now time.Time) error {
	if note != "" {
		if chosen, err := channelsChosen(ctx, tx, viewerID); err != nil {
			return err
		} else if !chosen {
			var marks []string
			if err := json.Unmarshal([]byte(note), &marks); err != nil {
				return err
			}
			for _, id := range marks {
				if !valid(Subject{Kind: KindChannel, ID: id}) {
					continue
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO favorites_items(viewer_id,kind,subject_id,added_at)
					VALUES(?,'channel',?,?) ON CONFLICT(viewer_id,kind,subject_id) DO NOTHING`, viewerID, id, now.UnixNano()); err != nil {
					return err
				}
			}
		}
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO favorites_kind_revisions(viewer_id,kind,updated_at) VALUES(?,?,?)
		ON CONFLICT(viewer_id,kind) DO NOTHING`, viewerID, string(choseChannels), now.UnixNano())
	return err
}

// SyncPlexChannels applies changes since this viewer's last Plex snapshot.
// Local changes survive an identical snapshot. The snapshot and effective
// stars commit together under the same viewer lock as other favorite writers.
func (s *Service) SyncPlexChannels(ctx context.Context, viewer *core.User, ids []string) error {
	if viewer == nil || viewer.ID <= 0 {
		return ErrForbidden
	}
	active, err := s.o.Active(ctx, viewer.ID)
	if err != nil || active == nil || active.ID != viewer.ID {
		return ErrForbidden
	}
	if err := s.storeWaiting(ctx, viewer.ID); err != nil {
		return err
	}
	desired := make(map[string]bool, len(ids))
	for _, id := range ids {
		if valid(Subject{Kind: KindChannel, ID: id}) {
			desired[id] = true
		}
	}
	tx, err := s.o.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := store.LockKey(ctx, store.DialectOf(s.o.DB), tx, fmt.Sprintf("favorites:viewer:%d", viewer.ID)); err != nil {
		return err
	}
	chosen, err := channelsChosen(ctx, tx, viewer.ID)
	if err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT channel_id FROM favorites_plex_channels WHERE viewer_id=? ORDER BY channel_id`, viewer.ID)
	if err != nil {
		return err
	}
	var removed []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		if desired[id] {
			delete(desired, id)
		} else {
			removed = append(removed, id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	var changed []string
	now := s.o.Now()
	for _, id := range removed {
		if _, err := tx.ExecContext(ctx, `DELETE FROM favorites_plex_channels WHERE viewer_id=? AND channel_id=?`, viewer.ID, id); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `DELETE FROM favorites_items WHERE viewer_id=? AND kind='channel' AND subject_id=?`, viewer.ID, id)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err == nil && n > 0 {
			changed = append(changed, id)
		}
	}
	var added []string
	for id := range desired {
		added = append(added, id)
	}
	slices.Sort(added)
	for _, id := range added {
		if _, err := tx.ExecContext(ctx, `INSERT INTO favorites_plex_channels(viewer_id,channel_id) VALUES(?,?)`, viewer.ID, id); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `INSERT INTO favorites_items(viewer_id,kind,subject_id,added_at)
			VALUES(?,'channel',?,?) ON CONFLICT(viewer_id,kind,subject_id) DO NOTHING`, viewer.ID, id, now.UnixNano())
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err == nil && n > 0 {
			changed = append(changed, id)
		}
	}
	if len(changed) != 0 {
		if err := advanceRevision(ctx, tx, viewer.ID, KindChannel, now); err != nil {
			return err
		}
	}
	if !chosen {
		// Their last star at Plex has gone. It wasn't given here, and that is no choice either.
		if _, err := tx.ExecContext(ctx, `DELETE FROM favorites_kind_revisions WHERE viewer_id=?1 AND kind='channel'
			AND NOT EXISTS(SELECT 1 FROM favorites_plex_channels WHERE viewer_id=?1)`, viewer.ID); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if len(changed) != 0 {
		s.gen.Add(1)
		for _, id := range changed {
			s.o.Changed(ctx, viewer.ID, Subject{Kind: KindChannel, ID: id})
		}
	}
	return nil
}
