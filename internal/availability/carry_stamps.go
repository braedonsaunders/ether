package availability

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

const (
	stampPiece = 200                   // copies one short transaction moves
	stampRest  = 20 * time.Millisecond // least pause after it, or as long as it took

	stampSources = 10 * time.Minute // checks wait this long for an add-on after a start
)

// carryStamps gives the copies that 0.4.1 checked the stamp of today, once per
// server, so that they still count as checked. It has a mark of its own: a server
// that went to 0.4.2 or 0.4.3 before gets it too. A play finds its turn between two
// pieces, and one that was broken off goes on where it stopped. It reports whether
// checks may ask by stamp now.
func (s *Service) carryStamps(ctx context.Context) (bool, error) {
	if s.stampsCarried || s.feedUpgradeState() != FeedUpgradeComplete {
		return true, nil // before the update of the gate the checks go by 0.4.1's stamp
	}
	done, err := hasFeedUpgradeMarker(ctx, s.db, store.AvailabilityStampsVersion)
	if err != nil || done {
		s.stampsCarried = done
		return done, err
	}
	previous := legacySettingsPolicy(s.cfg())
	current := s.discoverySnapshot().policy
	if saved, err := s.savedStamp(ctx); err != nil || saved != current {
		// An add-on isn't there yet, or the settings are being changed: today's stamp
		// is another one then. The checks wait for it, but not for good.
		if s.stampsWait.IsZero() {
			s.stampsWait = s.now().Add(stampSources)
			s.log.Info("checks of saved releases wait for a source", "error", err)
		}
		return !s.now().Before(s.stampsWait), nil
	}
	// Home reads both stamps meanwhile.
	if _, err := s.db.ExecContext(ctx, `INSERT INTO availability_home_policy_aliases(current_policy,previous_policy) VALUES(?,?)
ON CONFLICT(current_policy) DO UPDATE SET previous_policy=excluded.previous_policy`, current, previous); err != nil {
		return false, err
	}
	// The second walk waits for what a play held during the first.
	for _, wait := range []bool{false, true} {
		for after, more := (copyKey{}), true; more; {
			started := time.Now()
			var n int64
			if after, n, more, err = s.carryPiece(ctx, previous, current, after, wait); err != nil {
				return false, err
			}
			if n == 0 {
				continue
			}
			if err := restAfter(ctx, started); err != nil {
				return false, err
			}
		}
	}
	// What the filters read holds for hours only. It is written anew from the copies.
	s.backfillConsoleEvidence(ctx)
	if _, err := s.db.ExecContext(ctx, `INSERT INTO availability_feed_generation_upgrades(version) VALUES(?) ON CONFLICT(version) DO NOTHING`, store.AvailabilityStampsVersion); err != nil {
		return false, err
	}
	s.stampsCarried = true
	return true, nil
}

// savedStamp is today's stamp by the settings and sources as they are saved.
func (s *Service) savedStamp(ctx context.Context) (string, error) {
	if s.d.SavedFeeds == nil {
		return s.discoverySnapshot().policy, nil
	}
	feeds, err := s.d.SavedFeeds(ctx)
	if err != nil {
		return "", err
	}
	_, current := gatesOf(s.cfg(), feeds)
	return current, nil
}

// checkInput is what a pass of checks goes by. Never by today's stamp before the copies
// have it, or each of them would be due again; the update can end within a cycle.
func (s *Service) checkInput(ctx context.Context) (discoverySnapshot, bool, error) {
	input := s.discoverySnapshot()
	if s.stampsCarried || !strings.HasPrefix(input.policy, store.AvailabilityPolicyPrefix) {
		return input, true, nil
	}
	if ok, err := s.carryStamps(ctx); !ok {
		return input, false, err
	}
	return s.discoverySnapshot(), true, nil
}

// copyKey is where a walk through the saved copies stands, by their key.
type copyKey struct {
	id     string
	title  int64
	source string
}

// carryPiece gives the next copies after a key their stamp: up to which key, how many had
// the previous one, and whether there are more behind them. It goes by the key, since no
// index leads from a stamp to its copies: to look for them from the beginning read all that
// were done before, with the writer held. It leaves out what is locked unless it may wait.
func (s *Service) carryPiece(ctx context.Context, previous, current string, after copyKey, wait bool) (copyKey, int64, bool, error) {
	// SQLite chooses by statistics that can be of another day, and then reads the whole
	// table for a piece.
	byKey := ""
	if store.DialectOf(s.db) == store.SQLite {
		byKey = " INDEXED BY sqlite_autoindex_availability_releases_1"
	}
	from := ` FROM availability_releases` + byKey + ` WHERE (id,rating_key,source_id)>(?,?,?)`
	var next copyKey
	var held bool
	err := s.db.QueryRowContext(ctx, `SELECT id,rating_key,source_id`+from+` ORDER BY id,rating_key,source_id LIMIT 1 OFFSET ?`,
		after.id, after.title, after.source, stampPiece-1).Scan(&next.id, &next.title, &next.source)
	more, piece, args := err == nil, from, []any{after.id, after.title, after.source}
	if more {
		piece += ` AND (id,rating_key,source_id)<=(?,?,?)`
		args = append(args, next.id, next.title, next.source)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return after, 0, false, err
	}
	piece += ` AND policy=?`
	args = append(args, previous)
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1`+piece+`)`, args...).Scan(&held); err != nil || !held {
		return next, 0, more, err
	}
	if store.DialectOf(s.db) == store.Postgres {
		if piece += " FOR UPDATE"; !wait {
			piece += " SKIP LOCKED"
		}
	}
	res, err := s.db.ExecContext(ctx, `WITH piece AS MATERIALIZED (SELECT id,rating_key,source_id`+piece+`)
UPDATE availability_releases SET policy=? WHERE (id,rating_key,source_id) IN (SELECT id,rating_key,source_id FROM piece)`, append(args, current)...)
	if err != nil {
		return after, 0, false, err
	}
	n, err := res.RowsAffected()
	return next, n, more, err
}

// restAfter leaves the database to others for as long as the piece took.
func restAfter(ctx context.Context, started time.Time) error {
	timer := time.NewTimer(max(stampRest, time.Since(started)))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
