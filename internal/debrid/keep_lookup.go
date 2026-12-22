package debrid

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
)

// KeepAnswer is what a by-id lookup learned about one item. The zero value
// is Unknown.
type KeepAnswer uint8

const (
	// KeepUnknown: no answer (a refusal, a failure, a throttle, or an
	// answer that does not name exactly the item asked for).
	KeepUnknown KeepAnswer = iota
	// KeepPresent: the provider named the item, with its hash and state.
	KeepPresent
	// KeepGone: the provider's own answer that it holds no such item.
	KeepGone
	// KeepUnsupported: the kind, or the namespace asked, has no lookup.
	KeepUnsupported
)

// KeepLookup is one by-id lookup's result.
type KeepLookup struct {
	Kind   ItemKind
	Answer KeepAnswer
	// Of an item that is there (KeepPresent): its lowercase v1 info hash, its
	// state, the provider's own word for that state ("" when it says none) and
	// how far its download is in percent, as exactly as the provider tells it
	// (-1 when it does not).
	Hash     string
	State    ObservedState
	Status   string
	Progress float64
	// At is the service's clock just before the request, zero when none was
	// made. It is not the database's: who compares it with times other
	// processes wrote takes the database's time before asking.
	At  time.Time
	Err error // KeepUnknown, KeepUnsupported: why (a retry time intact)
}

// Ended reports that the item asked for as one of hash is of no use any more:
// it is gone, it failed, or its id names another torrent now.
// Whoever records something reads from Answer, State and Hash which of the three
// it is.
func (l KeepLookup) Ended(hash string) bool {
	return l.Answer == KeepGone || l.Answer == KeepPresent && (l.State == ObservedFailed || l.Hash != hash)
}

var (
	errKeepLookupAccount = errors.New("debrid: the account is not configured with these credentials")
	errKeepLookupID      = errors.New("debrid: the provider cannot address this id")
	errKeepLookupAnswer  = errors.New("debrid: the answer does not name the item")
	// errKeepInHistory: only the history names this item's hash (keepNamed).
	errKeepInHistory = errors.New("debrid: the item's hash is in the history")
	// errKeepNotQueued: the queue was read whole and does not hold the entry.
	errKeepNotQueued = fmt.Errorf("debrid: the queue does not hold the entry: %w", errKeepLookupAnswer)
)

// IsKeepUnnamed reports a whole answer about an item, or a whole queue, that
// does not name it, as opposed to a read that failed. It says nothing about
// the item, and asking again may bring the same.
func IsKeepUnnamed(err error) bool { return errors.Is(err, errKeepLookupAnswer) }

// IsKeepNotQueued reports that a queue lookup read the whole queue and the
// entry was not in it (it may have become a torrent), as opposed to a
// lookup that failed.
func IsKeepNotQueued(err error) bool {
	return errors.Is(err, errKeepNotQueued)
}

// KeepCredentials snapshots enabled entries without reading any accounts.
func (s *Service) KeepCredentials() map[string]string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]string, len(s.entries))
	for _, e := range s.entries {
		if cfg := e.config(); cfg.Enabled {
			out[cfg.ID] = e.accountFP()
		}
	}
	return out
}

// KeepAccountConfigured checks the dispatch against configuration alone.
// Unlike entryByID it includes enabled providers that failed to start.
func (s *Service) KeepAccountConfigured(providerID, kind, credentialFP string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, e := range s.entries {
		cfg := e.config()
		if cfg.ID == providerID && cfg.Enabled && cfg.Kind == kind && e.accountFP() == credentialFP {
			return true
		}
	}
	return false
}

// LookupKeepItem asks providerID, configured with credentialFP, about item
// id in namespace kind (a TorBox queue id only in the queue): one request
// (on Offcloud, whose status names no hash, a status request and then the
// cloud history, unless it was read in the last minutes), on the kept background
// lane under a Keep reading's refusals and pacing. It writes nothing Play
// reads. Gone only on the provider's own answer that the item does not
// exist; any other answer that does not name the item is Unknown.
func (s *Service) LookupKeepItem(ctx context.Context, providerID, credentialFP string, kind ItemKind, id string) KeepLookup {
	e := s.entryByID(providerID)
	if e == nil || credentialFP == "" || e.accountFP() != credentialFP {
		return KeepLookup{Err: errKeepLookupAccount}
	}
	_, tb := e.p.(*torBox)
	if !keepPolicies[e.config().Kind].gone || kind != ObservedTorrent && (kind != ObservedQueue || !tb) {
		return KeepLookup{Answer: KeepUnsupported, Err: ErrUnsupported}
	}
	return s.lookupKeepItem(ctx, e, kind, id)
}

// lookupKeepItem is LookupKeepItem on a kind with a listing. On one whose
// answer cannot say that an item is gone (keepPolicy.gone) it shows only an
// item that is there.
func (s *Service) lookupKeepItem(ctx context.Context, e *entry, kind ItemKind, id string) KeepLookup {
	_, ad := e.p.(*allDebrid)
	_, tb := e.p.(*torBox)
	if !keepAddressable(e.p, id) || (ad || tb) && !reKeepNumericID.MatchString(id) {
		return KeepLookup{Kind: kind, Err: errKeepLookupID}
	}
	k, out, at := e.keepKnown(), KeepLookup{}, time.Time{}
	current := func() bool { return s.entryByID(e.config().ID) == e }
	if err := s.readForKeep(ctx, e, current, func(ctx context.Context) error {
		ctx, whole := withKeepWhole(ctx)
		at = s.now()
		out = keepLookup(ctx, e.p, kind, id)
		if _, oc := e.p.(*offcloud); oc && errors.Is(out.Err, errKeepInHistory) {
			if hash, err := s.keepNamed(ctx, e, k, id); err != nil {
				out = KeepLookup{Err: err}
			} else {
				out.Answer, out.Hash, out.Err = KeepPresent, hash, nil
			}
		}
		if !whole.complete() && (out.Err == nil || IsKeepUnnamed(out.Err)) {
			out = KeepLookup{Err: ErrListIncomplete} // an answer in part decides nothing about one item
		}
		return out.Err
	}); err != nil {
		return KeepLookup{Kind: kind, At: at, Err: err}
	}
	out.Kind, out.At = kind, at
	switch {
	case !current(): // the caller sees that for itself; nothing is kept of it
	case out.Answer == KeepPresent:
		k.learn(ObservedItem{kind, id, out.Hash, out.State}, at)
	case out.Answer == KeepGone:
		k.forget(kind, id, at)
	}
	return out
}

// keepLookup reads item id once (see LookupKeepItem). Gone is
// keepNoSuchItem's rule. A queue entry missing from TorBox's queue may have
// become a torrent: Unknown.
func keepLookup(ctx context.Context, p Provider, kind ItemKind, id string) KeepLookup {
	var reply apiReply
	get := apiRequest{method: http.MethodGet, reply: &reply}
	var hash, word string
	var state ObservedState
	progress := -1.0
	gone, err := false, errKeepLookupAnswer // until an answer names the item
	switch p := p.(type) {
	case *realDebrid:
		r, rerr := p.keepInfo(ctx, id, &reply)
		if rerr != nil {
			gone, err = keepNoSuchItem(p, &reply, rerr), rerr
		} else {
			hash, state, err = r.Row.Hash, r.State, nil
			word, progress = r.Row.Status, keepPercent(reply.body, 1, "progress")
		}
	case *torBox:
		if kind == ObservedQueue {
			// The account reading's queue read; a full page, or a torrent
			// row whose id cannot be read (it may be the entry), stays
			// incomplete without the id, never "not queued".
			rows, _, qerr := p.keepQueue(ctx, get)
			err = cmp.Or(qerr, errKeepNotQueued) // until a row names it
			for _, q := range rows {
				if !keepQueuedTorrent(&q.Row) {
					continue
				}
				switch keepTBID(q.Row.ID) {
				case id:
					if !reInfoHash.MatchString(strings.ToLower(q.Row.Hash)) || hash != "" && !strings.EqualFold(hash, q.Row.Hash) {
						return KeepLookup{Err: errKeepLookupAnswer}
					}
					hash, state, err = q.Row.Hash, q.State, nil
				case "":
					if errors.Is(err, errKeepNotQueued) {
						err = ErrListIncomplete
					}
				}
			}
			break
		}
		t, derr := p.keepTorrent(ctx, id, &reply)
		if derr != nil {
			gone, err = keepNoSuchItem(p, &reply, derr), derr
		} else {
			hash, state, err = t.Row.Hash, t.State, nil
			word, progress = t.Row.DownloadState, keepPercent(reply.body, 100, "data", "progress")
		}
	case *allDebrid:
		row, derr := p.keepMagnet(ctx, id, &reply)
		if derr != nil {
			gone, err = keepNoSuchItem(p, &reply, derr), derr
		} else {
			hash, state, err = row.Row.Hash, row.State, nil
			word, progress = keepADTold(reply.body)
		}
	case *offcloud:
		status, statusErr := p.keepStatus(ctx, id, &reply)
		if statusErr != nil {
			gone, err = keepNoSuchItem(p, &reply, statusErr), statusErr
			break
		}
		return KeepLookup{State: classifyKeepRow(keepCloudRow{Status: status}), Status: status, Progress: -1, Err: errKeepInHistory}
	case *debridLink:
		if t, terr := p.keepTorrent(ctx, id); terr == nil {
			hash, state, err = t.Row.HashString, t.State, nil
			if !keepJSONAbsent(t.Row.Status) {
				word = string(t.Row.Status) // a number
			}
			progress = keepPercentOf(t.Row.DownloadPercent, 1)
		} else if !errors.Is(terr, ErrGone) { // not listed says nothing here
			err = terr
		}
	case *torrin:
		job, jerr := p.keepJob(ctx, id, &reply)
		if jerr != nil {
			gone, err = keepNoSuchItem(p, &reply, jerr), jerr
		} else {
			hash, state, word, err = job.Row.InfoHash, job.State, job.Row.Status, nil
		}
	}
	switch hash = strings.ToLower(hash); {
	case gone && err != nil: // and no row named the item
		return KeepLookup{Answer: KeepGone}
	case err == nil && reInfoHash.MatchString(hash):
		return KeepLookup{Answer: KeepPresent, Hash: hash, State: state, Status: word, Progress: progress}
	}
	return KeepLookup{Err: cmp.Or(keepGoneProved(err), errKeepLookupAnswer)}
}

// named reports that a read of the newest page not older than its time names
// the item id, and the hash it gives it.
func (k *keepKnown) named(id string, now time.Time) (hash string, ok bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if !now.Before(k.page.at.Add(keepPageLife)) {
		return "", false
	}
	for _, r := range k.page.rows {
		if r.ID != id {
			continue
		}
		if ok && r.Hash != hash {
			return "", false
		}
		hash, ok = r.Hash, true
	}
	return hash, ok
}

// keepNamed is the hash of an Offcloud item: only the history names it. The
// caller holds the account's slot.
func (s *Service) keepNamed(ctx context.Context, e *entry, k *keepKnown, id string) (string, error) {
	hash, ok := k.named(id, s.now())
	if !ok {
		err := s.readKeepPage(ctx, e, k)
		if hash, ok = k.named(id, s.now()); !ok {
			if err == nil { // a history in part, or out of form, is a read that failed
				err = errKeepLookupAnswer
			}
			return "", err
		}
	}
	return hash, nil
}

// keepPercent is the progress an answer states at path, times what makes it
// percent; -1 when it states none.
func keepPercent(body []byte, times float64, path ...string) float64 {
	raw := json.RawMessage(body)
	for _, name := range path {
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) != nil {
			return -1
		}
		raw = fields[name]
	}
	return keepPercentOf(raw, times)
}

func keepPercentOf(raw json.RawMessage, times float64) float64 {
	n, ok := keepNumber(raw)
	if !ok || n.Sign() < 0 {
		return -1
	}
	f, _ := n.Float64()
	return min(times*f, 100)
}

// keepADTold is what AllDebrid's answer about one magnet says of its state
// and its bytes. A magnet whose size it does not know yet has no progress.
func keepADTold(body []byte) (word string, progress float64) {
	var answer struct {
		Data struct {
			Magnets json.RawMessage `json:"magnets"`
		} `json:"data"`
	}
	type told struct {
		Status           json.RawMessage `json:"status"`
		Downloaded, Size json.RawMessage
	}
	var one []told
	if json.Unmarshal(body, &answer) != nil {
		return "", -1
	}
	raw := answer.Data.Magnets
	if bytes.HasPrefix(raw, []byte("{")) {
		raw = slices.Concat([]byte("["), raw, []byte("]"))
	}
	if json.Unmarshal(raw, &one) != nil || len(one) != 1 {
		return "", -1
	}
	_ = json.Unmarshal(one[0].Status, &word)
	size, ok := keepNumber(one[0].Size)
	if !ok || size.Sign() <= 0 {
		return word, -1
	}
	all, _ := size.Float64()
	return word, keepPercentOf(one[0].Downloaded, 100/all)
}

// keepNoSuchItem reports that err, from p's read of an item by id answered
// with reply, is the provider's own no-such-item answer (keepGone):
// Real-Debrid 404 {"error":"unknown_ressource","error_code":7} and TorBox
// 404 ITEM_NOT_FOUND, measured after a delete; AllDebrid's HTTP 200
// MAGNET_INVALID_ID error (it answers errors with 200), measured on
// 2026-12-23 for a magnet deleted ten days before and for an id that never
// was, "This magnet ID does not exist or is invalid"; as documented and not
// measured, Torrin 404 "job not found"; for Offcloud's status request,
// 404 {"error":"Transfer not found"}. That one is second-hand: Offcloud does
// not document it and it is not measured. An add of a magnet Offcloud still
// holds returns the same item. Debrid-Link has no confirmed item-specific
// absence response.
func keepNoSuchItem(p Provider, reply *apiReply, err error) bool {
	switch p.(type) {
	case *realDebrid:
		return keepGone(reply, err, http.StatusNotFound, func(b []byte) bool {
			var e rdError
			return json.Unmarshal(b, &e) == nil && e.ErrorCode == 7 && e.Error == "unknown_ressource"
		})
	case *torBox:
		return keepGone(reply, err, http.StatusNotFound, func(b []byte) bool {
			var env tbEnvelope
			return json.Unmarshal(b, &env) == nil && env.Error == "ITEM_NOT_FOUND"
		})
	case *allDebrid:
		return keepGone(reply, err, http.StatusOK, func(b []byte) bool {
			var env adEnvelope
			return json.Unmarshal(b, &env) == nil && env.Status == "error" && env.Error.Code == "MAGNET_INVALID_ID"
		})
	case *offcloud:
		return keepGone(reply, err, http.StatusNotFound, func(b []byte) bool {
			var e ocError
			return json.Unmarshal(b, &e) == nil && e.Error == "Transfer not found"
		})
	case *torrin:
		return keepGone(reply, err, http.StatusNotFound, func(b []byte) bool { return torrinErrorMessage(b) == "job not found" })
	}
	return false
}

// keepGone is the one rule for a gone answer, on every provider: the
// answer was read whole (a failed, cut or refused read leaves no body),
// came with status, the status of the provider's no-such-item answer, is
// exactly that answer (match, on the body), and the provider's own
// classifier read it as gone (err) and as nothing else: not auth, plan,
// throttle, transport or blocked.
func keepGone(reply *apiReply, err error, status int, match func([]byte) bool) bool {
	return reply.body != nil && reply.status == status && errors.Is(err, ErrGone) && match(reply.body) &&
		!errors.Is(err, ErrAuth) && !errors.Is(err, ErrRateLimited) && !errors.Is(err, ErrTransport) && !errors.Is(err, ErrBlocked)
}
