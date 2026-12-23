package keep

import (
	"context"
	"database/sql"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// A season's job (JobSeason) gets one release for the missing episodes of a
// season that a show keeps. It belongs to one of them, whose file it binds; the
// others are bound to the same torrent afterwards (BindHeld). It carries the
// exact release in its resume_release, as a picked job does (Pick), but has no
// privilege of a pick: the matcher ranks the release by every rule of the show's
// profile and searches for nothing. When the release cannot be had, the job
// ends; the season then goes on with another. It waits only for a download, an
// account, its pace or a file selection.
//
// Its kind says so, not its reason: the runner writes the reason anew.

// seasonJobStep changes no table. It is the version by which a server says that
// it knows the kind; one that does not closes such a job (TriedRelease).
const seasonJobStep = 39

func init() { store.Register("keep", seasonJobStep, "") }

// carries reports whether the job has what its kind needs.
func (j Job) carries() bool {
	if j.Kind != JobSeason {
		return true
	}
	p, ok := ParsePick(j.ResumeRelease)
	return ok && p.Content != ""
}

// permitted is wanted for job j. A season's job asks more, for a show gets what
// it misses by itself only while it is set to: the show is a reason of the
// title, is kept, has Auto, and the title has its profile. A person who keeps the
// title too does not stand in for any of that. Of such a title wanted says
// nothing about the show, so while a narrowing of the show is not finished,
// whose pass takes the reason away, there is no permission.
func (s *Store) permitted(ctx context.Context, j Job) (bool, error) {
	if ok, err := s.wanted(ctx, j.KeepID); err != nil || !ok || j.Kind != JobSeason {
		return ok, err
	}
	if ok, err := s.applied(ctx, "keep", showPassStep); err != nil || !ok {
		return false, err
	}
	reasons, err := s.Reasons(ctx, j.KeepID)
	if err != nil {
		return false, err
	}
	for _, r := range reasons {
		show := ShowOf([]Reason{r})
		if show == 0 {
			continue
		}
		sh, err := s.readShow(ctx, show)
		if err != nil {
			return false, err
		}
		if fills, err := s.filledBy(ctx, sh, []int64{j.KeepID}); err != nil || len(fills) > 0 {
			return err == nil, err
		}
	}
	return false, nil
}

// filledBy are those of keeps for which the show does something by itself, as
// far as the show and its reason say (permitted); none if it does nothing by
// itself at all.
func (s *Store) filledBy(ctx context.Context, sh showRow, keeps []int64) ([]int64, error) {
	if !sh.kept || sh.anew || !sh.policy.Auto {
		return nil, nil
	}
	q := `SELECT k.id FROM keep_titles k JOIN keep_reasons r ON r.keep_id=k.id AND r.reason=? AND r.source=? WHERE k.profile=? AND k.id IN (` + marks(len(keeps)) + `)`
	if sh.narrowed != nil {
		q += ` AND NOT ` + listedSQL("k.id")
	}
	by := showReason(sh.id)
	return s.readIDs(ctx, q, append([]any{by.Reason, by.Source, sh.profile}, anys(keeps)...)...)
}

// permittedAdd is permitted for the job of the open add d.
func (s *Store) permittedAdd(ctx context.Context, d Dispatch) (bool, error) {
	j := Job{KeepID: d.KeepID}
	if err := s.each(ctx, `SELECT kind FROM keep_jobs WHERE id=?`, func(rows *sql.Rows) error { return rows.Scan(&j.Kind) }, d.JobID); err != nil {
		return false, err
	}
	return s.permitted(ctx, j)
}

// takeOver makes the active season's job j an ordinary one of a person's batch,
// in the transaction of the press. It stays the same job, so that an open add of
// it is followed and bound as before, and its history still says what became of
// the release. Without an open add it starts now. A step that runs loses the job,
// as after a restart: what it sent is found again by its add.
func (s *Store) takeOver(ctx context.Context, tx *sql.Tx, j Job, batch string) error {
	open, err := s.TitleDispatches(ctx, j.KeepID, j.TitleKey)
	if err != nil {
		return err
	}
	at, err := s.DatabaseTime(ctx)
	if err != nil {
		return err
	}
	set := `kind=?,batch=?,resume_release='',keep_revision=(SELECT revision FROM keep_titles WHERE id=keep_jobs.keep_id),` + releaseBinding
	own := false
	for _, d := range open {
		own = own || d.JobID == j.ID
	}
	if !own {
		set += `outcome='',reason='',park='',selection_stop='',wait_provider_id='',wait_account_fp='',flag_at=NULL,retry_at=0,wait_until=0,waiting_since=0,`
	}
	if !own || j.Status == JobRunning {
		set += `status='queued',due_at=0,adopting_hash='',owner_node='',lease_until=0,`
	}
	if err := changed(tx.ExecContext(ctx, `UPDATE keep_jobs SET `+set+`revision=revision+1,updated_at=? WHERE id=? AND revision=?`, JobAdd, batch, ms(at), j.ID, j.Revision)); err != nil {
		return err
	}
	s.pressed(tx)
	return s.refreshNeeds(ctx, oneBinding, j.KeepID, j.TitleKey)
}

// TriedRelease is what a season's job says of its release once it has ended
// without a copy: whether that is a reason not to take it for the season again,
// and until when; zero is for good. Only what became of the release counts, as
// its attempts say. A job that ended for its title (not out, renumbered, not
// wanted) before that says nothing, and neither does one that found the account
// full or one closed by a server that does not know the kind.
func TriedRelease(j Job) (tried bool, until time.Time) {
	p, _ := ParsePick(j.ResumeRelease)
	last, ok := lastAttempt(j.Attempts, p.Release, p.Content)
	if !ok || j.active() || j.Status == JobDone || j.Reason == ReasonInvalidJob || last.seen() || last.Outcome == "account-full" {
		return false, time.Time{}
	}
	return true, HeldUntil(j.Attempts, p.Release, p.Content, time.Time{})
}
