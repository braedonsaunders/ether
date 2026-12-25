package keep

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"regexp"
	"strings"
	"unicode"

	"github.com/braedonsaunders/ether/internal/core"
)

var (
	// ErrBusy refuses an owner action while the title's job is queued or
	// running, or an add of the title is still open: that work settles first.
	ErrBusy = errors.New("keep: the title is busy")
	// ErrNotEligible refuses Retry when the title has no wait a retry changes,
	// and any search or Pick of an episode only a show keeps and the show
	// does not want (wanted): to keep it is the person's to say first.
	ErrNotEligible = errors.New("keep: nothing to retry")
)

// Action is an owner action on one kept title's job.
type Action string

const (
	ActionRetry  Action = "retry"  // run a timed wait again now
	ActionSearch Action = "search" // search again, whatever the title waits on
)

// Retryable reports whether Retry may replace j: a timed wait. A passive
// wait (evidence or a permanent park) changes only with fresh evidence or a
// Search.
func Retryable(j Job) bool { return j.Status == JobParked && j.Park == "" }

// Found reports a waiting job for which settlement recorded an eligible
// release that its add did not put on an account (Job.Found).
func Found(j Job) bool { return j.Status == JobParked && j.Outcome == JobWaiting && j.Found }

// HiddenName stands in for a release name that is not safe to show.
const HiddenName = "Release name hidden"

// unsafeName fails closed on what could carry a link, a credential or a
// hash: "//", "@", a query ("?" or "&" before an "="), a value given to a
// credential's word (key, token or apikey, standing by itself), a magnet or
// torrent URN, a 40-hex run or a whole upper-case base32 run.
var unsafeName = regexp.MustCompile(`//|@|[?&].*=|(?i:(?:^|[^\pL\pN])(?:key|pass|token|secret|auth|sig|sid|cookie|apikey|passkey|authkey|rsskey|torrentpass|accesstoken|password|passwd)=|magnet:|urn:btih:|[0-9a-f]{40})|\b[A-Z2-7]{32}\b`)

// SafeName is an upstream release name as an owner response may carry it:
// a name unsafeName matches, with a control character or of more than 512
// bytes is replaced by HiddenName. A rare ordinary name may be hidden too.
func SafeName(name string) string {
	if len(name) > 512 || unsafeName.MatchString(name) || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return HiddenName
	}
	return name
}

// ShownName is SafeName(name) and whether it hides the name, so a client
// can tell a hidden name without matching the English HiddenName text.
// A stored name that is already HiddenName reads as hidden.
func ShownName(name string) (string, bool) {
	shown := SafeName(name)
	return shown, shown == HiddenName
}

// Act replaces the title's current job with a new job in a batch of its
// own and returns that batch. It refuses with ErrBusy while a job is queued
// or running or any add of the title is open (a Search replaces a season's job,
// and an upgrade nobody pressed for, also while that is queued or running), and never edits a job row except
// through SupersedeJob. Only a Retry of a job stopped at the file
// selection of its own open add goes on with that job (retryStop). Search needs no job to replace.
// Of a title that has its copy it looks for a better one, or says why not (startUpgrade).
func (s Service) Act(ctx context.Context, p Principal, key core.RatingKey, a Action) (string, error) {
	if !p.allows("sources.manage") {
		return "", ErrForbidden
	}
	if a != ActionRetry && a != ActionSearch {
		return "", errors.New("keep: unknown action")
	}
	var now Story
	var ask upgradeAsk
	if a == ActionSearch {
		ask = s.askUpgrade(ctx, key)
		at, _, err := s.episodeAt(ctx, key)
		if err != nil {
			return "", err
		}
		now = at.Story
	}
	var next Job
	err := s.Store.tx(ctx, func(tx *sql.Tx) error {
		st := s.Store.WithTx(tx)
		k, err := st.Find(ctx, key, ScopeTitle, AutoSlot)
		if err != nil {
			return err
		}
		if err := s.profileGone(k); err != nil {
			return err
		}
		if _, err := lockKeep(ctx, tx, k.ID); err != nil {
			return err
		}
		if err := st.eligible(ctx, k.ID); err != nil {
			return err
		}
		open, err := st.TitleDispatches(ctx, k.ID, key)
		if err != nil {
			return err
		}
		cur, err := activeJob(ctx, tx, k.ID, key)
		if err == nil && a == ActionRetry && cur.Kind == JobUpgrade {
			return ErrNotEligible // the title waits for nothing
		}
		if err == nil && a == ActionRetry && len(open) == 1 && open[0].JobID == cur.ID && retriesStop(cur) {
			next, err = st.retryStop(ctx, cur, open[0])
			return err
		}
		if len(open) > 0 {
			if err == nil && a == ActionRetry && cur.Status == JobParked && cur.SelectionStop == StopBlocked {
				return ErrNotEligible // until the block ends, at the job's time
			}
			return ErrBusy
		}
		repairs := cur.Kind == JobPutBack // nobody pressed for it
		if err == nil && cur.Status != JobParked && !repairs && (a != ActionSearch || cur.Kind != JobSeason && !cur.Automatic()) {
			return ErrBusy
		}
		if a == ActionSearch && (err == nil || errors.Is(err, ErrNotFound)) {
			// Search never drops a pick, waiting or failed: ClearPick does.
			if _, picked, perr := st.latestPick(ctx, k.ID, key); perr != nil || picked {
				return cmp.Or(perr, ErrPicked)
			}
			replaces := &cur
			if err != nil {
				replaces = nil
			}
			job, made, uerr := st.startUpgrade(ctx, k, key, now, replaces, ask, Job{KeepID: k.ID, TitleKey: key, Kind: JobUpgrade, Batch: rand.Text()})
			if uerr != nil || made {
				next = job
				return uerr
			}
		}
		var current bool // cur is a pick of the current binding (latestPick)
		if err == nil && a == ActionRetry && cur.Reason == ReasonPicked {
			last, picked, perr := st.latestPick(ctx, k.ID, key)
			if perr != nil {
				return perr
			}
			current = picked && last.ID == cur.ID
		}
		switch {
		case err == nil && a == ActionRetry && !repairs && !Retryable(cur):
			return ErrNotEligible
		case current:
			// Retry keeps the exact release; only its probe cursor is dropped.
			p, _ := ParsePick(cur.ResumeRelease)
			next, err = st.supersede(ctx, cur, Job{Kind: JobRetry, Batch: rand.Text(), Reason: ReasonPicked, ResumeRelease: p.Encode()})
		case err == nil:
			next, err = st.SupersedeJob(ctx, cur, JobRetry)
		case errors.Is(err, ErrNotFound) && a == ActionRetry:
			return ErrNotEligible
		case errors.Is(err, ErrNotFound):
			next, err = st.AddJob(ctx, Job{KeepID: k.ID, TitleKey: key, Kind: JobRetry, Batch: rand.Text()})
		}
		if err == nil && a == ActionSearch {
			err = st.searchAnew(ctx, k.ID, key, now, p.ID)
		}
		return err
	})
	if err != nil {
		return "", s.refused(key, err)
	}
	// In a caller's transaction nothing is committed yet: the caller calls
	// Changed after its commit (WithTx), so its evidence is not applied early.
	if _, inTx := s.Store.db.(*sql.Tx); !inTx {
		s.Store.Changed(ctx)
	}
	return next.Batch, nil
}

// retriesStop reports a job that a Retry wakes although its add is open:
// stopped at the file selection by the account, or until a time. Not while
// the provider blocks the file: asking again cannot change that and would
// spend the last selection.
func retriesStop(j Job) bool {
	rule, _ := StopRuleOf(j.SelectionStop)
	return rule == StopOnAccount && j.Status == JobParked || rule == StopRepeats && j.SelectionStop != StopBlocked && Retryable(j)
}

// OffersRetry reports whether a Retry of j, once it waits, can change
// something: a timed wait, unless adds are off or the provider blocks the
// file, and an account that refused the file selection. While an add of the
// title is open (addOpen) only a stop that a Retry ends is offered one: Act
// answers busy to any other.
func OffersRetry(j Job, addOpen bool) bool {
	return retriesStop(j) || !addOpen && Retryable(j) && j.Outcome != JobAddsOff && j.SelectionStop != StopBlocked
}

// retryStop takes the selection stop off j and has its open add d read as
// soon as a reading can tell what became of its last selection. That
// reading hands the selection back to j, or ends the add when none is left
// (SettleDispatch). j stays: a new job could not go on with its add.
func (s *Store) retryStop(ctx context.Context, j Job, d Dispatch) (Job, error) {
	at, err := s.DatabaseTime(ctx)
	if err != nil {
		return Job{}, err
	}
	read := d.UpdatedAt.Add(DispatchSendBound + DispatchReadAfter)
	if read.Before(at) {
		read = at
	}
	if d.ReadAt.Before(read) {
		read = d.ReadAt
	}
	j.SetSelectionStop("")
	j.Park, j.WaitUntil = "", read
	if j, err = s.UpdateJob(ctx, j); err != nil {
		return Job{}, err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE keep_dispatches SET read_at=? WHERE dispatch_id=?`, ms(read), d.ID)
	return j, err
}

// episodeAt is the episode the catalogue has at key, with its show; without a
// story if it does not say. A catalogue that cannot be read is an error, not
// an episode that is not known. linked says that the key leads to another title
// since a match: what is kept at such a key stays as it is.
func (s Service) episodeAt(ctx context.Context, key core.RatingKey) (at CatalogueStory, linked bool, err error) {
	if at.Show = showOf(key, at, false); s.StoredTitle == nil || key.Kind() != core.KindEpisode {
		return at, false, nil
	}
	t, err := s.StoredTitle(ctx, key)
	switch {
	case errors.Is(err, core.ErrNotFound) || err == nil && t == nil:
		return at, false, nil
	case err != nil:
		return at, false, err
	case t.Key != key:
		return at, true, nil
	}
	at.Show = showOf(key, CatalogueStory{Show: t.ShowKey}, true)
	at.Story = StoryOf(t)
	return at, false, nil
}

// refused passes err on, and has the show of a title that is kept for another
// episode compared at once.
func (s Service) refused(key core.RatingKey, err error) error {
	if errors.Is(err, ErrRenumbered) && s.Compare != nil {
		s.Compare(key)
	}
	return err
}

// UnkeepTitle removes the caller's own reason from the film or episode keep
// and reports whether another reason still keeps it. ErrNotFound when the
// caller had none.
func (s Service) UnkeepTitle(ctx context.Context, p Principal, key core.RatingKey) (stillKept bool, err error) {
	return s.unkeep(ctx, p, key, ScopeTitle)
}

func (s Service) unkeep(ctx context.Context, p Principal, key core.RatingKey, scope Scope) (stillKept bool, err error) {
	if !p.allows("sources.manage") {
		return false, ErrForbidden
	}
	k, err := s.Store.Find(ctx, key, scope, AutoSlot)
	if err != nil {
		return false, err
	}
	removed, deleted, err := s.Store.removeReason(ctx, k.ID, p.reason())
	if err == nil && !deleted {
		err = ErrNotFound
	}
	return !removed, err
}

// Title reads the keep of one film or episode as Page reads it, in one
// snapshot.
func (s Service) Title(ctx context.Context, p Principal, key core.RatingKey, e Evidence) (Page, error) {
	if !p.allows("sources.view") {
		return Page{}, ErrForbidden
	}
	var page Page
	err := s.Store.snapshot(ctx, func(st *Store) error {
		k, err := st.Find(ctx, key, ScopeTitle, AutoSlot)
		if err == nil {
			err = st.readPage(ctx, &page, k.ID-1, 1, e)
		}
		if err == nil && (len(page.Keeps) != 1 || page.Keeps[0].ID != k.ID) {
			err = ErrNotFound
		}
		return err
	})
	if err != nil {
		return Page{}, err
	}
	return page, nil
}

// Attention reads up to n titles that warn (a job, or a hand pick that did
// not open), after (after, title), as AttentionPage reads them with their
// batches, under their keeps with the keeps' settings and reasons, in one
// snapshot. The episodes only a show keeps are one entry, the show's.
func (s Service) Attention(ctx context.Context, p Principal, after int64, title core.RatingKey, n int, e Evidence) (Page, error) {
	if !p.allows("sources.view") {
		return Page{}, ErrForbidden
	}
	var page Page
	err := s.Store.snapshot(ctx, func(st *Store) error {
		rows, batches, err := st.attentionPage(ctx, after, title, n, e)
		if err != nil || len(rows) == 0 {
			return err
		}
		ids := make([]any, len(rows))
		for i, row := range rows {
			ids[i] = row.Keep
		}
		in := ` IN (?` + strings.Repeat(`,?`, len(ids)-1) + `)`
		err = st.each(ctx, `SELECT `+keepColumns+` FROM keep_titles WHERE id`+in+` ORDER BY id`, func(rows *sql.Rows) error {
			k, err := scanKeep(rows)
			page.Keeps = append(page.Keeps, Entry{Keep: k})
			return err
		}, ids...)
		if err == nil && len(page.Keeps) != len(rows) {
			err = ErrStale
		}
		if err == nil {
			for i, row := range rows {
				page.Keeps[i].Rows, page.Keeps[i].Warnings = []TitleRow{row.TitleRow}, row.Warnings
			}
			page.Batches, err = batches, st.readReasons(ctx, &page, in, ids...)
		}
		return err
	})
	if err != nil {
		return Page{}, err
	}
	return page, nil
}

// Mine reports whether p has a reason among reasons and whether any other
// reason but a show's (ShowOf) keeps the title.
func (p Principal) Mine(reasons []Reason) (mine, others bool) {
	for _, r := range reasons {
		mine, others = mine || r == p.reason(), others || r != p.reason() && r.Reason != ReasonMonitor
	}
	return mine, others
}
