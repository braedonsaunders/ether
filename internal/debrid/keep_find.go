package debrid

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

// keepFound is what an account holds of one hash.
type keepFound struct {
	id     string   // a finished item, else one still moving
	failed []string // the items in a final failed state
	active int      // TorBox: its active downloads
}

// keepSentItem is the item an add of hash that was sent made, or found there:
// a usable one, else one that failed. One in older had failed before the add
// and does not end it. TorBox is not listed before an add, so there its queue
// is asked first: the new download may wait there beside the failed one.
func keepSentItem(ctx context.Context, p Provider, hash string, found keepFound, older []string) (string, error) {
	if found.id != "" {
		return found.id, nil
	}
	i := slices.IndexFunc(found.failed, func(id string) bool { return !slices.Contains(older, id) })
	if i < 0 {
		return "", nil
	}
	if p, ok := p.(*torBox); ok {
		if _, waits, err := p.keepQueuedDuplicate(ctx, hash); err != nil || waits {
			return "", err
		}
	}
	return found.failed[i], nil
}

// keepOlder are the failed items from before the Keep add in ctx.
func keepOlder(ctx context.Context) []string {
	if o, _ := ctx.Value(hashOwnerKey{}).(*hashOwner); o != nil {
		return o.older
	}
	return nil
}

// keepNoteOlder sets them from a reading of the account made for the add.
func keepNoteOlder(ctx context.Context, failed []string) {
	if o, _ := ctx.Value(hashOwnerKey{}).(*hashOwner); o != nil {
		o.older = failed
	}
}

// keepSearch looks for one hash among an account's rows, read one by one.
// A row that names another hash says nothing, whatever else of it cannot be
// read. A row that may be the wanted one and cannot be read leaves the
// search undecided unless a usable row is found.
type keepSearch struct {
	p         Provider
	hash, not string
	found     keepFound
	finished  bool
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
		s.found.failed = append(s.found.failed, id)
	case state == ObservedUnknown || id == s.not: // not is known to be gone, and is listed
		s.undecided = true
	case s.found.id == "" || state == ObservedFinished && !s.finished:
		s.found.id, s.finished = id, state == ObservedFinished
	}
}

// result ends the search: err is what kept the listing from being read to its
// end. Only a whole listing says that the hash is not there.
func (s *keepSearch) result(err error) (keepFound, error) {
	switch {
	case s.found.id != "":
		return s.found, nil
	case err != nil:
		return keepFound{active: s.found.active}, err
	case s.undecided:
		return keepFound{active: s.found.active}, ErrListIncomplete
	}
	return s.found, nil
}

// keepFind is the one answer to "is this hash on the account" for a Keep add:
// before the add, after an item turned out gone (not), after an add whose
// answer was lost, and after a duplicate. It walks the account's listing once,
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
		s.found.failed = held.failed
		return s.result(err)
	case *torBox:
		rows, err := p.keepTorrents(ctx)
		for _, r := range rows {
			if r.Row.Active {
				s.found.active++
			}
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
	at    time.Time // when it began
	found keepFound
	stale string // a remembered item that was given up first
}

func (k *keepAddSearch) find(ctx context.Context, p Provider, hash, not string, now time.Time) (id string, err error) {
	k.stale = not
	if k.done || keepListsAtAdd(p) {
		return "", nil
	}
	k.done, k.at = true, now
	k.found, err = keepFind(ctx, p, hash, not)
	return k.found.id, err
}

// older are the items of the hash that had failed before the add.
func (k *keepAddSearch) older() []string {
	if k.stale == "" {
		return k.found.failed
	}
	return append(slices.Clone(k.found.failed), k.stale)
}

// keepReclaim is reclaimOrFind for a Keep add whose remembered item stale is
// gone or failed: the memory of it is dropped, and the account is searched
// for another item of the hash before one is added.
func (s *Service) keepReclaim(ctx context.Context, e *entry, hash, stale string, search *keepAddSearch) (string, func(), error) {
	keepForget(e.p, stale)
	id, release, err := s.reclaimAdd(ctx, e, hash, stale)
	if err != nil || id != "" {
		return id, release, err
	}
	if id, err = search.find(ctx, e.p, hash, stale, s.now()); err != nil {
		release()
		return "", func() {}, err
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
