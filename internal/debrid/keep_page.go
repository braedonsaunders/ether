package debrid

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// keepReadsPage reports that an add there needs the newest page, which is read
// for it. Of any other account the page is that of the last whole reading.
func keepReadsPage(p Provider) bool { return keepFinds(p) && !keepListsAtAdd(p) }

// paged says why the account cannot be used, or that its newest page is due.
func (k *keepKnown) paged(p Provider, now time.Time) (due bool, err error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if t := k.unread(p, now); t.err != nil && (t.rests(now) || t != &k.page.keepTry || !keepReadsPage(p)) {
		return false, t.err
	}
	return keepReadsPage(p) && !now.Before(k.page.at.Add(keepPageLife)), nil
}

// keepPage reads the newest page unless it was read in the last minutes. One
// reads it at a time, and takes the account's slot (within current) once it is
// its turn. An add, which has the slot (current nil), waits for nobody: it
// reads the page itself.
func (s *Service) keepPage(ctx context.Context, e *entry, k *keepKnown, current func() bool) error {
	if due, err := k.paged(e.p, s.now()); !due {
		return err
	}
	if current == nil {
		if release, ok := k.paging.try(); ok {
			defer release()
		}
		return s.readKeepPage(ctx, e, k)
	}
	release, err := k.paging.take(ctx)
	if err != nil {
		return err
	}
	defer release()
	if due, err := k.paged(e.p, s.now()); !due {
		return err
	}
	return s.readForKeep(ctx, e, current, func(ctx context.Context) error { return s.readKeepPage(ctx, e, k) })
}

// readKeepPage reads the newest page now, unless the last try has just failed.
// An answer in part shows nothing. It has the time of a reading, waits for the
// account's pace included, whoever asks.
func (s *Service) readKeepPage(ctx context.Context, e *entry, k *keepKnown) error {
	now, key := s.now(), e.config().APIKey
	k.mu.Lock()
	last := k.page.keepTry
	k.mu.Unlock()
	if last.rests(now) {
		return last.err
	}
	caller := ctx
	ctx, cancel := context.WithTimeoutCause(ctx, keepReadTimeout, errKeepReadSlow)
	defer cancel()
	ctx, whole := withKeepWhole(keepShared(ctx))
	rows, err := keepNewest(ctx, e.p)
	scrubProviderError(ctx, &err, key)
	switch {
	case slices.ContainsFunc(rows, func(row ObservedItem) bool {
		return providerCredentialEcho(key, row.ID) || providerCredentialEcho(key, row.Hash)
	}):
		err = errProviderCredentialEcho
	case err == nil && !whole.complete():
		err = ErrListIncomplete
	}
	if s.entryByID(e.config().ID) != e {
		return cmp.Or(err, ErrListIncomplete) // nobody's answer any more
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	switch {
	case err == nil:
		k.showed(rows, now)
		for _, r := range rows {
			k.note(r, now)
		}
	case !keepHeldBack(caller, whole, err) && !k.page.at.After(now):
		k.page.fails(err, s.now(), keepPauseMin, keepPauseMax)
	}
	return err
}

// keepRowOf reads one row of an account's list, for all that read it. ok is
// false for a row that cannot be read: it may be any torrent, or the one its
// hash names, and then the item is one without an id, in no known state. A v2
// torrent is none of Keep's (no kind).
func keepRowOf(p Provider, kind ItemKind, id, hash string, state ObservedState) (it ObservedItem, ok bool) {
	id, hash = strings.TrimSpace(id), strings.ToLower(strings.TrimSpace(hash))
	full := id // as Keep writes it down
	if kind == ObservedQueue && id != "" {
		full = keepQueuedPrefix + id
	}
	switch {
	case !reInfoHash.MatchString(hash):
		return ObservedItem{}, reKeepV2Hash.MatchString(hash)
	case !keepAddressable(p, full):
		return ObservedItem{kind, "", hash, ObservedUnknown}, false
	}
	return ObservedItem{kind, id, hash, state}, true
}

// keepForm judges the pages of an account's list one after another, for a
// reading of the whole list and for an add alike. A page in the provider's own
// form names no id with two hashes, on it or together with the pages before,
// and of the rows so far, if there are any, one at least can be read. A page
// out of form leaves nothing, and nor does one after it.
type keepForm struct {
	p         Provider
	hashes    map[keepRowKey]string // by item, so an item twice is one row
	read, odd int                   // rows, and those that cannot be read
	page      []ObservedItem        // the one being read
	rows      []ObservedItem        // of the pages in form
	torn      bool                  // a page was out of form
}

// add reads a row of the page. One that names its torrent and no usable id
// holds that torrent back where an add reads the page: nobody can ask for it.
func (f *keepForm) add(kind ItemKind, id, hash string, state ObservedState) {
	it, ok := keepRowOf(f.p, kind, id, hash, state)
	if f.read++; !ok {
		f.odd++
	}
	if it.ID != "" {
		if known, twice := f.hashes[it.known()]; twice {
			f.torn = f.torn || known != it.Hash
			return
		}
		if f.hashes == nil {
			f.hashes = map[keepRowKey]string{}
		}
		f.hashes[it.known()] = it.Hash
	}
	if it.ID != "" || it.Kind != 0 && keepReadsPage(f.p) {
		f.page = append(f.page, it)
	}
}

// done ends the page. whole: its answer was a whole list.
func (f *keepForm) done(whole bool) ([]ObservedItem, error) {
	page := f.page
	f.page = nil
	if f.torn = f.torn || !whole || f.read > 0 && f.odd == f.read; f.torn {
		return nil, ErrListIncomplete
	}
	f.rows = append(f.rows, page...)
	return page, nil
}

// keepNewest reads the newest page alone: 100 rows on Real-Debrid. Offcloud
// answers with its whole list.
func keepNewest(ctx context.Context, p Provider) ([]ObservedItem, error) {
	form := keepForm{p: p}
	switch p := p.(type) {
	case *realDebrid:
		budget := int64(rdListMaxBytes)
		page, _, err := p.listPage(ctx, 0, keepPageRows, &budget, p.keepListRows)
		if err != nil && !errors.Is(err, errRDListCountMissing) { // the count is not needed here
			return nil, err
		}
		for _, r := range page {
			form.add(ObservedTorrent, r.ID, r.Hash, classifyKeepRow(r))
		}
	case *offcloud:
		page, err := p.keepHistory(ctx, apiRequest{method: http.MethodGet, strict: true})
		if page == nil {
			return nil, err
		}
		form.cloud(page)
	}
	return form.done(true)
}

// keepPageRows is how many rows of a list count as its newest page.
const keepPageRows = 100

// keepHistory reads Offcloud's history. No rows at all (nil) is an error.
func (p *offcloud) keepHistory(ctx context.Context, get apiRequest) ([]keepListed[keepCloudRow], error) {
	get.path = "/cloud/history"
	data, err := p.do(ctx, get, nil)
	if err != nil {
		return nil, err
	}
	return keepListedRows(data, func(r *keepCloudRow) bool { return r.OriginalLink != "" })
}

func (f *keepForm) cloud(page []keepListed[keepCloudRow]) {
	for _, r := range page {
		if hash, skip := keepCloudHash(r.Row.OriginalLink); !skip {
			f.add(ObservedTorrent, r.Row.RequestID, hash, r.State)
		}
	}
}

// keepRDPages reads the pages of a Real-Debrid walk and keeps them.
type keepRDPages struct {
	read  rdListRead
	pages [][]rdListItem
	torn  bool // an answer in part, or none at all
}

func (w *keepRDPages) next(ctx context.Context, r apiRequest) ([]rdListItem, error) {
	ctx, whole := withKeepWhole(ctx)
	page, err := w.read(ctx, r)
	switch {
	case err != nil:
		w.torn = w.torn || !errors.Is(err, errRDListBudget) // a smaller page may follow that one
	case !whole.complete():
		w.torn = true
	case r.query.Get("limit") != "1": // that is a check of the head
		w.pages = append(w.pages, page)
	}
	return page, err
}

// keepRDForm reports that the rows of a page of Real-Debrid's list, the answer
// to r, are as many as its count and Ether's request allow, and that no id is
// there with two hashes. Without a count no rows are no answer. A row that is
// there twice is one: the second is left out in its place.
func keepRDForm(r apiRequest, page []rdListItem) bool {
	hashes := map[string]string{}
	for i, it := range page {
		if it.unread {
			continue
		}
		id, hash := strings.TrimSpace(it.ID), strings.ToLower(strings.TrimSpace(it.Hash))
		if known, twice := hashes[id]; twice {
			if known != hash {
				return false
			}
			page[i] = rdListItem{unread: true}
		}
		hashes[id] = hash
	}
	limit, _ := strconv.Atoi(r.query.Get("limit"))
	total, counted := rdTotalCount(r.reply.header)
	switch {
	case len(r.reply.header.Values("X-Total-Count")) == 0:
		return len(page) > 0 && len(page) <= limit
	case r.query.Get("offset") != "":
		return counted && len(page) <= limit
	}
	return counted && len(page) == min(total, limit)
}
