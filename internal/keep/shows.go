package keep

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strconv"

	"github.com/braedonsaunders/ether/internal/store"
)

// An episode a show keeps is an ordinary kept title with the reason monitor,
// whose source is the show's keep. While that is its only reason it is not
// listed: it has no row in the kept list, and what it warns of is told under
// its show. Whether it is listed is read from its reasons each time, never
// stored. A person who keeps it too, before or after, has it on the list as
// any other title.

const (
	everHeldStep    = 32
	showReasonsStep = 33
)

func init() {
	// ever_held is 1 once a copy was bound, and stays so while the title is
	// kept: an unbind leaves nothing else that tells a lost copy from one
	// there never was. On a row from before the step it can be 0 while a copy
	// is bound: whoever asks takes hold_id for a yes as well. It has a step of
	// its own: one with an index in it counts as done only once that is built.
	store.Register("keep", everHeldStep, `ALTER TABLE keep_bindings ADD COLUMN ever_held INTEGER NOT NULL DEFAULT 0;`)
	// A show's episodes, and what is listed in keep order.
	store.Register("keep", showReasonsStep, `
CREATE INDEX keep_reasons_show ON keep_reasons(source,keep_id) WHERE reason='monitor';
CREATE INDEX keep_reasons_listed ON keep_reasons(keep_id) WHERE reason<>'monitor';
`)
}

// ReasonMonitor keeps an episode because its show does.
const ReasonMonitor = "monitor"

// Listed reports whether a title with these reasons is on the kept list.
func Listed(reasons []Reason) bool {
	return slices.ContainsFunc(reasons, func(r Reason) bool { return r.Reason != ReasonMonitor })
}

// ShowOf is the keep of the show that keeps a title with these reasons; 0
// if none does.
func ShowOf(reasons []Reason) int64 {
	for _, r := range reasons {
		if r.Reason == ReasonMonitor {
			id, _ := strconv.ParseInt(r.Source, 10, 64)
			return id
		}
	}
	return 0
}

// listedSQL is Listed for the keep an expression names.
func listedSQL(keep string) string {
	return `EXISTS(SELECT 1 FROM keep_reasons WHERE keep_id=` + keep + ` AND reason<>'monitor')`
}

// showOnlySQL selects, of the reasons r, those of titles only a show keeps.
var showOnlySQL = `r.reason='monitor' AND NOT ` + listedSQL("r.keep_id")

// showEpisodesSQL reads the keeps a show (its keep's ID, as text) is a reason
// of.
const showEpisodesSQL = `SELECT keep_id FROM keep_reasons WHERE reason='monitor' AND source=?`

// anyShowEpisodeSQL is whether any show keeps an episode.
const anyShowEpisodeSQL = `SELECT EXISTS(SELECT 1 FROM keep_reasons WHERE reason='monitor')`

// showOnly reports whether keep id has a show's reason and no other.
func (s *Store) showOnly(ctx context.Context, id int64) (yes bool, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM keep_reasons r WHERE r.keep_id=? AND `+showOnlySQL+`)`, id).Scan(&yes)
	return yes, err
}

// listedPageSQL reads the listed keeps after one, from the reasons that list
// them: a show's episodes in between cost nothing once their index is built.
// SQLite keeps the order of a CROSS JOIN, and would take the primary key.
func listedPageSQL(d store.Dialect, built bool) string {
	from := `keep_reasons r`
	if d == store.SQLite && built {
		from += ` INDEXED BY keep_reasons_listed`
	}
	return `SELECT DISTINCT r.keep_id FROM ` + from + ` CROSS JOIN keep_titles k
 WHERE r.reason<>'monitor' AND r.keep_id>? AND k.id=r.keep_id AND k.scope='title' ORDER BY r.keep_id LIMIT ?`
}

// readListed is readPage for the listed titles alone.
func (s *Store) readListed(ctx context.Context, p *Page, after int64, n int, e Evidence) error {
	if err := s.pageReady(ctx); err != nil {
		return err
	}
	built, err := s.applied(ctx, "keep", showReasonsStep)
	if err != nil {
		return err
	}
	var ids []int64
	if err := s.each(ctx, listedPageSQL(store.DialectOf(s.pool), built), func(rows *sql.Rows) error {
		var id int64
		err := rows.Scan(&id)
		ids = append(ids, id)
		return err
	}, after, n); err != nil {
		return err
	}
	return s.readKeeps(ctx, p, ids, e)
}

// takeUp follows a person's press on a title only its show kept, in its
// transaction: the title is listed now, and searched for if it never had a
// copy and nothing is at work on it; a season's job for it becomes the
// person's (takeOver). As a Search it never replaces a pick, waiting or failed:
// ClearPick does. One that has a copy, or lost it, gets no job from a press, as
// any other title.
func (s *Store) takeUp(ctx context.Context, tx *sql.Tx, k Keep, batch string) error {
	in := s.WithTx(tx)
	in.quiet = true // the press is one change
	once, err := in.applied(ctx, "keep", everHeldStep)
	if err != nil {
		return err
	}
	never := `hold_id IS NULL`
	if once {
		never += ` AND ever_held=0`
	}
	var held bool
	if err := tx.QueryRowContext(ctx, `SELECT NOT EXISTS(SELECT 1 FROM keep_bindings WHERE keep_id=? AND title_key=? AND `+never+`)`, k.ID, k.TitleKey).Scan(&held); err != nil {
		return err
	}
	if !held && batch != "" {
		if _, picked, err := in.latestPick(ctx, k.ID, k.TitleKey); err != nil || picked {
			return errors.Join(err, s.evidence(ctx, tx, EvidenceKeep(k.ID)))
		}
		j, err := activeJob(ctx, tx, k.ID, k.TitleKey)
		switch {
		case err == nil && j.Kind == JobSeason:
			err = in.takeOver(ctx, tx, j, batch)
		case err == nil || errors.Is(err, ErrNotFound):
			_, err = in.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd, Batch: batch})
		}
		if err != nil {
			return err
		}
	}
	return s.evidence(ctx, tx, EvidenceKeep(k.ID))
}

// leaveToShow follows the last person's Unkeep of a title its show still
// keeps, in its transaction: the title leaves the list, and whatever was
// started for people ends, a search or a pick, at work or failed, with what it
// warned of. A season's job goes on, for it was the show's, and so does one that
// puts a lost copy back, which nobody pressed for. What an open add of a
// person's brings stays on the account, tied to nothing, as after an Unkeep.
func (s *Store) leaveToShow(ctx context.Context, tx *sql.Tx, id int64) error {
	if err := s.WithTx(tx).dropJobs(ctx, `keep_id=? AND kind NOT IN ('`+string(JobSeason)+`','`+string(JobPutBack)+`')`, id); err != nil {
		return err
	}
	return s.evidence(ctx, tx, EvidenceKeep(id))
}

// dropJobs ends, of the jobs where selects, those at work and those that failed
// last, with what they warn of.
func (s *Store) dropJobs(ctx context.Context, where string, args ...any) error {
	jobs, err := s.lockIDs(ctx, `SELECT id FROM keep_jobs WHERE `+where+` AND (status IN ('queued','running','waiting') OR status='failed' AND id=(SELECT MAX(m.id) FROM keep_jobs m WHERE m.keep_id=keep_jobs.keep_id))`, args...)
	if err != nil {
		return err
	}
	if _, err := s.byIDs(ctx, cancelActive+` WHERE id`, jobs); err != nil {
		return err
	}
	return s.refreshJobs(ctx, jobs)
}
