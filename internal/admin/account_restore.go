package admin

import (
	"context"
	"crypto/rand"
	"errors"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/debrid"
)

type AccountRestorePlan struct {
	ProviderID, Token string
	Rows              []AccountRestoreRow
	// MayDownload: what is no longer cached starts to download on this
	// account and stays there. With the server's downloads off, Apply needs
	// the person's agreement.
	MayDownload bool
}

// AccountRestoreChoice is what the person chose. Without Rows, Apply goes on
// with an unfinished restore.
type AccountRestoreChoice struct {
	Rows []int // of the plan
	// MayDownload is the person's agreement to downloads, for this restore
	// only. It stays with the token and is never assumed.
	MayDownload bool
}

type AccountRestoreRow struct {
	Filename, Hash, Action, Outcome string
	// Action is "add", "private", "duplicate" or a debrid.RestoreAction.
	Reason string // of an action or an outcome that needs one
	// added: this restore has added it, or found it added by an earlier one.
	added bool
}

// canChoose reports a row a restore can do something about.
func (r AccountRestoreRow) canChoose() bool {
	return r.Action == "add" || r.Action == string(debrid.RestoreActSelect)
}

// mayAdd reports a row that was shown as one to add, and was not added yet.
func (r AccountRestoreRow) mayAdd() bool { return r.Action == "add" && !r.added }

// accountRestorer is one restore run (debrid.AccountRestore).
type accountRestorer interface {
	Restore(hash, name string, add bool) (outcome debrid.RestoreOutcome, reason, stop error)
	Sent() int
	// Listing is what a run that goes on starts from.
	Listing() *debrid.RestoreListing
	Close()
}

// AccountRestoreResult is what one Apply did. The restore is finished when
// Remaining is 0. Each chosen row has an Outcome, and a Reason unless it
// speaks for itself. Otherwise Apply with Token and no rows, not before
// GoesOn, goes on with the remaining rows and repeats none. Rows whose item
// is there and still needs something come last, and so does a row that ended
// a run with an error, so they hold up no other.
type AccountRestoreResult struct {
	Rows            []AccountRestoreRow
	Sent, Remaining int // adds sent since the plan; chosen rows not decided yet
	Token           string
	GoesOn          time.Time
}

type restorePreview struct {
	backup              string
	open                []int // rows left by an Apply that did not finish
	sent                int
	mayDownload         bool
	listing             *debrid.RestoreListing // of the last Apply
	plan                AccountRestorePlan
	owner               int64
	expires             time.Time
	account, credential string
}

var errRestorePlan = errors.New("account restore changed or expired, preview again")

func (b *AccountBackups) restoreAccount(ctx context.Context, provider string) (debrid.Observation, map[string]debrid.RestoreAction, error) {
	o := b.read(ctx, provider)
	if o.ProviderID != provider || !o.CompleteForRestore() {
		return o, nil, errors.Join(debrid.ErrListIncomplete, o.Err)
	}
	listed, err := b.actions(ctx, o)
	return o, listed, err
}

// Plan replaces any earlier confirmation for this backup. Keep a private
// snapshot so the caller can choose indices but cannot change the rows.
func (b *AccountBackups) Plan(ctx context.Context, id, provider string) (AccountRestorePlan, error) {
	var plan AccountRestorePlan
	owner, err := backupOwner(ctx)
	if err != nil {
		return plan, err
	}
	data, err := b.Download(ctx, id)
	if err != nil {
		return plan, err
	}
	rows, err := decodeAccount(data)
	if err != nil {
		return plan, err
	}
	if err := b.can(provider); err != nil {
		return plan, err
	}
	o, listed, err := b.restoreAccount(ctx, provider)
	var private map[string]bool
	marked := map[string]bool{} // by the backup, on any row of the torrent
	sizes := map[string]int64{} // the largest of the torrent's rows that are from this kind of account
	if err == nil {
		hashes := make([]string, len(rows))
		for i, r := range rows {
			hashes[i] = r.Hash
			marked[r.Hash] = marked[r.Hash] || r.Private
			if r.Provider == o.Kind {
				sizes[r.Hash] = max(sizes[r.Hash], r.Size)
			}
		}
		private, err = b.private(ctx, hashes)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.plans, id)
	if err != nil {
		return plan, err
	}
	plan.ProviderID, plan.MayDownload = provider, b.mayDownload(provider)
	open, inPart := false, o.InPart()
	seen := make(map[string]bool, len(rows))
	for _, r := range rows {
		if seen[r.Hash] {
			// One torrent is one choice, whatever the names are.
			plan.Rows = append(plan.Rows, AccountRestoreRow{Filename: r.Filename, Hash: r.Hash, Action: "duplicate", Reason: "same torrent as another row"})
			continue
		}
		seen[r.Hash] = true
		row := AccountRestoreRow{Filename: r.Filename, Hash: r.Hash, Action: string(listed[r.Hash])}
		if private := marked[r.Hash] || private[r.Hash]; private && row.Action == "" {
			row.Action, row.Reason = "private", debrid.ErrRestorePrivate.Error()
		} else if private && row.Action == string(debrid.RestoreActSelect) {
			row.Action, row.Reason = string(debrid.RestoreActWaiting), debrid.ErrRestorePrivate.Error()
		} else if row.Action == "" {
			row.Action = "add"
		} else if row.Action == string(debrid.RestoreActPresent) && inPart(r.Hash, sizes[r.Hash]) {
			row.Action, row.Reason = string(debrid.RestoreActPartial), debrid.ErrRestorePartial.Error()
		}
		open = open || row.canChoose()
		plan.Rows = append(plan.Rows, row)
	}
	if !open {
		return plan, nil
	}
	now := b.now()
	if b.plans == nil {
		b.plans = make(map[string]restorePreview)
	}
	for key, p := range b.plans {
		if !now.Before(p.expires) {
			delete(b.plans, key)
		}
	}
	if len(b.plans) >= maxImportPreviews {
		return AccountRestorePlan{}, errors.New("too many account previews")
	}
	plan.Token = rand.Text()
	b.plans[id] = restorePreview{backup: id, plan: plan, owner: owner, expires: now.Add(providerImportTTL), account: o.AccountFP, credential: o.CredentialFP}
	plan.Rows = slices.Clone(plan.Rows)
	return plan, nil
}

func (b *AccountBackups) consume(ctx context.Context, token string) (restorePreview, error) {
	owner, err := backupOwner(ctx)
	if err != nil {
		return restorePreview{}, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for id, p := range b.plans {
		if p.plan.Token == token && p.owner == owner {
			delete(b.plans, id)
			if b.now().Before(p.expires) {
				return p, nil
			}
		}
	}
	return restorePreview{}, errRestorePlan
}

// Apply restores the chosen rows of a plan, or goes on with an unfinished
// restore when no rows are chosen. It consumes the token before the account is
// read again. A row that cannot be restored has its own outcome and stops
// no other. A wait is not an error: the result says when to go on. An error
// ended this Apply; unless the account is another one, the rows it did not
// reach can still be gone on with.
func (b *AccountBackups) Apply(ctx context.Context, token string, choice AccountRestoreChoice) (AccountRestoreResult, error) {
	var out AccountRestoreResult
	p, err := b.consume(ctx, token)
	if err != nil {
		return out, err
	}
	p.mayDownload = p.mayDownload || choice.MayDownload
	rows, chosen := p.plan.Rows, choice.Rows
	if len(p.open) > 0 {
		if chosen != nil {
			return out, errRestorePlan
		}
		chosen = p.open
	} else {
		if len(chosen) == 0 || len(chosen) > len(rows) {
			return out, errRestorePlan
		}
		for _, i := range chosen {
			if i < 0 || i >= len(rows) || !rows[i].canChoose() || rows[i].Outcome != "" {
				return out, errRestorePlan
			}
			rows[i].Outcome = string(debrid.RestoreSkipped)
		}
	}
	left, stop := b.restore(ctx, &p, chosen)
	out = AccountRestoreResult{Rows: slices.Clone(rows), Sent: p.sent, Remaining: len(left)}
	now := b.now()
	at, waits := debrid.RestoreGoesOn(stop, now)
	switch {
	case stop == nil:
		at = now.Add(debrid.RestoreRetry) // rows are open on their own account
	case waits && ctx.Err() == nil:
		stop = nil
	default:
		at = now
	}
	if len(left) == 0 {
		return out, stop
	}
	if errors.Is(stop, debrid.ErrRestoreAccount) {
		return out, stop
	}
	p.open, p.plan.Token, p.expires = left, rand.Text(), at.Add(providerImportTTL)
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, newer := b.plans[p.backup]; newer {
		return out, errors.Join(stop, errRestorePlan) // previewed again meanwhile
	}
	b.plans[p.backup] = p
	out.Token, out.GoesOn = p.plan.Token, at
	return out, stop
}

// restore works through the chosen rows and returns the ones not decided.
func (b *AccountBackups) restore(ctx context.Context, p *restorePreview, chosen []int) (left []int, stop error) {
	run, err := b.begin(ctx, debrid.RestoreStart{ProviderID: p.plan.ProviderID, AccountFP: p.account, CredentialFP: p.credential, MayDownload: p.mayDownload, Listing: p.listing})
	if err != nil {
		return chosen, err
	}
	defer run.Close()
	defer func() { p.sent, p.listing = p.sent+run.Sent(), run.Listing() }()
	for n, i := range chosen {
		row, sent := &p.plan.Rows[i], run.Sent()
		outcome, reason, stop := run.Restore(row.Hash, row.Filename, row.mayAdd())
		// Not of an add that the account turned away: that row may be added later.
		row.added = row.added || run.Sent() > sent || outcome == debrid.RestoreChoosing || outcome == debrid.RestoreUnread
		row.Outcome, row.Reason = string(outcome), ""
		if reason != nil {
			row.Reason = reason.Error()
		}
		if outcome.OpenAfter(stop) {
			if _, waits := debrid.RestoreGoesOn(stop, b.now()); waits && outcome == debrid.RestoreSkipped {
				return slices.Concat(chosen[n:], left), stop // it keeps its place
			}
			left = append(left, i) // an error may last: the others go first
		}
		if stop != nil {
			return slices.Concat(chosen[n+1:], left), stop
		}
	}
	return left, nil
}
