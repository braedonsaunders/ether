package debrid

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// keepPageLife is how long one read of an account's newest page serves the
// adds that follow it.
const keepPageLife = 5 * time.Minute

// keepReadingLife is how long a reading of the whole account serves the
// matcher. The scheduled reading comes round in the same time.
const keepReadingLife = 6 * time.Hour

// keepKnown is what Ether knows of an account's items without asking the
// provider: what the last readings showed, and what Ether itself added, looked
// up or deleted since. It is kept in memory only, one for each account. A row
// is a hint: an item is read by its id before anything follows from it, and a
// hash without a row says nothing.
type keepKnown struct {
	mu   sync.Mutex
	rows map[string][]knownItem // by hash
	hash map[string]string      // by item id
	page time.Time              // the newest page was last read
	// read is when the last reading of the whole list began, whole whether it
	// came to the end, and account the user it named.
	read    time.Time
	whole   bool
	account string
	// missed is set when that reading turned out to miss an item, and reread
	// when one was last made for such an item.
	missed bool
	reread time.Time

	reading sync.Mutex // held for the matcher's readings: one at a time
}

type knownItem struct {
	ObservedItem
	at time.Time
}

// note takes the rows of a reading that began at the given time. A whole
// reading replaces what was known before it began; any other adds to it.
func (k *keepKnown) note(rows []ObservedItem, began time.Time, whole bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if whole {
		old := k.rows
		k.rows, k.hash = nil, nil
		for _, items := range old {
			for _, it := range items {
				if it.at.After(began) {
					k.put(it.ObservedItem, it.at)
				}
			}
		}
	}
	for _, r := range rows {
		k.put(r, began)
	}
	if whole {
		k.page = began
	}
}

// observed takes a reading of the whole list. One that came as far as the
// provider answers counts for its time. One that a wait or a refusal cut short
// is made again.
func (k *keepKnown) observed(o Observation, began time.Time) {
	if o.Coverage < CoveragePartial {
		return
	}
	k.note(o.Rows, began, o.Coverage == CoverageComplete)
	if errors.Is(o.Err, ErrAuth) || errors.Is(o.Err, ErrRateLimited) || errors.Is(o.Err, core.ErrDebridThrottled) || !core.SourceRetryAt(o.Err).IsZero() {
		return
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.missed {
		k.missed, k.reread = false, began
	}
	k.account, k.read, k.whole = o.AccountFP, began, o.Coverage == CoverageComplete
}

// put records one item. The caller holds mu.
func (k *keepKnown) put(it ObservedItem, at time.Time) {
	if k.rows == nil {
		k.rows, k.hash = map[string][]knownItem{}, map[string]string{}
	}
	if old, ok := k.hash[it.ID]; ok && it.ID != "" {
		if i := slices.IndexFunc(k.rows[old], func(o knownItem) bool { return o.ID == it.ID }); i >= 0 && k.rows[old][i].at.After(at) {
			return // learned after this reading began
		}
		k.drop(it.ID)
	} else if it.ID == "" { // named by its hash alone
		k.rows[it.Hash] = slices.DeleteFunc(k.rows[it.Hash], func(o knownItem) bool { return o.ID == "" })
	}
	if it.State == ObservedFailed {
		return
	}
	k.rows[it.Hash] = append(k.rows[it.Hash], knownItem{it, at})
	if it.ID != "" {
		k.hash[it.ID] = it.Hash
	}
}

func (k *keepKnown) drop(id string) {
	hash, ok := k.hash[id]
	if !ok {
		return
	}
	delete(k.hash, id)
	if k.rows[hash] = slices.DeleteFunc(k.rows[hash], func(it knownItem) bool { return it.ID == id }); len(k.rows[hash]) == 0 {
		delete(k.rows, hash)
	}
}

// learn records what the provider just said of one item.
func (k *keepKnown) learn(it ObservedItem, at time.Time) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.put(it, at)
}

func (k *keepKnown) forget(id string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.drop(id)
}

// ended forgets an item that turned out gone or failed: the account changed
// since the newest page was read.
func (k *keepKnown) ended(id string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.drop(id)
	k.page = time.Time{}
}

// outdate ends the time of a whole reading that missed an item the account
// has, but not more than once in some minutes. One that did not come to the
// end of the list would miss it again.
func (k *keepKnown) outdate() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.missed = k.whole
}

// find is keepFind among the known torrents.
func (k *keepKnown) find(p Provider, hash, not string) (keepFound, error) {
	s := keepSearch{p: p, hash: hash, not: not}
	k.mu.Lock()
	defer k.mu.Unlock()
	for _, it := range k.rows[strings.ToLower(hash)] {
		if it.Kind == ObservedTorrent {
			s.row(it.ID, it.Hash, it.State)
		}
	}
	return s.result(nil)
}

// answered records what an add learned: the item it made or used, or that the
// account has the torrent under an item nobody here knows of.
func (k *keepKnown) answered(r KeepReceipt, now time.Time) {
	it := ObservedItem{Kind: ObservedTorrent, ID: r.ItemID, Hash: r.InfoHash}
	switch r.Outcome {
	case KeepReady, KeepReused:
		it.State = ObservedFinished
	case KeepPending:
		if it.State = ObservedTransfer; it.ID == "" {
			it.Kind, it.ID = ObservedQueue, r.QueueID
		}
	case KeepInterrupted:
		it.State = ObservedTransfer
		if r.SelectionStop != "" {
			it.State = ObservedAwaitSelection
		}
	case KeepFailed:
		it.State = ObservedFailed
	default:
		return
	}
	if it.ID != "" {
		k.learn(it, now)
	}
}

// keepKnown is the knowledge of e's account.
func (e *entry) keepKnown() *keepKnown {
	if e.api == nil {
		return &keepKnown{}
	}
	return &e.api.known
}

// keepReady refuses a Keep add that the account would not take now, before
// anything is read for it: Ether pauses its adds there, or its pace is used
// up. It reserves nothing, and the add asks again when it leaves.
func (s *Service) keepReady(ctx context.Context, e *entry) error {
	if err := e.addsPaused(s.now()); err != nil {
		return err
	}
	if e.api == nil {
		return nil
	}
	return e.api.addReady(ctx)
}

// keepLook answers, for an add that is ready to leave, whether the account
// holds the hash, as far as Ether asks for it: one read of the newest page,
// shared by the adds of the next minutes. An older copy that nobody here knows
// of is added a second time, and the next whole reading shows both. An add
// that settles this by itself (keepListsAtAdd) reads nothing here. A private
// torrent is used only where it is held, so the whole list is read for it.
func (s *Service) keepLook(ctx context.Context, e *entry, hash, not string, private bool) (keepFound, error) {
	switch {
	case keepListsAtAdd(e.p):
		return keepFound{}, nil
	case private:
		return keepFind(ctx, e.p, hash, not)
	}
	perr := s.keepPage(ctx, e, func(fn func(context.Context) error) error { return fn(ctx) })
	found, err := e.keepKnown().find(e.p, hash, not)
	if perr != nil && found.id == "" {
		return keepFound{}, perr
	}
	return found, err
}

// keepPage reads the newest page through read, unless it was read in the last
// minutes. An account whose adds need no page (keepListsAtAdd) has none.
func (s *Service) keepPage(ctx context.Context, e *entry, read func(func(context.Context) error) error) error {
	if !keepFinds(e.p) || keepListsAtAdd(e.p) {
		return nil
	}
	k, now := e.keepKnown(), s.now()
	k.mu.Lock()
	shared := now.Before(k.page.Add(keepPageLife))
	k.mu.Unlock()
	if shared {
		return nil
	}
	err := read(func(ctx context.Context) error {
		rows, err := keepNewest(ctx, e.p)
		key := e.config().APIKey
		scrubProviderError(ctx, &err, key)
		if slices.ContainsFunc(rows, func(row ObservedItem) bool {
			return providerCredentialEcho(key, row.ID) || providerCredentialEcho(key, row.Hash)
		}) {
			return errProviderCredentialEcho
		}
		k.note(rows, now, false)
		return err
	})
	if err == nil {
		k.mu.Lock()
		k.page = now
		k.mu.Unlock()
	}
	return err
}

// keepInventory is the matcher's view of one account: what Ether knows of it,
// from a reading of the whole list in the last six hours, whoever asked for
// it, and the newest page since. Without such a reading it makes one, once in
// that time: a list that cannot be read to its end shows what it holds and no
// more, and is not read again for it. A reading that got no answer is an error,
// and the next job makes it again.
func (s *Service) keepInventory(ctx context.Context, e *entry, cfg config.DebridProvider) KeepInventory {
	k := e.keepKnown()
	k.reading.Lock()
	defer k.reading.Unlock()
	if !k.fresh(s.now()) {
		if o := s.readKeepAccount(ctx, e, cfg, nil); !k.fresh(s.now()) {
			return o.inventory()
		}
	}
	o := s.keepView(e, cfg)
	o.Err = s.keepPage(ctx, e, func(fn func(context.Context) error) error { return s.readForKeep(ctx, e, o.Current, fn) })
	o.AccountFP, o.Rows = k.view()
	inv := o.inventory()
	inv.State = func(ctx context.Context, hash, id string) (ObservedState, error) {
		return s.keepState(ctx, e, cfg.ID, hash, id)
	}
	files := inv.Files
	inv.Files = func(ctx context.Context, hash, id string) ([]KeepFile, error) {
		out, err := files(ctx, hash, id)
		if errors.Is(err, ErrGone) || errors.Is(err, ErrListIncomplete) {
			// The item may have ended since it was listed.
			if state, serr := s.keepAsk(ctx, e, cfg.ID, hash, id); serr == nil && state == ObservedFailed {
				return nil, ErrGone
			}
		}
		return out, keepGoneProved(err)
	}
	return inv
}

// fresh reports a reading of the whole list in the last hours.
func (k *keepKnown) fresh(now time.Time) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.missed {
		return now.Before(k.reread.Add(keepPageLife))
	}
	return !k.read.IsZero() && now.Before(k.read.Add(keepReadingLife))
}

// view is the account and every item known of it, in a fixed order.
func (k *keepKnown) view() (account string, rows []ObservedItem) {
	k.mu.Lock()
	defer k.mu.Unlock()
	for _, items := range k.rows {
		for _, it := range items {
			rows = append(rows, it.ObservedItem)
		}
	}
	slices.SortFunc(rows, func(a, b ObservedItem) int {
		return cmp.Or(cmp.Compare(a.Hash, b.Hash), cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.ID, b.ID))
	})
	return k.account, rows
}

// keepState is the state of a known item that had not finished: as it was
// learned in the last minutes, or as the provider says now. ObservedFailed is
// also an item that is gone.
func (s *Service) keepState(ctx context.Context, e *entry, provider, hash, id string) (ObservedState, error) {
	k := e.keepKnown()
	k.mu.Lock()
	for _, it := range k.rows[hash] {
		if name, queued := strings.CutPrefix(id, keepQueuedPrefix); it.ID == name && (it.Kind == ObservedQueue) == queued && s.now().Before(it.at.Add(keepPageLife)) {
			k.mu.Unlock()
			return it.State, nil
		}
	}
	k.mu.Unlock()
	return s.keepAsk(ctx, e, provider, hash, id)
}

// keepAsk is keepState as the provider says now.
func (s *Service) keepAsk(ctx context.Context, e *entry, provider, hash, id string) (ObservedState, error) {
	kind := ObservedTorrent
	id, queued := strings.CutPrefix(id, keepQueuedPrefix)
	if queued {
		kind = ObservedQueue
	}
	l := s.LookupKeepItem(ctx, provider, e.accountFP(), kind, id)
	switch {
	case l.Answer == KeepGone, l.Answer == KeepPresent && l.Hash != hash:
		return ObservedFailed, nil
	case l.Answer == KeepPresent:
		return l.State, nil
	case IsKeepNotQueued(l.Err):
		// It became a torrent or is gone: only the list tells.
		e.keepKnown().forget(id)
		e.keepKnown().outdate()
	}
	return ObservedUnknown, l.Err
}

// keepNewest reads the newest page of an account's list: 100 rows on
// Real-Debrid; Offcloud answers with the whole list. An error means that a row
// may be any torrent, or that the page was not read.
func keepNewest(ctx context.Context, p Provider) ([]ObservedItem, error) {
	var rows []ObservedItem
	var blind error
	add := func(id, hash string, state ObservedState) {
		switch hash = strings.ToLower(strings.TrimSpace(hash)); {
		case reInfoHash.MatchString(hash):
			if !keepAddressable(p, id) {
				id, state = "", ObservedUnknown
			}
			rows = append(rows, ObservedItem{ObservedTorrent, id, hash, state})
		case !reKeepV2Hash.MatchString(hash):
			blind = ErrListIncomplete
		}
	}
	switch p := p.(type) {
	case *realDebrid:
		budget := int64(rdListMaxBytes)
		page, _, err := p.listPage(ctx, 0, 100, &budget, p.keepListRows)
		if err != nil && !errors.Is(err, errRDListCountMissing) { // the count is not needed here
			return nil, err
		}
		for _, r := range page {
			add(strings.TrimSpace(r.ID), r.Hash, classifyKeepRow(r))
		}
	case *offcloud:
		data, err := p.do(ctx, apiRequest{method: http.MethodGet, path: "/cloud/history", strict: true}, nil)
		if err != nil {
			return nil, err
		}
		page, err := keepListedRows(data, func(r *keepCloudRow) bool { return r.OriginalLink != "" })
		blind = err
		for _, r := range page {
			if link, skip := keepCloudHash(r.Row.OriginalLink); !skip {
				add(r.Row.RequestID, link, r.State)
			}
		}
	}
	return rows, blind
}
