package match

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/vault"
)

func (p *pass) execute(ctx context.Context, j keep.Job, t *core.Title, d decision, now time.Time) runner.Result {
	open, err := p.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey)
	if err != nil {
		return runner.Result{Err: err}
	}
	if len(open) != 0 {
		// BeginDispatch admits at most one open add per title of a keep. A
		// finished one of this job was decided before the search (ownAdd).
		if open[0].Downloading(j.ID) {
			r := d.result
			r.Verdict = runner.Downloading
			return r
		}
		return runner.Result{Err: keep.ErrTitleAddOpen}
	}
	stopped, err := p.Store.StoppedAdds(ctx)
	if err != nil {
		return runner.Result{Err: err}
	}
	w := walk{stopped: stopped}
	for {
		r, on := p.try(ctx, j, t, d, &w, now)
		if !on {
			return r
		}
		if j.Kind == keep.JobSeason && w.open != nil {
			// Nobody waits for the time it may be tried again: the season has
			// other releases.
			note(&r, keep.HeldNote(w.open.ID, w.open.TorrentInfoHash(), w.again))
			r.Verdict, r.Err, r.Found = runner.Exhausted, nil, ""
			return r
		}
	}
}

var errPassedOver = errors.New("keep: every account that could take the release refused it or has its torrent")

// walk is one step's way down the candidates.
type walk struct {
	stopped map[keep.OpenContent]bool // other titles' adds stopped at their file selection
	next    int                       // the first candidate not gone past
	open    *core.Release             // the first one gone past, though an account may take it later
	why     error                     // what keeps it from being taken now
	again   time.Time                 // when one of them may be tried again
	left    error                     // an account that might take one cannot be read
}

// try takes the first candidate the job may still send to the accounts.
// It goes on (true) past a release that has no answer to keep: one whose
// add for another title is stopped at its file selection on an account, or
// that failed or stalled on one not long ago, when no other account took it
// (nothing is noted, the title may take it once that has ended), and one
// whose refusal the job's history has no room for, which would be asked for
// again every time.
func (p *pass) try(ctx context.Context, j keep.Job, t *core.Title, d decision, w *walk, now time.Time) (r runner.Result, on bool) {
	r = d.result
	r.Attempts = slices.Clone(r.Attempts)
	eligible := false
	var held time.Time // the earliest a release passed over may be tried again
	stopHeld := func() runner.Result {
		r.Verdict, r.Err, r.Found, r.SelectionStop, r.StopUntil = runner.Unverified, nil, "", keep.StopHeld, held
		return r
	}
	i := -1
	for at, rel := range d.candidates {
		if rel.Protocol != core.ProtocolTorrent || !torrentHash(rel.TorrentInfoHash()) {
			continue
		}
		eligible = true
		if !p.marked.Allows(rel.TorrentInfoHash(), "") {
			continue // never added and never waited for: match has noted it (keep.WrongFile)
		}
		if until := keep.HeldUntil(j.Attempts, rel.ID, rel.TorrentInfoHash(), now); !until.IsZero() {
			held = sooner(held, until)
			continue
		}
		if at >= w.next && !keep.Spent(j.Attempts, rel.ID, rel.TorrentInfoHash()) {
			i = at
			break
		}
	}
	if len(d.candidates) == 0 && j.Reason == keep.ReasonPicked {
		// Never reached (Resume.afterSearch): a pick without its row waits.
		r.Verdict = runner.Retry
		return r, false
	}
	unread := func(err error) runner.Result {
		r.Verdict, r.Err, r.Found = runner.AccountUnreadable, err, ""
		return r
	}
	if i < 0 && w.left != nil && j.Adds < keep.MaxAdds {
		return unread(w.left), false
	}
	if i < 0 && w.open != nil && j.Adds < keep.MaxAdds {
		// The other title may stay stopped for long: try again as rarely as
		// for a release passed over.
		r.Verdict, r.Found, r.FoundContent = runner.Retry, w.open.ID, w.open.TorrentInfoHash()
		if !held.IsZero() {
			w.again = sooner(w.again, held)
		}
		r.Err = &core.SourceCooldownError{Until: w.again, Cause: w.why}
		return r, false
	}
	if i < 0 && !held.IsZero() && j.Adds < keep.MaxAdds {
		return stopHeld(), false
	}
	if i < 0 || j.Adds >= keep.MaxAdds {
		r.Verdict, r.ResumeRelease = runner.NoRelease, ""
		if eligible || j.Adds >= keep.MaxAdds {
			r.Verdict = runner.Exhausted
		}
		return r, false
	}
	rel := d.candidates[i]
	w.next = i + 1
	rel.InfoHash = rel.TorrentInfoHash()
	if r.Search != nil {
		chosen := *r.Search
		chosen.Name, chosen.Size = rel.Name, rel.Size
		if i != 0 && chosen.Why == keep.ChoseBest {
			chosen.Why = keep.ChoseNext
		}
		r.Search = &chosen
	}
	refusal := keep.Attempt{ReleaseID: rel.ID, Outcome: "refused", Content: rel.InfoHash}
	if i != 0 {
		r.ResumeRelease = Resume{Version: 1, Source: rel.IndexerID, Release: rel.ID}.encode()
	}
	r.Verdict, r.FoundContent = runner.AddsOff, rel.InfoHash
	// Only a disabled or missing provider, or a refusal of this release on
	// that account before anything was sent, lets the next account try. A
	// release every account refused or had off is excluded for the job.
	refused, accounts := false, p.accounts
	trial := false     // an account waits for a setting (debrid.KeepStopTrial)
	var here time.Time // the earliest an account that has the torrent may be asked again
	elsewhere := false // an account has its add open for another title, stopped
	barred := false    // an account did not get this torrent done (keep.Exclusion)
	off := false       // an account that takes adds takes none now
	var again time.Time
	bar := func(until time.Time) {
		barred, again = true, sooner(again, until)
	}
	if !keep.ValidRelease(rel.InfoHash, rel.Size) {
		// Its own fields cannot be recorded on a dispatch (a negative
		// size): refused on every account before any is asked.
		refused, accounts = true, nil
	} else if _, c, err := p.known(ctx, rel.InfoHash, rel.ID); err != nil {
		return runner.Result{Err: err}, false
	} else if c.Dead {
		refused, accounts = true, nil // it could never be bound
	}
	// met: a still has the unfinished item that it does not get done, and
	// nothing was sent. A pick has met that there now, any other title looks
	// again as rarely as for a release passed over.
	met := func(a debrid.KeepInventory, x keep.Exclusion) {
		bar(now.Add(keep.HeldFor))
		if x.Passed {
			note(&r, keep.Attempt{ReleaseID: rel.ID, Outcome: x.Reason, Content: rel.InfoHash, Account: a.Fingerprint})
		}
		r.Verdict, r.Err, r.Found = runner.AddsOff, nil, ""
	}
	var left error // accounts nobody waits for, which did not get to say
	for _, a := range accounts {
		x, out := p.excluded[keep.OpenContent{ContentKey: rel.InfoHash, AccountFP: a.Fingerprint}]
		if out && !x.Passed && !x.Over && !a.NoAdds {
			bar(x.Until)
			continue
		}
		if a.Left && !a.NoAdds {
			left = errors.Join(left, fmt.Errorf("keep: the account %s cannot be read: %w", a.ProviderID, a.Err))
			continue
		}
		if w.stopped[keep.OpenContent{ContentKey: rel.InfoHash, AccountFP: a.Fingerprint}] {
			elsewhere = true
			continue // before the add: it costs nothing and clears no shared note
		}
		if out && !a.NoAdds && p.stands(a, rel.InfoHash) {
			met(a, x)
			continue
		}
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < core.DebridProviderTimeout {
			r.Verdict, r.Err, r.Found = runner.Retry, context.DeadlineExceeded, rel.ID
			return r, false
		}
		receipt, row, err := p.send(ctx, j, t, a, rel, r.Search)
		// A sibling in this walk must see the new item and choose its own file.
		if receipt.Sent || receipt.Outcome == debrid.KeepReused || receipt.Outcome == debrid.KeepPending {
			p.changed(a.Fingerprint, rel.InfoHash)
		}
		// The release stays found when the add failed and the receipt says
		// it is on no account; settlement drops it if spent (keep.Spent).
		r.Verdict, r.Err, r.Found = runner.Retry, err, ""
		if err != nil && (!receipt.Sent || receipt.Outcome == debrid.KeepRejected || receipt.Outcome == debrid.KeepFailed) {
			r.Found = rel.ID
		}
		full := receipt.Sent && receipt.Outcome == debrid.KeepRejected && errors.Is(err, core.ErrDownloadLimit)
		if full || !receipt.Sent && receipt.Outcome != debrid.KeepPending && debrid.KeepAccountWait(err) {
			r.WaitProviderID, r.WaitAccountFP, r.ReleaseDate = a.ProviderID, a.Fingerprint, t.Released
		}
		if row.ID != "" {
			r.Search = nil // recorded with the add's start
			r.Attempts = slices.DeleteFunc(r.Attempts, refusal.Same)
			p.answer(ctx, j, t, a, rel, row, receipt, now, &r)
			if full {
				r.Settle.AccountFull = true
			}
			if receipt.Sent && receipt.Outcome == debrid.KeepRejected && debrid.KeepHeld(err) {
				r.Settle.Held = true
			}
			if r.Settle != nil && r.Settle.Receipt.Outcome == keep.ReceiptUnsent && errors.Is(err, core.ErrDebridAuth) {
				r.Verdict = runner.AccountUnreadable
			}
			return r, false
		}
		// No row: nothing was sent (Authorize precedes a send). An item
		// already on the account and downloading is followed, never read
		// as a refusal, whatever its error wraps.
		var excluded *keep.ExcludedError
		if errors.As(err, &excluded) {
			// It failed there since this step read what did.
			bar(excluded.Until)
			r.Verdict, r.Err, r.Found = runner.AddsOff, nil, ""
			continue
		}
		if out && receipt.Outcome == debrid.KeepPending {
			met(a, x) // the lists did not show it
			continue
		}
		class := debrid.KeepPreSendAbort
		if receipt.Outcome != debrid.KeepPending {
			class = debrid.KeepPreSendOf(err)
		}
		if errors.Is(err, keep.ErrSendsSpent) {
			class = debrid.KeepPreSendSpent
		}
		switch {
		case class == debrid.KeepPreSendHeld:
			until := core.SourceRetryAt(err)
			if !until.After(now) {
				until = now.Add(keep.HeldFor)
			}
			here = sooner(here, until)
			r.Verdict, r.Err, r.Found = runner.AddsOff, nil, ""
			continue
		case class == debrid.KeepPreSendRefused:
			refused = true
			r.Verdict, r.Err, r.Found = runner.AddsOff, nil, ""
			continue
		case class == debrid.KeepPreSendSpent:
			r.Verdict, r.Err, r.Found = runner.Exhausted, nil, ""
		case receipt.Outcome == debrid.KeepPending:
			r.Verdict, r.Found = runner.Downloading, ""
		case class == debrid.KeepPreSendUnread:
			left = errors.Join(left, err)
			continue
		case class == debrid.KeepPreSendOff:
			off = off || !a.NoAdds
			trial = trial || debrid.KeepTrialStays(err)
			r.Verdict, r.Err, r.Found = runner.AddsOff, nil, ""
			continue
		}
		return r, false
	}
	pass := func(until time.Time, why error) {
		if w.open == nil {
			w.open, w.why = &rel, why
		}
		w.again = sooner(w.again, until)
	}
	if barred && j.Reason != keep.ReasonPicked {
		if latest := now.Add(keep.HeldFor); again.After(latest) && j.Kind != keep.JobSeason {
			again = latest
		}
		if refused || !here.IsZero() {
			// Another account said no. A refusal is noted as one that ends:
			// it must not be asked for again before, on any way back to this
			// release, nor spend it for the account it is barred from now.
			here = sooner(here, again)
		}
	}
	if elsewhere && !(barred && refused) {
		pass(now.Add(keep.HeldFor), keep.ErrDispatchOpen)
		return r, true
	}
	if !here.IsZero() {
		note(&r, keep.HeldNote(rel.ID, rel.InfoHash, here))
		if j.Reason == keep.ReasonPicked {
			held = here
			return stopHeld(), false // a pick never moves to another release
		}
		r.Verdict, r.Err, r.Found = runner.Refused, nil, rel.ID
		if !noted(j, r, now) {
			// The history has no room for it, and what it does not say would
			// be asked for again on the way back: the job itself waits.
			r.Verdict, r.Err = runner.Retry, &core.SourceCooldownError{Until: here, Cause: errPassedOver}
		}
		return r, false
	}
	if left != nil {
		// Another release may go to an account that can be read. This one is
		// not refused: not every account was asked.
		if w.left = left; (refused || barred) && j.Reason != keep.ReasonPicked {
			return r, true
		}
		return unread(left), false
	}
	if barred && j.Reason != keep.ReasonPicked {
		pass(again.Add(rand.N(5*time.Minute)), &keep.ExcludedError{Until: again})
		return r, true
	}
	if refused {
		note(&r, refusal)
		r.Verdict, r.Err, r.Found = runner.Refused, nil, rel.ID
		return r, j.Reason != keep.ReasonPicked && !noted(j, r, now)
	} else if trial {
		r.Verdict, r.SelectionStop, r.StopUntil = runner.Unverified, keep.StopTrial, now.Add(6*time.Hour)
	} else if barred && !off {
		r.Verdict, r.Err, r.Found = runner.Exhausted, nil, "" // the pick failed wherever it could go
	}
	return r, false
}

// note puts a among what a step says, in place of what that says of the same
// release and account.
func note(r *runner.Result, a keep.Attempt) {
	r.Attempts = append(slices.DeleteFunc(r.Attempts, a.Same), a)
}

// noted reports whether j's history takes what r says of the release found.
func noted(j keep.Job, r runner.Result, now time.Time) bool {
	after := keep.NoteAttempts(j, r.Attempts, now).Attempts
	return keep.Spent(after, r.Found, r.FoundContent) || !keep.HeldUntil(after, r.Found, r.FoundContent, now).IsZero()
}

// sooner is the earlier of two times; a zero a is none.
func sooner(a, b time.Time) time.Time {
	if a.IsZero() || b.Before(a) {
		return b
	}
	return a
}

// ownAdd decides this job's own followed add o from its own item, before
// any cached decision or search: a finished item is read by its id on the
// account the add went to, listed or not, and its files are judged against
// the title and the release and target the add recorded. Files adoption can
// bind give the decision Run adopts through o. Files it never can (unusable),
// or content whose record is dead, end the add: closed as failed, charged,
// its release spent, the item left on the account, as an answer with such
// files does (the removal gate keeps a failed trial). Anything else is not
// decided here (false): the item is not finished or not readable now, the
// add is not charged or names no item, or it is not the job's pick;
// reconciliation follows it. A search can neither hide the item nor put
// another release in its place.
//
// exact: the job has one release, which its record names (a pick, or a
// season's). A season's job whose title has no file in the torrent, or may not
// have it any more, leaves the item as Keep's, for others (keepItem).
func (p *pass) ownAdd(ctx context.Context, j keep.Job, o keep.Dispatch, prior Resume, exact bool, now time.Time) (decision, bool) {
	if o.JobID != j.ID || !o.Followed() || !o.Charged || o.ItemID == "" || p.Claim == nil || exact && !prior.dispatched(o) {
		return decision{}, false
	}
	rel := core.Release{Protocol: core.ProtocolTorrent, ID: o.ReleaseID, Name: o.ReleaseName, Size: o.ReleaseSize, InfoHash: o.ContentKey, Private: o.Private}
	if exact {
		rel.IndexerID, rel.Private = prior.Source, o.Private || prior.Private
	}
	if o.Target != "" && json.Unmarshal([]byte(o.Target), &rel.Target) != nil {
		return decision{}, false
	}
	t, _ := p.title(ctx, j.TitleKey)
	if t == nil || t.IsFutureRelease(now) {
		return decision{}, false // Run reports it
	}
	a, files, ok := p.ownFiles(ctx, o, rel, now)
	if !ok {
		return decision{}, false
	}
	d := decision{uncached: true}
	dead, another := false, p.another(t, rel, files)
	barred := j.Kind == keep.JobSeason && p.barred(j.TitleKey, j.ResumeRelease)
	if !another && !barred && d.addItem(t, rel, a, o.ItemID, files, now, p.marked) {
		d.binding.Story = chosenBy(d.binding.Story, rel.Target)
		err := p.describe(ctx, &d, rel, files, now)
		if dead = errors.Is(err, vault.ErrDead); err != nil && !dead {
			return decision{}, false
		}
		if dead {
			d = decision{uncached: true}
		}
	}
	if len(d.routes) != 0 {
		if exact && j.Kind != keep.JobSeason {
			d.binding.BoundBy = keep.BoundByPick
		}
		d.result = runner.Result{Verdict: runner.Matched, Coverage: j.Coverage, PickPrivate: exact && rel.Private,
			Attempts: []keep.Attempt{{ReleaseID: rel.ID, Outcome: "matched", Content: o.ContentKey}}}
		return d, true
	}
	if !dead && !another && !barred && !unusable(t, rel, files, p.marked) {
		return decision{}, false
	}
	d.result = p.failOwn(ctx, j, o)
	if in := d.result.Settle; in != nil && j.Kind == keep.JobSeason && !dead {
		kept, err := p.keepItem(ctx, rel, a, o.ItemID, files, now)
		switch {
		case errors.Is(err, vault.ErrDead), errors.Is(err, vault.ErrPayloadMissing):
			return d, true // nothing in it can be bound to anybody
		case err != nil:
			return decision{}, false // read again
		}
		in.Publication, in.Unusable = kept, keep.AttemptNoFile
		d.result.Release = vault.Hold(p.Vault, kept.Hold.VaultKey)
	}
	return d, true
}

// keepItem is the finished item of a torrent that none of its files is bound to
// a title of yet: its hold, with the record that lists its files, and its route.
func (p *pass) keepItem(ctx context.Context, rel core.Release, a debrid.KeepInventory, id string, files []debrid.KeepFile, now time.Time) (*keep.Publication, error) {
	d := decision{}
	for _, f := range files { // the record has to list one, and lists all with it
		if f.Size > 0 && f.Selected {
			d.binding = keep.Binding{FilePath: f.Path, FileSize: f.Size}
			break
		}
	}
	if err := p.describe(ctx, &d, rel, files, now); err != nil {
		return nil, err
	}
	_, selection := fileList(files)
	return &keep.Publication{Hold: d.hold, Route: keep.Route{ProviderID: a.ProviderID, AccountFP: a.Fingerprint, ItemID: id, Origin: keep.OriginMatched, Status: keep.RoutePresent, Selection: selection, SeenAt: now}}, nil
}

// ownFiles reads the files of the finished item of j's own add o by its id; not
// ok when it is not finished or cannot be read now.
func (p *pass) ownFiles(ctx context.Context, o keep.Dispatch, rel core.Release, now time.Time) (a debrid.KeepInventory, files []debrid.KeepFile, ok bool) {
	if p.load(ctx, now) != nil {
		return a, nil, false
	}
	i := slices.IndexFunc(p.accounts, func(a debrid.KeepInventory) bool {
		return a.ProviderID == o.ProviderID && a.Fingerprint == o.AccountFP && a.CredentialFP == o.CredentialFP
	})
	// A pass that read its accounts before the add was authorized cannot
	// settle it.
	if i < 0 || p.readAt.Before(o.AuthorizedAt) {
		return a, nil, false
	}
	a = p.accounts[i]
	ctx = debrid.WithKeepRequests(ctx, 4) // an item's state, and its files in two
	budget := probes{prefix: sha256.New()}
	for _, it := range a.Items[o.ContentKey] {
		if it.ID == o.ItemID {
			if state, err := p.itemState(ctx, a, o.ContentKey, it, &budget); err != nil || budget.exhausted || state != debrid.ObservedFinished {
				return a, nil, false
			}
		}
	}
	// The detail read answers only for this item, with this content,
	// finished.
	budget.candidate(rel, nil)
	files, err := p.files(ctx, a, o.ContentKey, o.ItemID, &budget)
	return a, files, err == nil && !budget.exhausted && current(p.accounts)
}

// failOwn ends j's own add o, whose finished item is of no use to its title.
func (p *pass) failOwn(ctx context.Context, j keep.Job, o keep.Dispatch) runner.Result {
	c, found, err := p.Claim(ctx, o.ClaimID, o.InstallID, o.ProviderID, o.CredentialFP, o.ContentKey)
	if err != nil {
		return runner.Result{Err: err}
	}
	in := &keep.Settlement{DispatchID: o.ID, Reading: keep.Reading{State: keep.ReadAdoption, At: p.readAt, Item: keep.ItemUnusable, ItemID: o.ItemID}}
	if found {
		in.Claim = claimEvidence(c)
	}
	return runner.Result{Settle: in, Coverage: j.Coverage}
}

// chosenBy is the story of a file that KeepChoose took for a release with this
// target: the target's number, which the file has also when the episode got
// another one since (keep.Binding.Story).
func chosenBy(s keep.Story, c *core.ReleaseTarget) keep.Story {
	if c == nil || c.Episode <= 0 || s.Episode <= 0 {
		return s
	}
	if s.Season, s.Episode, s.Absolute = c.Season, c.Episode, c.AbsoluteEpisode; c.CanonicalEpisode > 0 {
		s.Season, s.Episode = c.CanonicalSeason, c.CanonicalEpisode
	}
	return s
}

// elsewhere is the step of a job whose title's key is another episode's now, or
// nobody's: it waits, and binds nothing. An own add whose item has finished
// would wait with it for as long, and keep the owner's Search away (ErrBusy).
// It ends keep.StopLimit after its send. The item stays on the account, where
// the title finds it again by its content.
func (p *pass) elsewhere(ctx context.Context, j keep.Job) runner.Result {
	waits := runner.Result{Verdict: runner.Renumbered}
	if p.Claim == nil {
		return waits
	}
	open, err := p.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey)
	if err != nil {
		return runner.Result{Err: err}
	}
	now, err := p.Store.DatabaseTime(ctx)
	if err != nil {
		return runner.Result{Err: err}
	}
	for _, o := range open {
		if o.Unreadable || o.JobID != j.ID || !o.Followed() || !o.Charged || o.ItemID == "" || now.Before(o.AuthorizedAt.Add(keep.StopLimit)) {
			continue
		}
		rel := core.Release{Protocol: core.ProtocolTorrent, ID: o.ReleaseID, InfoHash: o.ContentKey}
		if _, _, ok := p.ownFiles(ctx, o, rel, now); ok {
			r := p.failOwn(ctx, j, o)
			if r.Settle != nil && j.Kind == keep.JobSeason {
				r.Settle.Unusable = keep.AttemptUnfit
			}
			return r
		}
	}
	return waits
}

// downloads reports whether the server starts downloads now.
func (p *pass) downloads() bool { return p.Download != nil && p.Download() }

func (p *pass) send(ctx context.Context, j keep.Job, t *core.Title, a debrid.KeepInventory, rel core.Release, search *keep.HistorySearch) (debrid.KeepReceipt, keep.Dispatch, error) {
	ctx, cancel := context.WithTimeout(ctx, core.DebridProviderTimeout)
	defer cancel()
	var row keep.Dispatch
	private := rel.Private || core.PrivateHashSeen(rel.InfoHash)
	content := func(ctx context.Context) (debrid.KeepContent, error) {
		if p.unlisted[keep.OpenContent{ContentKey: rel.InfoHash, AccountFP: a.Fingerprint}] {
			return debrid.KeepContent{}, debrid.ErrFilesIncomplete
		}
		_, c, err := p.known(ctx, rel.InfoHash, rel.ID)
		return c, err
	}
	q := debrid.KeepAdd{Purpose: debrid.KeepPurposeNew, Release: rel, Title: t, Download: !private && p.downloads(), AllowDownload: p.downloads, Content: content, Sends: j.Adds}
	q.Authorize = func(ctx context.Context, req debrid.KeepDispatch) error {
		if !req.CachedOnly && !p.downloads() {
			return keep.ErrStale
		}
		if req.CredentialFP != a.CredentialFP || !current(p.accounts) {
			return keep.ErrStale
		}
		var target string
		if rel.Target != nil {
			b, err := json.Marshal(rel.Target)
			if err != nil {
				return err
			}
			target = string(b)
		}
		var err error
		row, err = p.Store.BeginDispatch(ctx, keep.Dispatch{
			ProviderID: a.ProviderID, ProviderKind: a.Kind, AccountFP: a.Fingerprint, CredentialFP: req.CredentialFP,
			ContentKey: req.InfoHash, ReleaseID: rel.ID, ReleaseName: rel.Name, ReleaseSize: rel.Size, Private: private || req.Private, Target: target,
			Purpose: req.Purpose, CachedOnly: req.CachedOnly, ClaimID: req.ClaimID, InstallID: p.InstallID,
			JobID: j.ID, KeepID: j.KeepID, TitleKey: j.TitleKey, Node: j.OwnerNode,
			Search: search,
		})
		return err
	}
	q.AuthorizeSelect = func(ctx context.Context, sel debrid.KeepSelection) error {
		return p.bindSelection(ctx, j, row.ID, sel)
	}
	receipt, err := p.Add(ctx, a.ProviderID, q)
	return receipt, row, err
}

func (p *pass) bindSelection(ctx context.Context, j keep.Job, id string, sel debrid.KeepSelection) error {
	// A renewal may have advanced the revision since the step started.
	live, err := p.Store.Job(ctx, j.ID)
	if err != nil {
		return err
	}
	if live.OwnerNode != j.OwnerNode || !current(p.accounts) || j.Kind == keep.JobSeason && p.barred(j.TitleKey, j.ResumeRelease) {
		return keep.ErrStale
	}
	if err = p.Store.CheckLease(ctx, live); err != nil {
		return err
	}
	_, err = p.Store.BindSelection(ctx, id, sel.ItemID, sel.FileIDs)
	return err
}

// resume finishes the file selection of the add d. For a picked job (Run
// checked d with Resume.dispatched), and for a season's, the release carries the
// record's target and its sticky private flag.
func (p *pass) resume(ctx context.Context, j keep.Job, d keep.Dispatch, profile string) runner.Result {
	r := runner.Result{Coverage: j.Coverage}
	// ended closes the add as failed, as it would have at its answer.
	ended := func() runner.Result {
		at, err := p.Store.DatabaseTime(ctx)
		if err != nil {
			return runner.Result{Err: err}
		}
		r.Err, r.Settle = nil, &keep.Settlement{DispatchID: d.ID, Reading: keep.Reading{State: keep.ReadAdoption, At: at, Item: keep.ItemUnusable, ItemID: d.ItemID}}
		return r
	}
	season := j.Kind == keep.JobSeason
	// unfit closes it so for a rule of the title, which says nothing of the
	// release to a season.
	unfit := func() runner.Result {
		if r = ended(); season && r.Settle != nil {
			r.Settle.Unusable = keep.AttemptUnfit
		}
		return r
	}
	if season && p.barred(j.TitleKey, j.ResumeRelease) {
		return unfit()
	}
	stop := func(reason string) runner.Result {
		at, err := p.Store.DatabaseTime(ctx)
		if err != nil {
			return runner.Result{Err: err}
		}
		slog.Warn("keep: selection stopped", "dispatch", d.ID, "reason", reason)
		until, failed := d.Stopped(reason, debrid.KeepStopUntil(r.Err, at), !p.downloads(), at)
		if failed {
			if r = ended(); r.Settle != nil {
				r.Settle.SelectionStop = reason
			}
			return r
		}
		r.SelectionStop, r.StopUntil = reason, until
		if !runner.IsPermanent(r.Err) {
			r.Verdict = runner.Unverified
		}
		return r
	}
	switch {
	case d.InstallID != p.InstallID:
		return stop(keep.StopInstallation)
	case d.ProviderKind != config.DebridRealDebrid:
		return stop(keep.StopProvider)
	case d.SelectCount >= keep.MaxSelections:
		return stop(keep.StopSelectionsSpent)
	}
	rel := core.Release{Protocol: core.ProtocolTorrent, ID: d.ReleaseID, Name: d.ReleaseName, Size: d.ReleaseSize, InfoHash: d.ContentKey, Private: d.Private}
	var pick Resume
	if (season || j.Reason == keep.ReasonPicked) && json.Unmarshal([]byte(j.ResumeRelease), &pick) == nil {
		rel.Private = rel.Private || pick.Private
		rel.Target = pick.target()
	} else if d.Target != "" {
		if err := json.Unmarshal([]byte(d.Target), &rel.Target); err != nil || rel.Target == nil {
			r.Err = runner.Permanent(errors.New("keep: invalid stored file target"))
			return stop(keep.StopTarget)
		}
	}
	t, untitled := p.title(ctx, j.TitleKey)
	if t == nil {
		return untitled
	}
	content := func(ctx context.Context) (debrid.KeepContent, error) {
		_, c, err := p.known(ctx, d.ContentKey, d.ReleaseID)
		return c, err
	}
	if c, err := content(ctx); err != nil {
		return runner.Result{Err: err}
	} else if c.Dead {
		return ended() // whatever its account says
	}
	if p.WithinLimits != nil {
		// The profile may have changed since the release was ranked.
		if ok, err := p.WithinLimits(t, profile, rel); err != nil {
			return runner.Result{Err: err}
		} else if !ok {
			return unfit()
		}
	}
	var sent bool
	r.Err = p.ResumeSelection(ctx, d.ProviderID, debrid.KeepResume{Sent: &sent,
		ClaimID: d.ClaimID, CredentialFP: d.CredentialFP, ItemID: d.ItemID, SelectCount: d.SelectCount, Release: rel, Title: t,
		AllowDownload: p.Download, Content: content,
		AuthorizeSelect: func(ctx context.Context, sel debrid.KeepSelection) error {
			err := p.bindSelection(ctx, j, d.ID, sel)
			if err == nil {
				d.SelectCount++
			}
			return err
		},
	})
	if sent && p.loaded {
		p.changed(d.AccountFP, d.ContentKey)
	}
	if debrid.KeepContentRefused(r.Err) {
		return ended() // the item holds other or dead content
	}
	if reason := debrid.KeepSelectionStop(r.Err, sent); reason != "" {
		return stop(reason)
	}
	if r.Err == nil {
		r.Verdict = runner.Downloading
	} else {
		if sent {
			r.Settle = &keep.Settlement{DispatchID: d.ID, RetryAt: core.SourceRetryAt(r.Err)}
		}
		if errors.Is(r.Err, debrid.ErrTransport) && (j.Outcome != keep.JobWaiting || j.WaitingSince.IsZero()) {
			slog.Warn("keep: retrying selection", "dispatch", d.ID, "reason", "provider transport failure")
		}
	}
	return r
}

func (p *pass) answer(ctx context.Context, j keep.Job, t *core.Title, a debrid.KeepInventory, rel core.Release, row keep.Dispatch, rc debrid.KeepReceipt, now time.Time, r *runner.Result) {
	in := &keep.Settlement{
		DispatchID: row.ID,
		Receipt: keep.Receipt{
			Outcome: keep.ReceiptOutcome(rc.Outcome), ItemID: rc.ItemID, QueueID: rc.QueueID,
			ClaimID: rc.ClaimID, Origin: keep.ClaimOrigin(rc.Origin), Proof: keep.ClaimProof(rc.Proof),
			Listed: rc.ItemFailed,
		},
	}
	in.CachedOnly = !p.downloads()
	r.Settle = in
	defer func() { in.RetryAt = core.SourceRetryAt(r.Err) }()
	// An add whose login is refused is no add: the account cannot be used, and
	// nothing is said of the release.
	if !rc.Sent || rc.Outcome == debrid.KeepRejected && errors.Is(r.Err, core.ErrDebridAuth) {
		in.Receipt = keep.Receipt{Outcome: keep.ReceiptUnsent}
		return
	}
	// The file request failed but the provider still has our item.
	if rc.SelectionStop != "" {
		in.Receipt.Outcome, in.SelectionStop, in.StopUntil = keep.ReceiptPending, rc.SelectionStop, rc.StopUntil
		return
	}
	switch rc.Outcome {
	case debrid.KeepUncertain:
		at, err := p.Store.DatabaseTime(ctx)
		if err != nil {
			r.Err, r.Settle = err, nil
			return
		}
		in.SentBy = at
	case debrid.KeepReady:
		if rc.ItemID == "" {
			return
		}
		ctx = core.WithIndexerPurpose(core.WithKeptBackground(ctx), core.IndexerPurposeKeep)
		files, err := a.Files(ctx, rel.InfoHash, rc.ItemID)
		var d decision
		if err != nil || p.another(t, rel, files) || !d.addItem(t, rel, a, rc.ItemID, files, now, p.marked) {
			r.Err = err
			return
		}
		if err = p.describe(ctx, &d, rel, files, now); err != nil {
			r.Err = err
			return
		}
		if j.Reason == keep.ReasonPicked {
			d.binding.BoundBy = keep.BoundByPick
		}
		r.Release = vault.Hold(p.Vault, d.hold.VaultKey)
		if !p.verified(ctx, &d) {
			r.Err = keep.ErrStale
			return
		}
		if err = p.protect(ctx, j, a, d.routes[0], rel.InfoHash); err == nil {
			err = d.sealFor(ctx, row)
		}
		if err != nil {
			r.Err = err
			return
		}
		in.Publication = &keep.Publication{Hold: d.hold, Route: d.routes[0], Binding: d.binding, Check: p.publicationCheck(d)}
	}
}

// sealFor makes the stored record private when the add it is published
// through is (decision.seal).
func (d *decision) sealFor(ctx context.Context, o keep.Dispatch) error {
	if !o.Private || d.seal == nil {
		return nil
	}
	return d.seal(ctx, d)
}

func (p *pass) protect(ctx context.Context, j keep.Job, a debrid.KeepInventory, r keep.Route, hash string) error {
	if a.Current != nil && !a.Current() {
		return keep.ErrStale
	}
	return p.Store.ProtectAdoption(ctx, j, keep.ItemRef{InfoHash: hash, ItemID: r.ItemID, CredentialFP: a.CredentialFP}, p.RemovalStarted)
}

// adopt is what a verified match does about the job's own open add. The
// add's own item settles through the add, which then claims it. Any other
// finished copy, on whatever account, publishes as a match, and the add stays
// open for reconciliation: nil with the copies left in d.routes. An item that
// can be the add's own but cannot settle it now waits for reconciliation
// (keep.ErrTitleAddOpen): bound as a match, it would lose its origin. One
// whose claim was never written can be bound as a match all the same. Its
// origin is not restored: the item stays unowned, so Keep never removes it.
func (p *pass) adopt(ctx context.Context, j keep.Job, d *decision) (*keep.Settlement, error) {
	open, err := p.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey)
	if err != nil {
		return nil, err
	}
	copies := d.routes
	for _, o := range open {
		if o.JobID != j.ID {
			continue
		}
		mine := func(r keep.Route) bool {
			return (o.AccountFP == "" || r.AccountFP == o.AccountFP) && (o.ContentKey == "" || o.ContentKey == d.hold.ContentKey) && (o.ItemID == "" || o.ItemID == r.ItemID)
		}
		i := slices.IndexFunc(d.routes, func(r keep.Route) bool { return mine(r) && r.ProviderID == o.ProviderID })
		if i >= 0 && !o.Unreadable && o.Followed() && o.Charged && o.ItemID != "" {
			return p.settleOwn(ctx, j, *d, o, d.routes[i])
		}
		copies = slices.DeleteFunc(slices.Clone(copies), mine)
	}
	if len(copies) == 0 {
		return nil, keep.ErrTitleAddOpen
	}
	d.routes = copies
	for _, r := range copies {
		a, err := p.account(r)
		if err != nil {
			return nil, err
		}
		if err := p.protect(ctx, j, a, r, d.hold.ContentKey); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

// account is the inventory route r was read from.
func (p *pass) account(r keep.Route) (debrid.KeepInventory, error) {
	i := slices.IndexFunc(p.accounts, func(a debrid.KeepInventory) bool {
		return a.ProviderID == r.ProviderID && a.Fingerprint == r.AccountFP
	})
	if i < 0 {
		return debrid.KeepInventory{}, keep.ErrStale
	}
	return p.accounts[i], nil
}

// settleOwn settles the job's add o with its own finished item r.
func (p *pass) settleOwn(ctx context.Context, j keep.Job, d decision, o keep.Dispatch, r keep.Route) (*keep.Settlement, error) {
	a, err := p.account(r)
	if err != nil {
		return nil, err
	}
	if a.CredentialFP != o.CredentialFP || p.Claim == nil {
		return nil, keep.ErrStale
	}
	if err := p.protect(ctx, j, a, r, d.hold.ContentKey); err != nil {
		return nil, err
	}
	if err := d.sealFor(ctx, o); err != nil {
		return nil, err
	}
	c, found, err := p.Claim(ctx, o.ClaimID, o.InstallID, o.ProviderID, o.CredentialFP, o.ContentKey)
	if err != nil {
		return nil, err
	}
	in := &keep.Settlement{
		DispatchID:  o.ID,
		Reading:     keep.Reading{State: keep.ReadAdoption, At: p.readAt, Item: keep.ItemUsable, ItemID: r.ItemID},
		Publication: &keep.Publication{Hold: d.hold, Route: r, Binding: d.binding, Check: p.publicationCheck(d)},
	}
	if found {
		in.Claim = claimEvidence(c)
	}
	return in, nil
}
