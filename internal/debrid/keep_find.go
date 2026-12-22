package debrid

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
)

// keepFound is what an account holds of one hash that Keep can use.
type keepFound struct {
	id    string // a finished item, else one still moving, else one that waits
	waits bool   // id waits for its file selection
}

// keepSearch looks for one hash among an account's rows, read one by one.
// A row that names another hash says nothing, whatever else of it cannot be
// read. A row that may be the wanted one and cannot be read leaves the
// search undecided unless a usable row is found.
type keepSearch struct {
	p         Provider
	hash, not string
	found     keepFound
	rank      int // of found
	undecided bool
}

func (s *keepSearch) row(id, hash string, state ObservedState) {
	switch hash = strings.ToLower(strings.TrimSpace(hash)); {
	case !reInfoHash.MatchString(hash) && !reKeepV2Hash.MatchString(hash):
		s.undecided = true
	case !strings.EqualFold(hash, s.hash):
	case !keepAddressable(s.p, id):
		s.undecided = true
	case state == ObservedFailed:
	case state == ObservedUnknown || id == s.not: // not is known to be gone, and is listed
		s.undecided = true
	default:
		rank := 1 // waits for its file selection
		switch state {
		case ObservedFinished:
			rank = 3
		case ObservedTransfer:
			rank = 2
		}
		if rank > s.rank {
			s.found, s.rank = keepFound{id, state == ObservedAwaitSelection}, rank
		}
	}
}

// result ends the search: err is what kept the listing from being read to its
// end. Only a whole listing says that the hash is not there.
func (s *keepSearch) result(err error) (keepFound, error) {
	switch {
	case s.found.id != "":
		return s.found, nil
	case err != nil:
		return keepFound{}, err
	case s.undecided:
		return keepFound{}, ErrListIncomplete
	}
	return s.found, nil
}

// keepFind is the one answer to "is this hash on the account" for a Keep add:
// before the add, after an item turned out gone (not), and before another add
// while the answer of an earlier one is missing. It walks the account's listing once,
// row by row, and Play's lists learn nothing from it. An error means that the
// account may hold the hash: nothing is added.
func keepFind(ctx context.Context, p Provider, hash, not string) (keepFound, error) {
	s := keepSearch{p: p, hash: hash, not: not}
	switch p := p.(type) {
	case *realDebrid:
		rows, _, err := p.listPages(ctx, true, p.keepListRows)
		for _, r := range rows {
			s.row(strings.TrimSpace(r.ID), r.Hash, classifyKeepRow(r))
		}
		if errors.Is(err, errRDListBudget) || errors.Is(err, errListUnsettled) {
			err = fmt.Errorf("%w: %w", errRDListUnknown, err) // part of the list
		}
		return s.result(err)
	case *allDebrid:
		held, err := p.readHeld(ctx, hash, p.do)
		s.found.id = held.live
		return s.result(err)
	case *torBox:
		rows, err := p.keepTorrents(ctx)
		for _, r := range rows {
			s.row(keepTBID(r.Row.ID), r.Row.Hash, r.State)
		}
		return s.result(err)
	case *offcloud:
		data, err := p.do(ctx, apiRequest{method: http.MethodGet, path: "/cloud/history", strict: true}, nil)
		if err != nil {
			return keepFound{}, err
		}
		rows, err := keepListedRows(data, func(r *keepCloudRow) bool { return r.OriginalLink != "" })
		for _, r := range rows {
			if link, skip := keepCloudHash(r.Row.OriginalLink); !skip {
				s.row(r.Row.RequestID, link, r.State)
			}
		}
		return s.result(err)
	}
	id, err := p.Find(ctx, hash)
	return keepFound{id: id}, err
}

// keepProgress looks for the hash after an earlier add of it stayed
// unconfirmed: a finished item is used and one in transfer followed, whoever
// made it. None is taken for that add's own. One waiting for its selection
// proves nothing about that add, and the add stays unconfirmed.
func keepProgress(ctx context.Context, p Provider, hash string, search *keepAddSearch) (string, error) {
	found, err := search.found, error(nil)
	if !search.done {
		found, err = keepFind(ctx, p, hash, "")
	}
	if err == nil && (found.id == "" || found.waits) {
		return "", errRDAddUnconfirmed
	}
	return found.id, err
}

// keepFinds reports a provider Keep searches itself (keepFind).
func keepFinds(p Provider) bool {
	switch p.(type) {
	case *realDebrid, *allDebrid, *torBox, *offcloud:
		return true
	}
	return false
}

// keepHint is an id Play's lists remember for the hash. It may be old: its
// item is read before anything follows from it, and no id says nothing.
func keepHint(p Provider, hash string) (id string) {
	switch p := p.(type) {
	case *realDebrid:
		id, _ = p.list.known(p.opts.Now(), hash)
	case *allDebrid:
		id = p.list.known(p.opts.Now(), hash)
	case *torBox:
		id = p.findKnown(hash)
	case *offcloud:
		id = p.list.known(p.opts.Now(), hash)
	}
	return id
}

// keepForget drops a remembered item that is gone or failed from Play's lists.
func keepForget(p Provider, id string) {
	switch p := p.(type) {
	case *realDebrid:
		p.list.forget(id)
	case *allDebrid:
		p.list.forget(id)
	case *torBox:
		p.forgetKnown(id)
	case *offcloud:
		p.list.forget(id)
	}
}

// keepListsAtAdd reports a provider whose add settles by itself whether the
// account holds the hash: AllDebrid reads the account inside its upload, and
// TorBox answers "duplicate". Neither is listed before the add as well.
func keepListsAtAdd(p Provider) bool {
	switch p.(type) {
	case *allDebrid, *torBox:
		return true
	}
	return false
}

// keepAddSearch is the search before a Keep add, made at most once for each.
type keepAddSearch struct {
	done  bool
	found keepFound
}

func (k *keepAddSearch) find(ctx context.Context, p Provider, hash, not string) (id string, err error) {
	if k.done || keepListsAtAdd(p) {
		return "", nil
	}
	k.done = true
	k.found, err = keepFind(ctx, p, hash, not)
	return k.found.id, err
}

// keepReclaim is reclaimOrFind for a Keep add that cannot use item stale:
// before one is added, the account is searched for another item of the hash.
// The memory of an item that is gone or failed is dropped. One that waits for
// another add's file selection (leftover) is still there.
func (s *Service) keepReclaim(ctx context.Context, e *entry, hash, stale string, leftover bool, search *keepAddSearch) (string, func(), error) {
	not := stale
	if leftover {
		not = ""
	} else {
		keepForget(e.p, stale)
	}
	id, release, err := s.reclaimAdd(ctx, e, hash, stale)
	if err != nil || id != "" {
		return id, release, err
	}
	if id, err = search.find(ctx, e.p, hash, not); err != nil {
		release()
		return "", func() {}, err
	}
	if leftover && search.found.waits {
		id = "" // stale, or another of no use either
	}
	return id, release, nil
}

// keepLoose, set only by tests, is told of a request of an admitted Keep add
// whose answer goes to a reader of Play's.
var keepLoose atomic.Pointer[func(context.Context, apiRequest)]

// keepReading reports a request that breaks the rule for a Keep add: every
// answer about the account, an item or its files is read by a reader of
// Keep's, which says so on its request (apiRequest.strict). The requests
// that change something, the cache checks and a file's link answer with no
// list.
func keepReading(ctx context.Context, r apiRequest, class string) {
	f := keepLoose.Load()
	if f == nil || r.strict || !keepSent(ctx) || r.path == "/queued/controlqueued" ||
		slices.Contains([]string{"add", "select", "delete", "link", "availability"}, class) {
		return
	}
	(*f)(ctx, r)
}
