package availability

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	// longestPause is the longest pause after a check. Beyond it a copy only rests.
	longestPause = 24 * time.Hour
	restedByKey  = "availability_rule:rested_by"
)

// restFor keeps a copy that was checked within the longest pause to an hour, so that a
// longer rest never looks like the pause after a check.
func (q queued) restFor(rest time.Duration, now time.Time) time.Duration {
	if q.lastAttempt > now.Add(-longestPause).Unix() {
		return min(rest, time.Hour)
	}
	return rest
}

// checkNeeds are the settings that say which copies need a check and aren't in the stamp:
// there they would make every check that is stored count as old.
func checkNeeds(c config.Availability) string {
	return hashSettings("check-needs-v1", c.Verify, c.Checks, c.ModeFor(hiddenMovies), c.ModeFor(hiddenShows),
		c.DisableMovieEvidenceGate, c.MovieEvidenceDays, c.DigitalDateEvidence, c.HomeReleaseOffsetDays)
}

// wakeRested makes the resting copies due when one of those settings has changed, also
// while Ether was off. The pauses after checks stay: they protect the providers. The new
// settings are noted last, so a wake that was cut short begins again.
func (s *Service) wakeRested(ctx context.Context, cfg config.Availability) error {
	needs := checkNeeds(cfg)
	if s.restedBy == needs {
		return nil
	}
	seen := s.restedBy
	if s.hasCatalogTitles {
		if err := s.db.QueryRowContext(ctx, `SELECT v FROM catalog_meta WHERE k=?`, restedByKey).Scan(&seen); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	if seen != "" && seen != needs {
		for more := true; more; {
			started := time.Now()
			var err error
			if more, err = s.wakePiece(ctx); err != nil {
				return err
			}
			if more {
				if err := restAfter(ctx, started); err != nil {
					return err
				}
			}
		}
	}
	if s.hasCatalogTitles && seen != needs {
		if _, err := s.db.ExecContext(ctx, `INSERT INTO catalog_meta(k,v) VALUES(?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, restedByKey, needs); err != nil {
			return err
		}
	}
	s.restedBy = needs
	return nil
}

// wakePiece makes the next resting copies due, and tells whether there may be more. They
// leave the part of the queue it reads.
func (s *Service) wakePiece(ctx context.Context) (more bool, err error) {
	now, lock := s.now(), ""
	if store.DialectOf(s.db) == store.Postgres {
		lock = " FOR UPDATE"
	}
	res, err := s.db.ExecContext(ctx, `WITH piece AS MATERIALIZED (SELECT id,rating_key,source_id FROM availability_releases
 WHERE next_check>? AND next_check>last_attempt_at+? ORDER BY next_check LIMIT ?`+lock+`)
UPDATE availability_releases SET next_check=? WHERE (id,rating_key,source_id) IN (SELECT id,rating_key,source_id FROM piece)`,
		now.Add(time.Hour).Unix(), int64(longestPause/time.Second), stampPiece, now.Unix())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == stampPiece, err
}
