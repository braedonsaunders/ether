package debrid

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// Keep add receipts.
//
// AcquireForKeep reports what it did on every path (KeepReceipt): whether
// an add request left, how the acquisition ended, the item it made or
// used and the file the adapter returned. Nothing in production calls it
// yet.

// KeepOutcome is how a Keep add ended.
type KeepOutcome string

const (
	// KeepUnsent: no add request left. An item the request looked at,
	// if any, was on the account before.
	KeepUnsent KeepOutcome = "unsent"
	// KeepReused: no add request left; an item already on the account is
	// ready and the adapter returned its file.
	KeepReused KeepOutcome = "reused"
	// KeepRejected: the add left and the provider answered that it made
	// nothing.
	KeepRejected KeepOutcome = "rejected"
	// KeepUncertain: the add left and its outcome was not settled (no
	// answer, an answer that could not be read, or a stop before any item
	// was known), or the acquisition ended on an item it names by no id or
	// by a link, whether or not an add left. The error is then the
	// adapter's own (nil where the adapter succeeded).
	KeepUncertain KeepOutcome = "uncertain"
	// KeepInterrupted: the add left, the item is known, and this side
	// stopped following it (a dispatch guard or the lane refused a later
	// request, the caller stopped waiting, a Play took the hash over). The
	// provider said nothing against the item.
	KeepInterrupted KeepOutcome = "interrupted"
	// KeepPending: an item (or a provider queue entry) holds the release
	// and is not ready yet.
	KeepPending KeepOutcome = "pending"
	// KeepReady: the add left, the item is ready and the adapter returned
	// its file.
	KeepReady KeepOutcome = "ready"
	// KeepFailed: the add left, the item is known, and the provider gave a
	// definite failure for it (dead, failed, wrong content, a refused
	// file). The item may still be on the account.
	KeepFailed KeepOutcome = "failed"
)

// KeepReceiptFile is the file the adapter returned: its path normalized
// as Keep's inventory normalizes paths ("" when that reads as a link or is
// the payload's own link), and its size.
type KeepReceiptFile struct {
	Path string
	Size int64
}

// KeepReceipt is what one Keep add did. It carries no payload.
type KeepReceipt struct {
	// Sent: an add request passed the dispatch guard and was handed to
	// the HTTP client. It does not confirm the provider received it.
	Sent    bool
	Outcome KeepOutcome
	// ProviderID and Kind name the configured account; CredentialFP is the
	// account's credential fingerprint (the claims record's account_fp),
	// not Keep's user fingerprint. The two are never equal by assumption.
	ProviderID, Kind, CredentialFP string
	InfoHash                       string
	// Purpose is the add's purpose, as the request gave it.
	Purpose string
	// ClaimID is the claims record row of the add request that left; ""
	// when none left.
	ClaimID string
	// ItemKind is "torrent" or "queued" (a TorBox queue entry, QueueID).
	// ItemID and QueueID are the ids the adapter used, in different
	// namespaces and never mixed.
	ItemKind, ItemID, QueueID string
	// Origin and Proof are the add answer's provenance on its claim
	// ("created", "reconciled", "reused", "unknown"); empty when no add
	// left.
	Origin, Proof string
	// Chosen is the file the adapter returned in its payload; zero when
	// the acquisition returned none.
	Chosen KeepReceiptFile
}

var (
	// ErrKeepInvalid is a Keep add request that cannot be admitted as
	// asked (a hash that is not a v1 info hash). Nothing was sent.
	ErrKeepInvalid = errors.New("debrid: invalid Keep add")
)

// keepNoteResult ends one acquisition attempt of the admitted Keep add in
// ctx (acquireUnderHash): it records the attempt's innermost result, before
// a takeover or a later step (the link, the answer cache) converts or
// drops it, with the adds the attempt sent. A re-add is a new attempt.
func keepNoteResult(ctx context.Context, got *Acquired, err error) {
	t := keepTicketOf(ctx)
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.result = keepResult{err: err, from: t.mark, to: len(t.adds)}
	t.mark = len(t.adds)
	if got != nil {
		t.result.itemID = got.TorrentID
	}
	if id := pendingTorrent(err); id != "" {
		t.result.itemID = id
	}
	if q, ok := pendingQueue(err); ok {
		t.result.queueID = q.queuedID
	}
}

// keepNoteNoItem records that the provider answered the add and its answer
// proves it made nothing (keepAddRejected's classification).
func keepNoteNoItem(ctx context.Context) {
	if t := keepTicketOf(ctx); t != nil {
		t.mu.Lock()
		t.noItem = true
		t.mu.Unlock()
	}
}

// keepLinkLike reports v, an id or a path, as one the receipt does not
// carry. It is judged in every form it can be carried in, trimmed as given
// and trimmed again after Keep's inventory normalizes it as a path: in
// either it reads as a link (an absolute or scheme-relative URL), or it is
// the payload's own link or URL, normalized the same way.
func keepLinkLike(v string, p Payload) bool {
	norm := func(s string) string { return strings.TrimSpace(keepPath(strings.TrimSpace(s))) }
	for _, f := range []string{strings.TrimSpace(v), norm(v)} {
		if strings.Contains(f, "://") || strings.HasPrefix(f, "//") {
			return true
		}
	}
	for _, l := range []string{p.Link, p.URL} {
		if l := norm(l); l != "" && norm(v) == l {
			return true
		}
	}
	return false
}

// keepResult is one acquisition attempt's innermost result: the item or
// the queue entry, the error as the provider returned it and the adds the
// attempt sent (the ticket's adds[from:to]).
type keepResult struct {
	itemID, queueID string
	err             error
	from, to        int
}

// keepAddAnswer is an add's claim and answer, read under its lock.
type keepAddAnswer struct {
	claimID, origin, proof string
	acked                  bool
	kind, itemID, altID    string
}

func keepAnswerOf(a *claimAttempt) keepAddAnswer {
	a.mu.Lock()
	defer a.mu.Unlock()
	return keepAddAnswer{claimID: a.id, origin: a.origin, proof: a.proof, acked: a.state == claimAcked,
		kind: a.itemKind, itemID: a.itemID, altID: a.altID}
}

// receipt builds the add's receipt from the ticket and how the acquisition
// ended. err is the final error; stopped reports that the caller's context
// ended.
//
// The receipt reports the item the last attempt ended on: its id from the
// attempt's result, else from the last add the attempt sent that the
// provider answered. Its claim is the claim of the add whose answer named
// that item; with no item named, the last add's. Chosen is the file of the
// payload the adapter returned. Every id and the path pass keepLinkLike
// here.
func (t *keepTicket) receipt(r KeepReceipt, p Payload, err error, stopped bool) KeepReceipt {
	t.mu.Lock()
	adds, res, noItem := slices.Clone(t.adds), t.result, t.noItem
	r.Sent, r.Purpose = t.sent, t.purpose
	t.mu.Unlock()
	answers := make([]keepAddAnswer, len(adds))
	for i, a := range adds {
		answers[i] = keepAnswerOf(a)
	}
	attempt := answers[res.from:res.to]
	r.ItemID, r.QueueID = res.itemID, res.queueID
	for i := len(attempt) - 1; i >= 0 && r.ItemID == "" && r.QueueID == ""; i-- {
		switch a := attempt[i]; {
		case !a.acked:
		case a.kind == itemQueued:
			r.QueueID = a.altID
		default:
			r.ItemID = a.itemID
		}
	}
	if err == nil {
		r.ItemID = p.TorrentID
		if r.Chosen = (KeepReceiptFile{Path: keepPath(p.Path), Size: p.Size}); keepLinkLike(p.Path, p) {
			r.Chosen.Path = ""
		}
	}
	unsafeID := keepLinkLike(r.ItemID, p) || keepLinkLike(r.QueueID, p)
	// The claim of the add whose answer named the reported item; with none
	// named, the last add's.
	claim := -1
	for i := len(answers) - 1; i >= 0; i-- {
		a := answers[i]
		if a.acked && (a.kind == itemQueued && a.altID != "" && a.altID == r.QueueID || a.kind != itemQueued && a.itemID != "" && a.itemID == r.ItemID) {
			claim = i
			break
		}
	}
	if claim < 0 && r.ItemID == "" && r.QueueID == "" && len(answers) > 0 {
		claim = len(answers) - 1
	}
	if claim >= 0 {
		a := answers[claim]
		r.ClaimID, r.Origin, r.Proof = a.claimID, a.origin, a.proof
	}
	switch {
	case r.ItemID != "":
		r.ItemKind = itemTorrent
	case r.QueueID != "":
		r.ItemKind = itemQueued
	}
	// Pending only as the add answers the caller: an answer turned into
	// another (a private torrent that can never download, a Play that took
	// the hash over) is not pending.
	_, queued := pendingQueue(err)
	pendingNow := pendingTorrent(err) != "" || queued
	known := r.ItemID != "" || r.QueueID != ""
	switch {
	case err == nil && r.Sent:
		r.Outcome = KeepReady
	case err == nil:
		r.Outcome = KeepReused
	case pendingNow && !keepStoppedHere(err, stopped):
		r.Outcome = KeepPending
	case !r.Sent:
		r.Outcome = KeepUnsent
	case noItem:
		r.Outcome = KeepRejected
	case known && keepStoppedHere(err, stopped):
		r.Outcome = KeepInterrupted
	case known && keepDefinite(err):
		r.Outcome = KeepFailed
	default:
		r.Outcome = KeepUncertain
	}
	// The ids are the ones the adapter used. One that reads as a link is
	// not carried: an unsent or rejected outcome stays, any other is open.
	// An outcome that names an item (ready, reused, pending) with no id
	// left is open.
	if unsafeID {
		r.ItemID, r.QueueID, r.ItemKind = "", "", ""
		if r.Outcome != KeepUnsent && r.Outcome != KeepRejected {
			r.Outcome = KeepUncertain
		}
	}
	if (r.Outcome == KeepReady || r.Outcome == KeepReused) && r.ItemID == "" ||
		r.Outcome == KeepPending && r.ItemID == "" && r.QueueID == "" {
		r.Outcome = KeepUncertain
	}
	return r
}

// keepStoppedHere reports an acquisition this side stopped: a dispatch
// guard or the lane refused a request, the caller stopped waiting, or a
// Play took the hash over.
func keepStoppedHere(err error, stopped bool) bool {
	return errors.Is(err, core.ErrBudgetExhausted) || errors.Is(err, errBackgroundUndecided) ||
		stopped && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded))
}

// keepDefinite reports err as a definite failure of a known item: the
// provider answered about it. An interrupted, unanswered, unreadable or
// throttled request is not.
func keepDefinite(err error) bool {
	for _, open := range []error{context.Canceled, context.DeadlineExceeded, core.ErrBudgetExhausted, ErrTransport,
		ErrRateLimited, ErrTransient, errKeepUnconfirmed, errRDAddUnconfirmed, core.ErrSourceUnavailable} {
		if errors.Is(err, open) {
			return false
		}
	}
	for _, definite := range []error{core.ErrNotCached, core.ErrPrivateUncached, ErrGone, ErrBlocked, ErrTooLarge, errNoVideo,
		core.ErrWrongContent, core.ErrReleaseRejected} {
		if errors.Is(err, definite) {
			return true
		}
	}
	return false
}

// isInfoHashV1 reports a lowercase 40-character hex BitTorrent v1 info hash.
func isInfoHashV1(hash string) bool {
	if len(hash) != 40 {
		return false
	}
	for _, c := range hash {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
