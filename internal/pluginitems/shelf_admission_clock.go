package pluginitems

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type shelfWatermark struct {
	movieSQL            string
	cutoff, now, window int64
	upcoming            bool
}

func shelfReleaseWatermark(rank TitleRankPolicy) shelfWatermark {
	if !rank.Viewer.DigitalOnly || len(rank.LevelTypes[core.TypeMovie]) == 0 {
		return shelfWatermark{}
	}
	levels := rank.LevelTypes[core.TypeMovie]
	movie := "1=1"
	if len(levels) != 1 || levels[0] != "" {
		names := make([]string, len(levels))
		for i, level := range levels {
			names[i] = sqlString(level)
		}
		movie = "i.level IN (" + strings.Join(names, ",") + ")"
	}
	window := rank.Viewer.Now - rank.Viewer.ReleaseCutoff
	// The catalogue rounds a fractional cutoff up to the next second.
	// Preserve the stable window length in the hash.
	if window%60 == 59 {
		window++
	}
	return shelfWatermark{movie, rank.Viewer.ReleaseCutoff, rank.Viewer.Now, window, rank.Viewer.AllowUpcoming}
}

func nextShelfAdmissionTransition(ctx context.Context, tx *sql.Tx, lib core.LibraryID, hash string, w shelfWatermark) error {
	if w.movieSQL == "" {
		return nil
	}
	var arms []string
	var args []any
	for _, table := range []string{"plugin_shelf_admission", shelfCollectionAdmissionTable} {
		first := "(SELECT released FROM " + table + " WHERE library_id=? AND policy_hash=? AND movie=1 AND released"
		arms = append(arms, "SELECT "+first+">=? ORDER BY released LIMIT 1)+? AS at")
		args = append(args, lib, hash, w.cutoff, w.window+1)
		if w.upcoming {
			arms = append(arms, "SELECT "+first+">? ORDER BY released LIMIT 1)")
			args = append(args, lib, hash, w.now)
		}
	}
	query := "SELECT MIN(at) FROM (" + strings.Join(arms, " UNION ALL ") + ") boundaries"
	var at sql.NullInt64
	if err := tx.QueryRowContext(ctx, query, args...).Scan(&at); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE plugin_shelf_admission_policy SET next_transition_at=?
		WHERE library_id=? AND policy_hash=?`, at.Int64, lib, hash)
	return err
}

func (s *Service) runShelfAdmissionClock() {
	defer close(s.shelfClockDone)
	ctx := s.bgCtx
	for ctx.Err() == nil {
		var next int64
		if s.leader() {
			err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MIN(next_transition_at),0)
				FROM plugin_shelf_admission_policy WHERE next_transition_at>0`).Scan(&next)
			if err == nil && next > 0 && next <= s.Now().Unix() {
				if err := s.advanceShelfAdmissionClock(ctx); err == nil {
					continue
				} else if ctx.Err() == nil {
					s.log.Warn("advance plugin release shelf", "err", err)
				}
				next = 0
			}
		}
		// Check for publications from other database nodes as well as
		// sleeping until the earliest published transition.
		delay := 30 * time.Second
		if next > 0 {
			delay = min(delay, max(time.Second, time.Unix(next, 0).Sub(s.Now())))
		}
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
		case <-s.shelfClockWake:
		}
		timer.Stop()
	}
}

func (s *Service) wakeShelfAdmissionClock() {
	select {
	case s.shelfClockWake <- struct{}{}:
	default:
	}
}

func (s *Service) advanceShelfAdmissionClock(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	at := s.Now()
	var lib core.LibraryID
	var hash string
	err = tx.QueryRowContext(ctx, `SELECT library_id,policy_hash FROM plugin_shelf_admission_policy
		WHERE next_transition_at>0 AND next_transition_at<=? ORDER BY next_transition_at LIMIT 1`, at.Unix()).Scan(&lib, &hash)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	if err := lockShelfLibrary(ctx, tx, store.DialectOf(s.db), lib); err != nil {
		return err
	}
	var w shelfWatermark
	err = tx.QueryRowContext(ctx, `SELECT movie_sql,cutoff_ts,now_ts,window_seconds,allow_upcoming
		FROM plugin_shelf_admission_policy WHERE library_id=? AND policy_hash=? AND next_transition_at>0 AND next_transition_at<=?`,
		lib, hash, at.Unix()).Scan(&w.movieSQL, &w.cutoff, &w.now, &w.window, &w.upcoming)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	cutoff := at.Unix() - w.window
	if at.Nanosecond() != 0 {
		cutoff++
	}
	shift := func(low, high int64, inclusiveLow bool) error {
		if high <= low {
			return nil
		}
		bounds := "released>? AND released<=?"
		if inclusiveLow {
			bounds = "released>=? AND released<?"
		}
		for _, table := range []string{"plugin_shelf_admission", shelfCollectionAdmissionTable, "plugin_shelf_admission_facet"} {
			if _, err := tx.ExecContext(ctx, "UPDATE "+table+` SET visible=CASE WHEN released<?
				OR (CAST(? AS INTEGER)=1 AND released>?) THEN 1 ELSE 0 END
				WHERE library_id=? AND policy_hash=? AND movie=1 AND `+bounds,
				cutoff, store.BoolInt(w.upcoming), at.Unix(), lib, hash, low, high); err != nil {
				return err
			}
		}
		return nil
	}
	if err := shift(w.cutoff, cutoff, true); err != nil {
		return err
	}
	if w.upcoming {
		if err := shift(w.now, at.Unix(), false); err != nil {
			return err
		}
	}
	w.cutoff, w.now = cutoff, at.Unix()
	if _, err := tx.ExecContext(ctx, "UPDATE plugin_shelf_admission_policy SET cutoff_ts=?,now_ts=? WHERE library_id=? AND policy_hash=?",
		w.cutoff, w.now, lib, hash); err != nil {
		return err
	}
	if err := nextShelfAdmissionTransition(ctx, tx, lib, hash, w); err != nil {
		return err
	}
	return tx.Commit()
}
