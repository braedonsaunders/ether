package debrid

import (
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
	if t := k.unread(); t.err != nil && (t.rests(now) || !keepReadsPage(p)) {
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
// An answer in part shows nothing.
func (s *Service) readKeepPage(ctx context.Context, e *entry, k *keepKnown) error {
	now, key := s.now(), e.config().APIKey
	k.mu.Lock()
	last := k.page.keepTry
	k.mu.Unlock()
	if last.rests(now) {
		return last.err
	}
	caller := ctx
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
	k.mu.Lock()
	defer k.mu.Unlock()
	switch {
	case err == nil:
		k.page = keepPage{at: now, rows: rows}
		for _, r := range rows {
			k.note(r, now)
		}
	case !keepHeldBack(caller, whole, err):
		k.page.fails(err, s.now(), keepPauseMin, keepPauseMax)
	}
	return err
}

// keepForm reads the rows of the newest page of an account's list, for a
// reading of the whole list and for an add alike. A page of the provider's own
// form names no id twice, and of its rows, if it has any, one at least can be
// read. The others are left out: one of them may be any torrent, which is then
// added a second time.
type keepForm struct {
	p     Provider
	ids   map[string]bool
	twice bool
	read  int // rows, readable or not
	odd   int // those that cannot be read
	rows  []ObservedItem
}

func (f *keepForm) add(id, hash string, state ObservedState) {
	f.read++
	id, hash = strings.TrimSpace(id), strings.ToLower(strings.TrimSpace(hash))
	if id != "" {
		if f.ids == nil {
			f.ids = map[string]bool{}
		}
		f.twice = f.twice || f.ids[id]
		f.ids[id] = true
	}
	usable := keepAddressable(f.p, id)
	switch {
	case reInfoHash.MatchString(hash) && usable:
		f.rows = append(f.rows, ObservedItem{ObservedTorrent, id, hash, state})
	case reInfoHash.MatchString(hash) && keepReadsPage(f.p): // nobody can ask for it, and it is there
		f.rows = append(f.rows, ObservedItem{ObservedTorrent, "", hash, ObservedUnknown})
	case !reKeepV2Hash.MatchString(hash):
		f.odd++
	}
}

func (f *keepForm) done() ([]ObservedItem, error) {
	if f.twice || f.read > 0 && f.odd == f.read {
		return nil, ErrListIncomplete
	}
	return f.rows, nil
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
			form.add(r.ID, r.Hash, classifyKeepRow(r))
		}
	case *offcloud:
		page, err := p.keepHistory(ctx, apiRequest{method: http.MethodGet, strict: true})
		if page == nil {
			return nil, err
		}
		form.cloud(page)
	}
	return form.done()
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
			f.add(r.Row.RequestID, hash, r.State)
		}
	}
}

// keepRDPages reads the pages of a Real-Debrid walk and keeps the first.
type keepRDPages struct {
	read  rdListRead
	first []rdListItem
	whole bool // the first was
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
	case r.query.Get("offset") == "" && r.query.Get("limit") != "1": // that is a check of the head
		w.first, w.whole = page, true
	}
	return page, err
}

// keepRDForm reports that the rows of a page of Real-Debrid's list, the answer
// to r, are as many as its count allows and name no id twice.
func keepRDForm(r apiRequest, page []rdListItem) bool {
	limit, _ := strconv.Atoi(r.query.Get("limit"))
	total, counted := rdTotalCount(r.reply.header)
	return validRDListIDs(page, map[string]bool{}) && (r.query.Get("offset") != "" || len(r.reply.header.Values("X-Total-Count")) == 0 || counted && len(page) == min(total, limit))
}
