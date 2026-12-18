package pluginitems

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const shelfRecordingAdmissionDDL = `
CREATE TABLE plugin_shelf_admission_recording_viewer (
	viewer_id BIGINT NOT NULL, library_id BIGINT NOT NULL, view_id BIGINT NOT NULL, policy_hash TEXT NOT NULL,
	PRIMARY KEY(viewer_id,view_id)
);
CREATE INDEX plugin_shelf_admission_recording_policy ON plugin_shelf_admission_recording_viewer(library_id,policy_hash);
`

func init() {
	store.RegisterAfter("pluginitems", "state_recording_prefs")
	store.RegisterLocalTable("plugin_shelf_admission_recording_viewer")
	store.RegisterRecordingShelfWrite(func(ctx context.Context, tx *sql.Tx, d store.Dialect, viewer int64, changed map[int64][]core.RatingKey) error {
		var libraries []core.LibraryID
		var keys []core.RatingKey
		for library, affected := range changed {
			if len(affected) != 0 {
				libraries = append(libraries, core.LibraryID(library))
				keys = append(keys, affected...)
			}
		}
		if len(libraries) == 0 {
			return nil
		}
		if err := markShelfAdmissionKeys(ctx, tx, d, keys); err != nil {
			return err
		}
		if err := maintainShelfAdmissions(ctx, tx, d, libraries...); err != nil {
			return err
		}
		for _, library := range libraries {
			if err := publishShelfRecordingAdmission(ctx, tx, d, viewer, library); err != nil {
				return err
			}
		}
		return nil
	})
}

func shelfRecordingPredicate(key string) string {
	return "NOT EXISTS (SELECT 1 FROM state_recording_hidden h WHERE h.user_id=? AND h.item_key=" + key + ")"
}

func withShelfRecordingAdmission(p shelfAdmissionProgram, viewer int64) shelfAdmissionProgram {
	p.where = "(" + p.where + ") AND " + shelfRecordingPredicate(pluginRatingKeySQL("i.seq"))
	p.args = append(append([]any(nil), p.args...), viewer)
	return digestShelfAdmission(p)
}

// Only viewers with an actual recording preference need an individual
// profile. Everyone else continues to share the base admission generation.
func publishShelfRecordingAdmission(ctx context.Context, tx *sql.Tx, d store.Dialect, viewer int64, library core.LibraryID) error {
	var hidden bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM state_recording_hidden WHERE user_id=? AND library_id=?)",
		viewer, library).Scan(&hidden); err != nil {
		return err
	}
	if !hidden {
		if _, err := tx.ExecContext(ctx, "DELETE FROM plugin_shelf_admission_recording_viewer WHERE viewer_id=? AND library_id=?", viewer, library); err != nil {
			return err
		}
		return pruneShelfAdmissionRows(ctx, tx, library)
	}
	rows, err := tx.QueryContext(ctx, `SELECT v.view_id,p.policy_hash,p.predicate,p.arguments,p.movie_sql,p.cutoff_ts,p.now_ts,p.window_seconds,p.allow_upcoming FROM plugin_shelf_admission_policy p
		JOIN plugin_shelf_admission_viewer v ON v.library_id=p.library_id AND v.policy_hash=p.policy_hash
		WHERE v.viewer_id=? AND v.library_id=?`, viewer, library)
	if err != nil {
		return err
	}
	type scopedProgram struct {
		view core.LibraryID
		shelfAdmissionProgram
	}
	var programs []scopedProgram
	for rows.Next() {
		var p scopedProgram
		if err := rows.Scan(&p.view, &p.hash, &p.where, &p.encoded, &p.watermark.movieSQL, &p.watermark.cutoff, &p.watermark.now, &p.watermark.window, &p.watermark.upcoming); err != nil {
			rows.Close()
			return err
		}
		programs = append(programs, p)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, base := range programs {
		if err := decodeShelfAdmissionArgs(&base.shelfAdmissionProgram); err != nil {
			return err
		}
		p := withShelfRecordingAdmission(base.shelfAdmissionProgram, viewer)
		if err := ensureShelfAdmissionProgram(ctx, tx, d, library, p); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO plugin_shelf_admission_recording_viewer VALUES(?,?,?,?)
			ON CONFLICT(viewer_id,view_id) DO UPDATE SET policy_hash=excluded.policy_hash,library_id=excluded.library_id`, viewer, library, base.view, p.hash); err != nil {
			return err
		}
	}
	return pruneShelfAdmissionRows(ctx, tx, library)
}
