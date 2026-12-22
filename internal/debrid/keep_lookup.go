package debrid

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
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
	Answer KeepAnswer
	Hash   string        // KeepPresent: the lowercase v1 info hash
	State  ObservedState // KeepPresent
	Err    error         // KeepUnknown, KeepUnsupported: why (a retry time intact)
	// converting: Real-Debrid still reads the magnet of a KeepPresent item,
	// so no files can be chosen yet.
	converting bool
	files      []File          // Real-Debrid, KeepPresent: its files, nil when they cannot be read
	added      ObservedDisplay // KeepPresent, a torrent: when it was added, zero when not known
}

var (
	errKeepLookupAccount = errors.New("debrid: the account is not configured with these credentials")
	errKeepLookupID      = errors.New("debrid: the provider cannot address this id")
	errKeepLookupAnswer  = errors.New("debrid: the answer does not name the item")
	// errKeepNotQueued: the queue was read whole and does not hold the entry.
	errKeepNotQueued = fmt.Errorf("debrid: the queue does not hold the entry: %w", errKeepLookupAnswer)
)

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
// (on Offcloud, whose status names no hash, a status request and then a
// read of the whole cloud history), on the kept background
// lane under a Keep reading's refusals and pacing. It writes nothing Play
// reads. Gone only on the provider's own answer that the item does not
// exist; any other answer that does not name the item is Unknown.
func (s *Service) LookupKeepItem(ctx context.Context, providerID, credentialFP string, kind ItemKind, id string) KeepLookup {
	e := s.entryByID(providerID)
	if e == nil || credentialFP == "" || e.accountFP() != credentialFP {
		return KeepLookup{Err: errKeepLookupAccount}
	}
	_, ad := e.p.(*allDebrid)
	_, tb := e.p.(*torBox)
	// Debrid-Link has no by-id lookup until its answer to an unknown id is
	// measured: its ids= list can answer with the whole account, so an empty
	// answer proves nothing. Its listing and detail reads are unchanged.
	_, dl := e.p.(*debridLink)
	if dl || !keepPolicies[e.config().Kind].lists || !keepLists(e.p) || kind != ObservedTorrent && (kind != ObservedQueue || !tb) {
		return KeepLookup{Answer: KeepUnsupported, Err: ErrUnsupported}
	}
	if !keepAddressable(e.p, id) || len(id) > 256 || (ad || tb) && !reKeepNumericID.MatchString(id) {
		return KeepLookup{Err: errKeepLookupID}
	}
	var out KeepLookup
	current := func() bool { return s.entryByID(providerID) == e }
	if err := s.readForKeep(ctx, e, current, func(ctx context.Context) error {
		out = keepLookupWhole(ctx, e.p, kind, id)
		return out.Err
	}); err != nil {
		return KeepLookup{Err: err}
	}
	return out
}

// keepLookupWhole is keepLookup by whole answers only.
func keepLookupWhole(ctx context.Context, p Provider, kind ItemKind, id string) KeepLookup {
	ctx, whole := withKeepWhole(ctx)
	out := keepLookup(ctx, p, kind, id)
	if !whole.complete() && (out.Err == nil || IsKeepNotQueued(out.Err)) {
		out = KeepLookup{Err: ErrListIncomplete} // an answer in part decides nothing about one item
	}
	return out
}

// keepLookup reads item id once (see LookupKeepItem). Gone is
// keepNoSuchItem's rule. A queue entry missing from TorBox's queue may have
// become a torrent: Unknown.
func keepLookup(ctx context.Context, p Provider, kind ItemKind, id string) KeepLookup {
	var reply apiReply
	get := apiRequest{method: http.MethodGet, reply: &reply}
	var hash string
	var state ObservedState
	converting := false
	var files []File
	gone, err := false, errKeepLookupAnswer // until an answer names the item
	switch p := p.(type) {
	case *realDebrid:
		r, rerr := p.keepInfo(ctx, id, &reply)
		if rerr != nil {
			gone, err = keepNoSuchItem(p, &reply, rerr), rerr
		} else {
			hash, state, err = r.Row.Hash, r.State, nil
			converting = r.Row.Status == "magnet_conversion"
			if rows, ferr := keepRDFileRows(r.Row.Files); ferr == nil {
				files = rdFiles(&rdInfo{Files: rows})
			}
		}
	case *torBox:
		if kind == ObservedQueue {
			// The account reading's queue read; a full page, or a torrent
			// row whose id cannot be read (it may be the entry), stays
			// incomplete without the id, never "not queued".
			rows, qerr := p.keepQueue(ctx, get)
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
		}
	case *allDebrid:
		row, derr := p.keepMagnet(ctx, id, &reply)
		if derr != nil {
			gone, err = keepNoSuchItem(p, &reply, derr), derr
		} else {
			hash, state, err = row.Row.Hash, row.State, nil
		}
	case *offcloud:
		status, statusErr := p.keepStatus(ctx, id, &reply)
		if statusErr != nil {
			gone, err = keepNoSuchItem(p, &reply, statusErr), statusErr
			break
		}
		// The hash is in the history only.
		history, herr := p.do(ctx, apiRequest{method: http.MethodGet, path: "/cloud/history"}, nil)
		if herr != nil {
			err = herr
			break
		}
		rows, _ := keepRows(history, keepCloudNamed) // no row, or none for id, is no answer
		for _, r := range rows {
			if r.RequestID != id {
				continue
			}
			h, skip := keepCloudHash(r.OriginalLink)
			if skip || !reInfoHash.MatchString(h) || hash != "" && hash != h {
				return KeepLookup{Err: errKeepLookupAnswer}
			}
			hash, state, err = h, classifyKeepRow(keepCloudRow{Status: status}), nil
		}
	case *torrin:
		job, jerr := p.keepJob(ctx, id, &reply)
		if jerr != nil {
			gone, err = keepNoSuchItem(p, &reply, jerr), jerr
		} else {
			hash, state, err = job.Row.InfoHash, job.State, nil
		}
	}
	switch hash = strings.ToLower(hash); {
	case gone && err != nil: // and no row named the item
		return KeepLookup{Answer: KeepGone}
	case err == nil && reInfoHash.MatchString(hash):
		res := KeepLookup{Answer: KeepPresent, Hash: hash, State: state, converting: converting, files: files}
		if kind == ObservedTorrent {
			res.added = lookupAdded(p, reply.body)
		}
		return res
	}
	return KeepLookup{Err: cmp.Or(err, errKeepLookupAnswer)}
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
