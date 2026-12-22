package match

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/vault"
)

func terminal(j keep.Job) map[string]bool {
	spent := make(map[string]bool)
	for _, a := range j.Attempts {
		spent[a.ReleaseID] = keep.Spent(j.Attempts, a.ReleaseID)
	}
	return spent
}

// Continuation appends search notes after settlement. Never let a miss
// overwrite a terminal attempt or the receipt being settled now.
func filterAttempts(notes []keep.Attempt, spent map[string]bool) []keep.Attempt {
	return slices.DeleteFunc(slices.Clone(notes), func(a keep.Attempt) bool { return spent[a.ReleaseID] })
}

func (p *pass) execute(ctx context.Context, j keep.Job, t *core.Title, d decision, now time.Time) runner.Result {
	r := d.result
	spent := terminal(j)
	r.Attempts = filterAttempts(r.Attempts, spent)
	open, err := p.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey)
	if err != nil {
		return runner.Result{Err: err}
	}
	if len(open) != 0 {
		// BeginDispatch admits at most one open add per title of a keep. A
		// finished one of this job was decided before the search (ownAdd).
		if open[0].Downloading(j.ID) {
			r.Verdict = runner.Downloading
			return r
		}
		return runner.Result{Err: keep.ErrTitleAddOpen}
	}
	eligible := false
	i := slices.IndexFunc(d.candidates, func(rel core.Release) bool {
		if rel.Protocol != core.ProtocolTorrent || !torrentHash(rel.TorrentInfoHash()) {
			return false
		}
		eligible = true
		return !spent[rel.ID] && !keep.RefusedContent(j.Attempts, rel.TorrentInfoHash())
	})
	if len(d.candidates) == 0 && j.Reason == keep.ReasonPicked {
		// Never reached (Resume.afterSearch): a pick without its row waits.
		r.Verdict = runner.Retry
		return r
	}
	if i < 0 || j.Adds >= keep.MaxAdds {
		r.Verdict, r.ResumeRelease = runner.NoRelease, ""
		if eligible || j.Adds >= keep.MaxAdds {
			r.Verdict = runner.Exhausted
		}
		return r
	}
	rel := d.candidates[i]
	rel.InfoHash = rel.TorrentInfoHash()
	if r.Search != nil {
		chosen := *r.Search
		chosen.Name, chosen.Size = rel.Name, rel.Size
		if i != 0 && chosen.Why == keep.ChoseBest {
			chosen.Why = keep.ChoseNext
		}
		r.Search = &chosen
	}
	if i != 0 {
		r.ResumeRelease = Resume{Version: 1, Source: rel.IndexerID, Release: rel.ID}.encode()
	}
	r.Verdict = runner.AddsOff
	// Only a disabled or missing provider, or a refusal of this release on
	// that account before anything was sent, lets the next account try. A
	// release every account refused or had off is excluded for the job.
	refused, accounts := false, p.accounts
	if !keep.ValidRelease(rel.InfoHash, rel.Size) {
		// Its own fields cannot be recorded on a dispatch (a negative
		// size): refused on every account before any is asked.
		refused, accounts = true, nil
	}
	for _, a := range accounts {
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < core.DebridProviderTimeout {
			r.Verdict, r.Err, r.Found = runner.Retry, context.DeadlineExceeded, rel.ID
			return r
		}
		receipt, row, err := p.send(ctx, j, a, rel, r.Search)
		// A sibling in this walk must see the new item and choose its own file.
		if receipt.Sent || receipt.Outcome == debrid.KeepReused || receipt.Outcome == debrid.KeepPending {
			p.changed(a.Fingerprint)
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
			r.Attempts = slices.DeleteFunc(r.Attempts, func(a keep.Attempt) bool { return a.ReleaseID == rel.ID })
			p.answer(ctx, j, t, a, rel, row, receipt, now, &r)
			if full {
				r.Settle.AccountFull = true
			}
			return r
		}
		// No row: nothing was sent (Authorize precedes a send). An item
		// already on the account and downloading is followed, never read
		// as a refusal, whatever its error wraps.
		class := debrid.KeepPreSendAbort
		if receipt.Outcome != debrid.KeepPending {
			class = debrid.KeepPreSendOf(err)
		}
		if errors.Is(err, keep.ErrSendsSpent) {
			class = debrid.KeepPreSendSpent
		}
		switch {
		case class == debrid.KeepPreSendRefused:
			refused = true
			r.Verdict, r.Err, r.Found = runner.AddsOff, nil, ""
			continue
		case class == debrid.KeepPreSendSpent:
			r.Verdict, r.Err, r.Found = runner.Exhausted, nil, ""
		case receipt.Outcome == debrid.KeepPending:
			r.Verdict, r.Found = runner.Downloading, ""
		case class == debrid.KeepPreSendOff:
			r.Verdict, r.Err, r.Found = runner.AddsOff, nil, ""
			continue
		}
		return r
	}
	if refused {
		r.Attempts = slices.DeleteFunc(r.Attempts, func(a keep.Attempt) bool { return a.ReleaseID == rel.ID })
		r.Attempts = append(r.Attempts, keep.Attempt{ReleaseID: rel.ID, Outcome: "refused", Content: rel.TorrentInfoHash()})
		r.Verdict, r.Err, r.Found = runner.Refused, nil, rel.ID
	}
	return r
}

// ownAdd decides this job's own followed add o from its own item, before
// any cached decision or search: a finished item is read by its id on the
// account the add went to, listed or not, and its files are judged against
// the title and the release and target the add recorded. Files adoption can
// bind give the decision Run adopts through o. Files it never can (unusable)
// end the add: closed as failed, charged, its release spent, the item left
// on the account, as an answer with such files does (the removal gate keeps
// a failed trial). Anything else is not decided here (false): the item is
// not finished or not readable now, the add is not charged or names no
// item, or it is not the job's pick; reconciliation follows it. A search
// can neither hide the item nor put another release in its place.
func (p *pass) ownAdd(ctx context.Context, j keep.Job, o keep.Dispatch, prior Resume, picked bool, now time.Time) (decision, bool) {
	if o.JobID != j.ID || o.State != keep.DispatchPending || !o.Charged || o.ItemID == "" || p.Claim == nil || picked && !prior.dispatched(o) {
		return decision{}, false
	}
	rel := core.Release{Protocol: core.ProtocolTorrent, ID: o.ReleaseID, Name: o.ReleaseName, Size: o.ReleaseSize, InfoHash: o.ContentKey, Private: o.Private}
	if picked {
		rel.IndexerID, rel.Private = prior.Source, o.Private || prior.Private
	}
	if o.Target != "" && json.Unmarshal([]byte(o.Target), &rel.Target) != nil {
		return decision{}, false
	}
	t, err := p.Title(ctx, j.TitleKey)
	if err != nil || t == nil || t.Key != j.TitleKey || t.IsFutureRelease(now) {
		return decision{}, false // Run reports it
	}
	if !p.loaded || len(p.reload) > 0 {
		if p.load(ctx, now) != nil {
			return decision{}, false
		}
	}
	i := slices.IndexFunc(p.accounts, func(a debrid.KeepInventory) bool {
		return a.ProviderID == o.ProviderID && a.Fingerprint == o.AccountFP && a.CredentialFP == o.CredentialFP
	})
	// A pass that read its accounts before the add was authorized cannot
	// settle it.
	if i < 0 || p.readAt.Before(o.AuthorizedAt) {
		return decision{}, false
	}
	a := p.accounts[i]
	if slices.ContainsFunc(a.Items[o.ContentKey], func(it debrid.KeepItem) bool { return it.ID == o.ItemID && it.Pending }) {
		return decision{}, false
	}
	// The detail read answers only for this item, with this content,
	// finished.
	budget := probes{left: 1, prefix: sha256.New()}
	budget.candidate(rel, nil)
	files, err := p.files(ctx, a, o.ContentKey, o.ItemID, &budget)
	if err != nil || !current(p.accounts) {
		return decision{}, false
	}
	d := decision{uncached: true}
	if d.addItem(t, rel, a, o.ItemID, files, now) {
		if p.describe(ctx, &d, rel, files, now) != nil {
			return decision{}, false
		}
		if picked {
			d.binding.BoundBy = keep.BoundByPick
		}
		d.result = runner.Result{Verdict: runner.Matched, Coverage: j.Coverage, PickPrivate: picked && rel.Private,
			Attempts: []keep.Attempt{{ReleaseID: rel.ID, Outcome: "matched"}}}
		return d, true
	}
	if !unusable(t, rel, files) {
		return decision{}, false
	}
	c, found, err := p.Claim(ctx, o.ClaimID, o.InstallID, o.ProviderID, o.CredentialFP, o.ContentKey)
	if err != nil {
		return decision{result: runner.Result{Err: err}}, true
	}
	in := &keep.Settlement{DispatchID: o.ID, Reading: keep.Reading{State: keep.ReadAdoption, At: p.readAt, Item: keep.ItemUnusable, ItemID: o.ItemID}}
	if found {
		in.Claim = claimEvidence(c)
	}
	d.result = runner.Result{Settle: in, Coverage: j.Coverage}
	return d, true
}

func (p *pass) send(ctx context.Context, j keep.Job, a debrid.KeepInventory, rel core.Release, search *keep.HistorySearch) (debrid.KeepReceipt, keep.Dispatch, error) {
	ctx, cancel := context.WithTimeout(ctx, core.DebridProviderTimeout)
	defer cancel()
	var row keep.Dispatch
	private := rel.Private || core.PrivateHashSeen(rel.InfoHash)
	canDownload := func() bool {
		return !private && !core.PrivateHashSeen(rel.InfoHash) && p.Download != nil && p.Download()
	}
	q := debrid.KeepAdd{Purpose: debrid.KeepPurposeNew, Release: rel, Download: canDownload(), AllowDownload: canDownload, Sends: j.Adds}
	q.Authorize = func(ctx context.Context, req debrid.KeepDispatch) error {
		if !req.CachedOnly && !canDownload() {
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
			ContentKey: req.InfoHash, ReleaseID: rel.ID, ReleaseName: rel.Name, ReleaseSize: rel.Size, Private: private, Target: target,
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
	if live.OwnerNode != j.OwnerNode || !current(p.accounts) {
		return keep.ErrStale
	}
	if err = p.Store.CheckLease(ctx, live); err != nil {
		return err
	}
	_, err = p.Store.BindSelection(ctx, id, sel.ItemID, sel.FileIDs)
	return err
}

// resume finishes the file selection of the add d. For a picked job (Run
// checked d with Resume.dispatched) the release carries the pick's stored
// target and its sticky private flag.
func (p *pass) resume(ctx context.Context, j keep.Job, d keep.Dispatch) runner.Result {
	r := runner.Result{Coverage: j.Coverage}
	stop := func(reason string) runner.Result {
		r.SelectionStop = reason
		slog.Warn("keep: selection stopped", "dispatch", d.ID, "reason", reason)
		if !runner.IsPermanent(r.Err) {
			r.Verdict = runner.Unverified
		}
		return r
	}
	switch {
	case d.InstallID != p.InstallID:
		return stop("another installation")
	case d.ProviderKind != config.DebridRealDebrid:
		return stop("unsupported provider")
	case d.SelectCount >= keep.MaxSelections:
		return stop("selections spent")
	}
	rel := core.Release{Protocol: core.ProtocolTorrent, ID: d.ReleaseID, Name: d.ReleaseName, InfoHash: d.ContentKey, Private: d.Private}
	var pick Resume
	if j.Reason == keep.ReasonPicked && json.Unmarshal([]byte(j.ResumeRelease), &pick) == nil {
		rel.Private = rel.Private || pick.Private
		rel.Target = pick.target()
	} else if d.Target != "" {
		if err := json.Unmarshal([]byte(d.Target), &rel.Target); err != nil || rel.Target == nil {
			r.Err = runner.Permanent(errors.New("keep: invalid stored file target"))
			return stop("invalid stored file target")
		}
	}
	var sent bool
	r.Err = p.ResumeSelection(ctx, d.ProviderID, debrid.KeepResume{Sent: &sent,
		ClaimID: d.ClaimID, CredentialFP: d.CredentialFP, ItemID: d.ItemID, SelectCount: d.SelectCount, Release: rel,
		AllowDownload: p.Download,
		AuthorizeSelect: func(ctx context.Context, sel debrid.KeepSelection) error {
			return p.bindSelection(ctx, j, d.ID, sel)
		},
	})
	if sent && p.loaded {
		p.changed(d.AccountFP)
	}
	if debrid.KeepContentRefused(r.Err) {
		// The item holds other content: the add ends as it would have at its
		// answer.
		at, err := p.Store.DatabaseTime(ctx)
		if err != nil {
			return runner.Result{Err: err}
		}
		r.Err, r.Settle = nil, &keep.Settlement{DispatchID: d.ID, Reading: keep.Reading{State: keep.ReadAdoption, At: at, Item: keep.ItemUnusable, ItemID: d.ItemID}}
		return r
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
		},
	}
	r.Settle = in
	defer func() { in.RetryAt = core.SourceRetryAt(r.Err) }()
	if !rc.Sent {
		in.Receipt = keep.Receipt{Outcome: keep.ReceiptUnsent}
		return
	}
	// The file request failed but the provider still has our item.
	if rc.SelectionStop != "" {
		in.Receipt.Outcome, in.SelectionStop = keep.ReceiptPending, rc.SelectionStop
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
		if err != nil || !d.addItem(t, rel, a, rc.ItemID, files, now) {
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
		in.Publication = &keep.Publication{Hold: d.hold, Route: d.routes[0], Binding: d.binding, Check: d.publicationCheck(p.accounts)}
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

// An inventory proves presence only. Only the exact pending item handed
// back to this job can be bound through the open dispatch.
func (p *pass) adopt(ctx context.Context, j keep.Job, d decision) (*keep.Settlement, error) {
	open, err := p.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey)
	if err != nil {
		return nil, err
	}
	var pending *keep.Dispatch
	for i, o := range open {
		if o.JobID != j.ID || !slices.ContainsFunc(d.routes, func(r keep.Route) bool { return r.AccountFP == o.AccountFP }) {
			continue
		}
		if o.Unreadable || o.State != keep.DispatchPending || !o.Charged || o.ItemID == "" || o.ContentKey != d.hold.ContentKey {
			return nil, keep.ErrTitleAddOpen
		}
		pending = &open[i]
		break
	}
	for _, route := range d.routes {
		if pending != nil && (route.ProviderID != pending.ProviderID || route.AccountFP != pending.AccountFP || route.ItemID != pending.ItemID) {
			continue
		}
		i := slices.IndexFunc(p.accounts, func(a debrid.KeepInventory) bool {
			return a.ProviderID == route.ProviderID && a.Fingerprint == route.AccountFP
		})
		if i < 0 || pending != nil && p.accounts[i].CredentialFP != pending.CredentialFP {
			return nil, keep.ErrStale
		}
		if err := p.protect(ctx, j, p.accounts[i], route, d.hold.ContentKey); err != nil {
			return nil, err
		}
		if pending == nil {
			continue
		}
		if p.Claim == nil {
			return nil, keep.ErrStale
		}
		if err := d.sealFor(ctx, *pending); err != nil {
			return nil, err
		}
		c, found, err := p.Claim(ctx, pending.ClaimID, pending.InstallID, pending.ProviderID, pending.CredentialFP, pending.ContentKey)
		if err != nil {
			return nil, err
		}
		in := &keep.Settlement{
			DispatchID:  pending.ID,
			Reading:     keep.Reading{State: keep.ReadAdoption, At: p.readAt, Item: keep.ItemUsable, ItemID: route.ItemID},
			Publication: &keep.Publication{Hold: d.hold, Route: route, Binding: d.binding, Check: d.publicationCheck(p.accounts)},
		}
		if found {
			in.Claim = claimEvidence(c)
		}
		return in, nil
	}
	if pending != nil {
		return nil, keep.ErrTitleAddOpen
	}
	return nil, nil
}
