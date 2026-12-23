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
	var profile string
	var reasons []Reason
	if err := s.each(ctx, `SELECT k.profile,r.reason,r.source FROM keep_titles k JOIN keep_reasons r ON r.keep_id=k.id WHERE k.id=?`, func(rows *sql.Rows) error {
		var r Reason
		err := rows.Scan(&profile, &r.Reason, &r.Source)
		reasons = append(reasons, r)
		return err
	}, j.KeepID); err != nil {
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
		if sh.fills() && sh.profile == profile && (sh.narrowed == nil || !Listed(reasons)) {
			return true, nil
		}
	}
	return false, nil
}

// fills reports whether the show gets its missing episodes by itself.
func (sh showRow) fills() bool { return sh.kept && !sh.anew && sh.policy.Auto }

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
// and until when; zero is for good. A job that a server closed because it does
// not know the kind says nothing, nor does one that was cancelled before
// anything was sent.
func TriedRelease(j Job) (tried bool, until time.Time) {
	switch {
	case j.active(), j.Status == JobDone, j.Reason == ReasonInvalidJob, j.Status == JobCancelled && j.Adds == 0:
		return false, time.Time{}
	}
	p, _ := ParsePick(j.ResumeRelease)
	return true, HeldUntil(j.Attempts, p.Release, p.Content, time.Time{})
}
