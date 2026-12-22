package debrid

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
)

// keepPageLife is how long one read of an account's newest page serves the
// adds that follow it.
const keepPageLife = 5 * time.Minute

// keepReadingLife is how long a reading of the whole account serves the
// matcher. The scheduled reading comes round in the same time.
const keepReadingLife = 6 * time.Hour

// keepPauseMax is the longest pause between two readings that are asked for
// before that time is over.
const keepPauseMax = 30 * time.Minute

// keepChangesMax bounds what is remembered between two readings; the oldest
// goes first.
const keepChangesMax = 4096

// keepKnown is what Ether knows of an account's items without asking the
// provider: the last reading of its whole list, and what happened since, which
// is what Ether itself added, looked up or deleted and what the newest page
// showed. It is kept in memory only, one for each account. A row is a hint: an
// item is read by its id before anything follows from it, and a hash without a
// row says nothing.
type keepKnown struct {
	reading, paging keepPermit // for the whole list and the newest page

	mu      sync.Mutex
	last    *keepSnapshot
	changes map[keepRowKey]keepChange // newer than last
	page    time.Time                 // the newest page was last read
	ended   int                       // readings that got an answer

	// A reading is asked for early by a release that is on the account and
	// not in the last one (want), or because the last one broke off. The first
	// such reading comes at once. Those after it wait for next, with growing
	// pauses, until one settles it.
	want   string
	failed *Observation
	broken int // readings in a row that broke off after the newest page
	pause  time.Duration
	next   time.Time
}

// keepSnapshot is a reading as it was. The reading permit guards noted: the
// leader has written it down.
type keepSnapshot struct {
	Observation
	began  time.Time
	byHash map[string][]ObservedItem
	noted  bool
}

type keepChange struct {
	ObservedItem // ObservedFailed is also one that is gone
	at           time.Time
}

// keepPermit admits one reader at a time. Who waits for it may leave.
type keepPermit struct {
	once sync.Once
	c    chan struct{}
}

func (p *keepPermit) take(ctx context.Context) (release func(), err error) {
	p.once.Do(func() { p.c = make(chan struct{}, 1) })
	select {
	case p.c <- struct{}{}:
		return func() { <-p.c }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// known is the item's identity. A row without a usable id is known by its hash.
func (it ObservedItem) known() keepRowKey { return keepRowKey{it.Kind, cmp.Or(it.ID, it.Hash)} }

// learn records what the provider said of one item at the given time.
func (k *keepKnown) learn(it ObservedItem, at time.Time) {
	k.mu.Lock()
	defer k.mu.Unlock()
	key := it.known()
	if k.last != nil && at.Before(k.last.began) || k.changes[key].at.After(at) {
		return
	}
	if k.changes == nil {
		k.changes = map[keepRowKey]keepChange{}
	}
	k.changes[key] = keepChange{it, at}
	if len(k.changes) > keepChangesMax {
		for other, c := range k.changes {
			if c.at.Before(k.changes[key].at) {
				key = other
			}
		}
		delete(k.changes, key)
	}
}

// forget records that an item is gone.
func (k *keepKnown) forget(kind ItemKind, id string, at time.Time) {
	k.learn(ObservedItem{Kind: kind, ID: id, State: ObservedFailed}, at)
}

// gone forgets a torrent that turned out gone or failed: the account changed
// since the newest page was read.
func (k *keepKnown) gone(id string, at time.Time) {
	k.forget(ObservedTorrent, id, at)
	k.mu.Lock()
	defer k.mu.Unlock()
	k.page = time.Time{}
}

// took takes a reading of the whole list that began and is over at the given
// times, and returns it when the matcher may use it. One that ended by itself
// replaces the last, with every change from before it began. One that broke off
// changes nothing, but the third in a row serves as far as it got: an account
// that never reads whole takes adds all the same. A reading nobody got an
// answer from (the caller left, Play went first, the provider asked for a wait
// or refused the login) is as if it had not been made.
func (k *keepKnown) took(o Observation, began, now time.Time) *keepSnapshot {
	ended := o.ended()
	if !ended && !o.answered {
		return nil
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.ended++
	early := k.want != "" || k.failed != nil
	if k.failed = nil; ended {
		k.broken = 0
	} else {
		k.failed = &o
		if o.sawNewest() {
			k.broken++
		}
	}
	var taken *keepSnapshot
	if ended || o.sawNewest() && k.broken >= 3 {
		taken = &keepSnapshot{Observation: o, began: began, byHash: map[string][]ObservedItem{}}
		for _, r := range o.Rows {
			taken.byHash[r.Hash] = append(taken.byHash[r.Hash], r)
		}
		k.last = taken
		maps.DeleteFunc(k.changes, func(_ keepRowKey, c keepChange) bool { return !c.at.After(began) })
		if o.Coverage == CoverageComplete {
			k.page = began
		}
	}
	switch {
	case ended && (k.want == "" || slices.ContainsFunc(taken.byHash[k.want], func(r ObservedItem) bool { return r.Kind == ObservedTorrent })):
		k.pause, k.next = 0, time.Time{}
	case early:
		k.pause = min(max(2*k.pause, keepPageLife), keepPauseMax)
		k.next = now.Add(k.pause)
	}
	if ended {
		k.want = ""
	}
	return taken
}

// errKeepListChanged: the pages of a list did not belong together.
var errKeepListChanged = fmt.Errorf("debrid: the list changed while it was read: %w", ErrListIncomplete)

// ended reports a reading that ended by itself: at the list's end, at Ether's
// own limit, or with a row that cannot be read.
func (o Observation) ended() bool {
	return o.Coverage == CoverageComplete || len(o.Rows) > 0 && o.stopped()
}

func (o Observation) stopped() bool {
	switch {
	case !o.answered || errors.Is(o.Err, errListUnsettled) || errors.Is(o.Err, errKeepListChanged):
		return false
	case errors.Is(o.Err, errRDListBudget): // which also cuts an answer short
		return true
	}
	return errors.Is(o.Err, ErrListIncomplete) && o.whole.complete() && !o.whole.failed.Load()
}

// sawNewest reports that the provider answered at least for the newest page.
func (o Observation) sawNewest() bool {
	return o.stopped() || errors.Is(o.Err, errListUnsettled) || slices.ContainsFunc(o.Rows, func(r ObservedItem) bool { return r.Kind == ObservedTorrent })
}

// missed asks for a reading, since the account has the torrent and the last
// one does not show it.
func (k *keepKnown) missed(hash string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.want = hash
}

// readings counts those that got an answer.
func (k *keepKnown) readings() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.ended
}

// current is the last reading while it counts, and whether another is due.
func (k *keepKnown) current(now time.Time) (_ *keepSnapshot, due bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	last := k.last
	if last != nil && !now.Before(last.began.Add(keepReadingLife)) {
		last = nil
	}
	if k.failed != nil || last != nil {
		return last, (k.failed != nil || k.want != "") && !now.Before(k.next)
	}
	return nil, true
}

// items are the known items of one torrent, or all with no hash, in a fixed
// order.
func (k *keepKnown) items(hash string) (out []ObservedItem) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.last != nil {
		rows := k.last.Rows
		if hash != "" {
			rows = k.last.byHash[hash]
		}
		for _, r := range rows {
			if _, ok := k.changes[r.known()]; !ok {
				out = append(out, r)
			}
		}
	}
	for _, c := range k.changes {
		if c.State != ObservedFailed && (hash == "" || c.Hash == hash) {
			out = append(out, c.ObservedItem)
		}
	}
	slices.SortFunc(out, func(a, b ObservedItem) int {
		return cmp.Or(cmp.Compare(a.Hash, b.Hash), cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.ID, b.ID))
	})
	return out
}

// find is keepFind among the known torrents.
func (k *keepKnown) find(p Provider, hash, not string) (keepFound, error) {
	s := keepSearch{p: p, hash: hash, not: not}
	for _, it := range k.items(strings.ToLower(hash)) {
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

// keepPage reads the newest page through read, which holds the account's slot,
// unless it was read in the last minutes. An account whose adds need no page
// (keepListsAtAdd) has none. An answer in part shows nothing.
func (s *Service) keepPage(ctx context.Context, e *entry, read func(func(context.Context) error) error) error {
	if !keepFinds(e.p) || keepListsAtAdd(e.p) {
		return nil
	}
	k := e.keepKnown()
	shared := func() bool {
		k.mu.Lock()
		defer k.mu.Unlock()
		return s.now().Before(k.page.Add(keepPageLife))
	}
	if shared() {
		return nil
	}
	return read(func(ctx context.Context) error {
		release, err := k.paging.take(ctx)
		if err != nil {
			return err
		}
		defer release()
		if shared() {
			return nil
		}
		now, key := s.now(), e.config().APIKey
		ctx, whole := withKeepWhole(ctx)
		rows, err := keepNewest(ctx, e.p)
		scrubProviderError(ctx, &err, key)
		if slices.ContainsFunc(rows, func(row ObservedItem) bool {
			return providerCredentialEcho(key, row.ID) || providerCredentialEcho(key, row.Hash)
		}) {
			return errProviderCredentialEcho
		}
		if !whole.complete() {
			return cmp.Or(err, ErrListIncomplete)
		}
		for _, r := range rows {
			k.learn(r, now)
		}
		if err == nil {
			k.mu.Lock()
			k.page = now
			k.mu.Unlock()
		}
		return err
	})
}

// keepInventory is the matcher's view of one account: the last reading of its
// whole list while it counts, whoever asked for it, what happened since, and
// the newest page. A reading that is due is made first. Who waited for another
// one takes what came out of it. Without a reading that counts, the view is
// what the last one got and its error.
func (s *Service) keepInventory(ctx context.Context, e *entry, cfg config.DebridProvider) KeepInventory {
	k, before := e.keepKnown(), e.keepKnown().readings()
	o := s.keepView(e, cfg)
	release, err := k.reading.take(ctx)
	if err != nil {
		o.Err = err
		return o.inventory()
	}
	defer release()
	last, due := k.current(s.now())
	if due && (last != nil || k.readings() == before) {
		read, _ := s.readKeepAccount(ctx, e, cfg, nil)
		if last, _ = k.current(s.now()); last == nil {
			o = read
			err = noteKeepReading(ctx, o, nil)
		}
	} else if last == nil {
		k.mu.Lock()
		o.take(*k.failed)
		k.mu.Unlock()
	}
	if last != nil {
		o.take(last.Observation)
		if err = noteKeepReading(ctx, o, last); err == nil {
			o.Err = s.keepPage(ctx, e, func(fn func(context.Context) error) error { return s.readForKeep(ctx, e, o.Current, fn) })
			o.Rows = k.items("")
		}
	}
	if err != nil { // what is not written down is not used
		o.Rows, o.Err = nil, err
	}
	inv := o.inventory()
	inv.Recalls = keepPolicies[cfg.Kind].byID
	inv.State = func(ctx context.Context, hash, id string) (ObservedState, error) {
		return s.keepState(ctx, e, cfg.ID, hash, id)
	}
	inv.Files = func(ctx context.Context, hash, id string) ([]KeepFile, error) {
		out, err := o.Files(ctx, hash, id)
		if errors.Is(err, ErrGone) || errors.Is(err, ErrListIncomplete) {
			// The item may have ended since it was listed.
			if state, serr := s.keepState(ctx, e, cfg.ID, hash, id); serr == nil && state == ObservedFailed {
				return nil, ErrGone
			}
		}
		return out, keepGoneProved(err)
	}
	return inv
}

// take makes o the view of an earlier reading.
func (o *Observation) take(r Observation) {
	o.AccountFP, o.At, o.Coverage, o.Rows, o.Err, o.QueueRead, o.whole = r.AccountFP, r.At, r.Coverage, r.Rows, r.Err, r.QueueRead, r.whole
}

// noteKeepReading lets the Keep leader write a reading down, once if it is one
// the matcher goes on using. Its caller holds the reading permit.
func noteKeepReading(ctx context.Context, o Observation, taken *keepSnapshot) error {
	hook, _ := ctx.Value(keepReadKey{}).(keepReadHook)
	if hook.record == nil || !o.Identified() || taken != nil && taken.noted {
		return nil
	}
	err := hook.record(ctx, o)
	if err == nil && taken != nil {
		taken.noted = true
	}
	return err
}

// keepState is the state of a known item as the provider says now, by its id.
// ObservedFailed is also an item that is gone.
func (s *Service) keepState(ctx context.Context, e *entry, provider, hash, id string) (ObservedState, error) {
	kind := ObservedTorrent
	id, queued := strings.CutPrefix(id, keepQueuedPrefix)
	if queued {
		kind = ObservedQueue
	}
	if s.entryByID(provider) != e {
		return ObservedUnknown, errKeepLookupAccount
	}
	l := s.lookupKeepItem(ctx, e, kind, id)
	switch {
	case l.Answer == KeepGone, l.Answer == KeepPresent && l.Hash != hash:
		return ObservedFailed, nil
	case l.Answer == KeepPresent:
		return l.State, nil
	case IsKeepNotQueued(l.Err):
		// It became a torrent or is gone: only the list tells.
		e.keepKnown().missed(hash)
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
