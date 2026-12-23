package keep

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// People come first. A job has the rank of its title (jobRankSQL): 0 when a person wants the
// title, or a show it belongs to, and 1 when only lists do. The leader does all
// due jobs of rank 0 before those of rank 1, and looks for new ones between two of
// these (WalkDueJobs).

// maxNoRelease is the longest wait of a title only lists want that has no
// release.
const maxNoRelease = 72 * time.Hour

// NoReleaseWait is how long a title waits after a search that found no release:
// six hours. For one that only lists want the wait doubles with every such search
// in a row, up to maxNoRelease. since is when the first of them ended.
func NoReleaseWait(listOnly bool, since, now time.Time) time.Duration {
	wait := 6 * time.Hour
	if !listOnly || since.IsZero() {
		return wait
	}
	for spent := wait; wait < maxNoRelease && now.Sub(since) >= spent; spent += wait {
		wait = min(2*wait, maxNoRelease)
	}
	return wait
}

// wantedBySQL is whether a reason of the keep that an expression names, or of a
// show that keeps it, is one of the kinds. Whether it is a live one does not matter:
// nothing is done for a title that has none.
func wantedBySQL(keep, kinds string) string {
	return `EXISTS(SELECT 1 FROM keep_reasons w WHERE w.keep_id=` + keep + ` AND (w.reason IN (` + kinds + `)
 OR EXISTS(SELECT 1 FROM keep_reasons v WHERE v.keep_id=CASE WHEN w.reason='monitor' THEN CAST(w.source AS BIGINT) END AND v.reason IN (` + kinds + `))))`
}

// rankSQL is the rank of the keep that an expression names, from its reasons.
func rankSQL(keep string) string {
	return `CASE WHEN ` + wantedBySQL(keep, `'`+ReasonList+`'`) + ` AND NOT ` + wantedBySQL(keep, `'`+ReasonOwner+`','`+ReasonRequest+`'`) + ` THEN 1 ELSE 0 END`
}

// jobRankSQL is the rank of a job: that of its title, but one that puts a lost
// copy back, which nobody pressed for, is never before what people wait for.
var jobRankSQL = `CASE WHEN keep_jobs.kind='` + string(JobPutBack) + `' THEN 1 ELSE ` + rankSQL("keep_jobs.keep_id") + ` END`

// ListOnly reports whether only lists want the title of keep id. Its rank then is
// 1, that of every other 0.
func (s *Store) ListOnly(ctx context.Context, id int64) (bool, error) {
	if ok, err := s.applied(ctx, "keep", listStep); err != nil || !ok {
		return false, err
	}
	var rank int
	err := s.db.QueryRowContext(ctx, `SELECT `+rankSQL("CAST(? AS BIGINT)"), id, id).Scan(&rank)
	return rank == 1, err
}

// rerank gives the active jobs of the keeps where selects (a condition on
// keep_id) the rank their titles have now. It follows every change of reasons, in
// its transaction, which has the titles, or the show, locked. A title that a
// person wants from now on is due at once if it waits for its next search; one
// that waits for an add, an account, a file selection or a source's own time
// goes on as it was. A job at work keeps its lease. up reports whether some job
// is a person's now that was not before, which is a change to notify of.
func (s *Store) rerank(ctx context.Context, where string, args ...any) (up bool, err error) {
	if ok, err := s.applied(ctx, "keep", listStep); err != nil || !ok {
		return false, err
	}
	moved := map[bool][]int64{}
	if err := s.each(ctx, `SELECT id,rank FROM keep_jobs WHERE status IN ('queued','running','waiting') AND rank<>`+jobRankSQL+` AND `+where+` ORDER BY id`+store.ForUpdate(store.DialectOf(s.pool)), func(rows *sql.Rows) error {
		var id int64
		var rank int
		err := rows.Scan(&id, &rank)
		moved[rank > 0] = append(moved[rank > 0], id)
		return err
	}, args...); err != nil {
		return false, err
	}
	for toPerson, ids := range moved {
		for part := range slices.Chunk(ids, 256) {
			if _, err := s.db.ExecContext(ctx, fmt.Sprintf(`UPDATE keep_jobs SET rank=%d WHERE id IN (`, store.BoolInt(!toPerson))+marks(len(part))+`)`, anys(part)...); err != nil {
				return false, err
			}
			if !toPerson {
				continue
			}
			at, err := s.DatabaseTime(ctx)
			if err != nil {
				return false, err
			}
			if _, err := s.db.ExecContext(ctx, hurrySQL+` AND id IN (`+marks(len(part))+`)`, append([]any{ms(at)}, anys(part)...)...); err != nil {
				return false, err
			}
		}
	}
	return len(moved[true]) > 0, nil
}

// hurrySQL ends the wait for the next search, and with it the count of those
// before (NoReleaseWait).
const hurrySQL = `UPDATE keep_jobs SET wait_until=0,waiting_since=0,due_at=retry_at,revision=revision+1,updated_at=?
 WHERE status='waiting' AND park='' AND outcome='no-release'`

// rerankKeep is rerank after a reason of a keep came or went: for a show, of the
// episodes it keeps.
func (s *Store) rerankKeep(ctx context.Context, id int64, scope Scope) (up bool, err error) {
	if scope == ScopeShow {
		return s.rerank(ctx, `keep_id IN (`+showEpisodesSQL+`)`, showReason(id).Source)
	}
	return s.rerank(ctx, `keep_id=?`, id)
}
