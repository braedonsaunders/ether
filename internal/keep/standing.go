package keep

import (
	"context"
	"database/sql"
	"errors"
)

// Whether somebody wants a title is said by its reasons as they are stored: each is
// a wish, but one: ReasonLeft is that of a list that wants the title no more, and
// keeps what is held of it. An episode is wanted through its show in the same way.
//
// Whoever changes the reasons of a title compares its standing before and after
// (insertReason, removeReason, leave). When the last wish went, the title rests:
// what is under way for it ends as it does for one that nobody keeps, and what is
// held stays. When one came, the work begins as for a new keep.

// reasonSQL is whether a reason of the title whose first row an expression names, or of
// a show that keeps it, is one of the kinds.
func reasonSQL(title, kinds string) string {
	return `EXISTS(SELECT 1 FROM keep_reasons w WHERE w.keep_id=` + title + ` AND (w.reason IN (` + kinds + `)
 OR EXISTS(SELECT 1 FROM keep_reasons v WHERE v.keep_id=CASE WHEN w.reason='monitor' THEN CAST(w.source AS BIGINT) END AND v.reason IN (` + kinds + `))))`
}

const (
	peopleReasons = `'` + ReasonOwner + `','` + ReasonRequest + `'`
	listReasons   = `'` + ReasonList + `'`
)

// restsSQL is whether nothing wants the title of the keep that an expression names,
// and a list keeps what is held of it.
func restsSQL(keep string) string { return titleRestsSQL(titleSQL(keep)) }

// titleRestsSQL is restsSQL for a first row.
func titleRestsSQL(title string) string {
	return `(` + reasonSQL(title, `'`+ReasonLeft+`'`) + ` AND NOT ` + reasonSQL(title, peopleReasons+`,`+listReasons) + `)`
}

// standing is what keeps a title just now, asked by whichever of its rows.
type standing struct {
	any    bool // some reason
	own    bool // a wish of its own
	show   bool // a show, whatever that wants
	listed bool // Listed
	rests  bool // restsSQL
	stands bool // of the row itself: it stands for a version, and may have a copy
}

func (s *Store) standing(ctx context.Context, id int64) (st standing, err error) {
	return st, s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM keep_reasons WHERE keep_id=k.title),EXISTS(SELECT 1 FROM keep_reasons WHERE keep_id=k.title AND reason NOT IN ('monitor','`+ReasonLeft+`')),
 EXISTS(SELECT 1 FROM keep_reasons WHERE keep_id=k.title AND reason='monitor'),`+titleListedSQL("k.title")+`,`+titleRestsSQL("k.title")+`,k.has_version
 FROM (SELECT COALESCE(version_of,id) AS title,has_version FROM keep_titles WHERE id=?) k`, id).Scan(&st.any, &st.own, &st.show, &st.listed, &st.rests, &st.stands)
}

// leave makes the reason r of a list, the last wish for the keep k, which is locked,
// one that wants nothing.
func (s *Store) leave(ctx context.Context, k Keep, r Reason) error {
	if err := changed(s.db.ExecContext(ctx, `UPDATE keep_reasons SET reason=? WHERE keep_id=? AND reason=? AND source=?`, ReasonLeft, k.ID, ReasonList, r.Source)); err != nil {
		return err
	}
	s.tellList()
	if err := s.rest(ctx, k); err != nil {
		return err
	}
	return s.tellListed(ctx, r, EventListLeft, k.TitleKey)
}

// rest ends whatever is under way for a keep, which is locked and that nothing
// wants any more, with what it warns of, and has an open loss of it looked at: nothing
// puts that copy back now. For a show that is the work for all its episodes that nobody
// else wants; its pass ends those it does not hold. The policy it had is over
// (keepShow), and so is what an edit was still to take away.
func (s *Store) rest(ctx context.Context, k Keep) error {
	if k.Scope != ScopeShow {
		all, err := s.allRows(ctx, []int64{k.ID})
		if err != nil {
			return err
		}
		if err := s.dropJobs(ctx, `keep_id IN (`+marks(len(all))+`)`, anys(all)...); err != nil {
			return err
		}
		if err := s.refreshNeeds(ctx, ` WHERE b.keep_id IN (`+marks(len(all))+`)`, anys(all)...); err != nil {
			return err
		}
		s.touchKeep(k.ID)
		if err := s.lookAgain(ctx, all...); err != nil {
			return err
		}
		return s.evidence(ctx, s.db, EvidenceKeep(k.ID))
	}
	// The bindings are locked once, in their order: those that warn. What a job
	// says of one that rests is no warning, so ending it changes none of the others.
	of := showReason(k.ID).Source
	if _, err := s.endJobs(ctx, `keep_id IN (`+showRowsSQL+`) AND `+restsSQL("keep_jobs.keep_id"), of); err != nil {
		return err
	}
	if err := s.refreshNeeds(ctx, ` WHERE b.job_need<>'' AND b.keep_id IN (`+showRowsSQL+`)`, of); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE keep_titles SET narrowed='' WHERE id=? AND narrowed<>?`, k.ID, anew); err != nil {
		return err
	}
	if err := s.changeLosses(ctx, lossChange{where: `keep_id IN (` + showRowsSQL + `) AND ` + restsSQL("keep_losses.keep_id"), args: []any{of}}); err != nil {
		return err
	}
	if err := s.evidence(ctx, s.db, EvidenceShow(k.ID)); err != nil {
		return err
	}
	return s.showChanged(ctx, k.ID)
}

// takeUp follows a wish for a title that had none of its own, in its transaction:
// one that is new, that only its show kept, or that rested. It is searched for if
// it has no copy, and one that its show wants only if it never had one: the show
// sees to the others. A season's job for it becomes the person's (takeOver).
//
// As a Search it never replaces a pick of an episode, waiting or failed: ClearPick
// does. What a title that rested had to do is over, and is begun anew; but an add
// that is still open is followed by its own job. A first row that stands for no version
// has nothing begun for it, whoever wishes.
func (s *Store) takeUp(ctx context.Context, tx *sql.Tx, k Keep, batch string, was standing) error {
	in := s.WithTx(tx)
	in.quiet = true // the press is one change
	if !was.stands {
		batch = ""
	}
	if !was.any {
		if batch != "" {
			if _, err := in.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd, Batch: batch}); err != nil {
				return err
			}
		}
		return s.evidence(ctx, tx, EvidenceKeep(k.ID))
	}
	never := `hold_id IS NULL`
	if was.rests {
		open, err := in.TitleDispatches(ctx, k.ID, k.TitleKey)
		if err != nil {
			return err
		}
		if len(open) == 0 {
			if err := in.dropJobs(ctx, `keep_id=?`, k.ID); err != nil {
				return err
			}
		}
	} else if once, err := in.applied(ctx, "keep", everHeldStep); err != nil {
		return err
	} else if once {
		never += ` AND ever_held=0`
	}
	var missing bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM keep_bindings WHERE keep_id=? AND title_key=? AND `+never+`)`, k.ID, k.TitleKey).Scan(&missing); err != nil {
		return err
	}
	if missing && batch != "" {
		if _, picked, err := in.latestPick(ctx, k.ID, k.TitleKey); err != nil {
			return err
		} else if picked {
			return s.evidence(ctx, tx, EvidenceKeep(k.ID))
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
	if was.rests {
		all, err := in.allRows(ctx, []int64{k.ID})
		if err != nil {
			return err
		}
		if err := in.refreshNeeds(ctx, ` WHERE b.keep_id IN (`+marks(len(all))+`)`, anys(all)...); err != nil {
			return err
		}
		in.touchKeep(k.ID)
	}
	return s.evidence(ctx, tx, EvidenceKeep(k.ID))
}
