package keep

import (
	"context"
	"database/sql"
	"errors"
	"slices"
)

// Whether somebody wants a title is one question (liveSQL): a person does, an
// approved request does, and a list that is on and has the title in the state
// kept. A list that wants it no more is still a reason, for what is held, but
// not a live one, from the transaction on in which it says so.
//
// Whoever changes the reasons of a title compares its standing before and after
// (insertReason, removeReason). When the last live reason went, the title rests:
// what is under way for it ends as it does for one that nobody keeps, and what is
// held stays. When one came, the work begins as for a new keep. A list that lets go
// of many titles at once leaves the first to the leader, one title at a time
// (listLeaves). Nothing is started for them meanwhile: everything that works for a
// title asks first (wanted).

// liveSQL is whether the reason with this alias is a live one. A list that nobody
// knows is: nothing says that the title has left it.
func liveSQL(r string) string {
	return `(` + r + `.reason<>'` + ReasonList + `' OR NOT EXISTS(SELECT 1 FROM keep_lists x WHERE CAST(x.id AS TEXT)=` + r + `.source
 AND NOT (x.enabled=1 AND EXISTS(SELECT 1 FROM keep_list_titles l WHERE l.list_id=x.id AND l.state='` + string(ListKept) + `'
 AND l.title_key=(SELECT title_key FROM keep_titles WHERE id=` + r + `.keep_id)))))`
}

// restsSQL is whether nothing wants the title of the keep that an expression names
// and some reason keeps what is held of it: no reason of its own is live, and none
// of a show of it, in which nobody switched the episode on by itself either. An
// episode of a show without any reason is about to end and does not rest.
func restsSQL(keep string) string {
	const show = `CASE WHEN w.reason='monitor' THEN CAST(w.source AS BIGINT) END`
	return `(EXISTS(SELECT 1 FROM keep_reasons w WHERE w.keep_id=` + keep + `)
 AND NOT EXISTS(SELECT 1 FROM keep_reasons w WHERE w.keep_id=` + keep + ` AND CASE WHEN w.reason<>'monitor' THEN ` + liveSQL("w") + `
 ELSE NOT EXISTS(SELECT 1 FROM keep_reasons v WHERE v.keep_id=` + show + `)
 OR EXISTS(SELECT 1 FROM keep_reasons v WHERE v.keep_id=` + show + ` AND ` + liveSQL("v") + `)
 OR EXISTS(SELECT 1 FROM keep_show_choices c JOIN keep_bindings n ON n.keep_id=w.keep_id WHERE c.show_id=` + show + ` AND c.choice='` + choiceOn + `'
 AND c.episode=CASE WHEN n.story<>'' THEN n.story ELSE '#'||CAST(n.title_key AS TEXT) END) END))`
}

// standing is what keeps a title just now.
type standing struct {
	any  bool // some reason
	live bool // a live one of its own
	show bool // a show, whatever that wants
}

func (s *Store) standing(ctx context.Context, id int64) (st standing, err error) {
	live := `w.reason<>'monitor'`
	if ok, err := s.applied(ctx, "keep", listStep); err != nil {
		return st, err
	} else if ok {
		live += ` AND ` + liveSQL("w")
	}
	err = s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM keep_reasons WHERE keep_id=?),EXISTS(SELECT 1 FROM keep_reasons w WHERE w.keep_id=? AND `+live+`),
 EXISTS(SELECT 1 FROM keep_reasons WHERE keep_id=? AND reason='monitor')`, id, id, id).Scan(&st.any, &st.live, &st.show)
	return st, err
}

// atRest are the films and shows of ids that nothing wants and some list keeps
// (restsSQL).
func (s *Store) atRest(ctx context.Context, ids []int64) (out []int64, err error) {
	if ok, err := s.applied(ctx, "keep", listStep); err != nil || !ok {
		return nil, err
	}
	for part := range slices.Chunk(ids, membersPage) {
		of, err := s.readIDs(ctx, `SELECT t.id FROM keep_titles t WHERE t.id IN (`+marks(len(part))+`) AND EXISTS(SELECT 1 FROM keep_reasons w WHERE w.keep_id=t.id AND w.reason='`+ReasonList+`')
 AND NOT EXISTS(SELECT 1 FROM keep_reasons w WHERE w.keep_id=t.id AND `+liveSQL("w")+`) ORDER BY t.id`, anys(part)...)
		if err != nil {
			return nil, err
		}
		out = append(out, of...)
	}
	return out, nil
}

// rest ends whatever is under way for a keep, which is locked and that nothing
// wants any more, with what it warns of. A show is looked at: that ends the
// episodes it does not hold. The policy it had is over (keepShow), and so is
// what an edit was still to take away.
func (s *Store) rest(ctx context.Context, k Keep) error {
	if k.Scope != ScopeShow {
		if err := s.dropJobs(ctx, `keep_id=?`, k.ID); err != nil {
			return err
		}
		if err := s.refreshNeeds(ctx, oneBinding, k.ID, int64(k.TitleKey)); err != nil {
			return err
		}
		return s.evidence(ctx, s.db, EvidenceKeep(k.ID))
	}
	of := showReason(k.ID).Source
	if err := s.dropJobs(ctx, `keep_id IN (`+showEpisodesSQL+`) AND `+restsSQL("keep_jobs.keep_id"), of); err != nil {
		return err
	}
	if err := s.refreshNeeds(ctx, ` WHERE b.job_need<>'' AND b.keep_id IN (`+showEpisodesSQL+`)`, of); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE keep_titles SET narrowed='' WHERE id=? AND narrowed<>?`, k.ID, anew); err != nil {
		return err
	}
	if err := s.evidence(ctx, s.db, EvidenceShow(k.ID)); err != nil {
		return err
	}
	return s.showChanged(ctx, k.ID)
}

// takeUp follows a live reason for a title that had none, in its transaction: a
// new one, one that only its show kept, or one that rested. It is searched for if
// it has no copy, and one of a show only if it never had one: the show sees to the
// others. A season's job for it becomes the person's (takeOver).
//
// As a Search it never replaces a pick of an episode, waiting or failed: ClearPick
// does. What a resting title had to do is over, and is begun anew; but an add that
// is still open is followed by its own job.
func (s *Store) takeUp(ctx context.Context, tx *sql.Tx, k Keep, batch string, was standing) error {
	in := s.WithTx(tx)
	in.quiet = true // the press is one change
	never := `hold_id IS NULL`
	if was.show {
		once, err := in.applied(ctx, "keep", everHeldStep)
		if err != nil {
			return err
		}
		if once {
			never += ` AND ever_held=0`
		}
	} else if was.any {
		open, err := in.TitleDispatches(ctx, k.ID, k.TitleKey)
		if err != nil {
			return err
		}
		if len(open) == 0 {
			if err := in.dropJobs(ctx, `keep_id=?`, k.ID); err != nil {
				return err
			}
		}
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
	if was.any && !was.show {
		if err := in.refreshNeeds(ctx, oneBinding, k.ID, int64(k.TitleKey)); err != nil {
			return err
		}
	}
	return s.evidence(ctx, tx, EvidenceKeep(k.ID))
}
