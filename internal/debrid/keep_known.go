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

// keepPauseMax is the longest pause after a reading that failed.
const keepPauseMax = 30 * time.Minute

// keepPatience is the reading in a row that breaks off at which Ether stops
// waiting for a better one.
const keepPatience = 3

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
	account string // its user, as Keep names it (Observation.AccountFP)
	last    *keepSnapshot
	changes map[keepRowKey]keepChange // newer than last
	page    keepPage

	// A reading is made early for the torrents that are on the account and not
	// in the last one (want), or since the last one broke off (broken in a
	// row; failed is the last of them unless it serves). The first such reading
	// comes at once. Those after it wait for next, with growing pauses, until
	// one settles it.
	want   map[string]bool
	failed *Observation
	broken int
	read   int // readings so far
	pause  time.Duration
	next   time.Time
}

// keepSnapshot is a reading as it was. noted, guarded by the reading permit,
// are the provider ids the leader has written it down for: two entries can
// name the same account.
type keepSnapshot struct {
	Observation
	began  time.Time
	byHash map[string][]ObservedItem
	noted  map[string]bool
}

// keepPage is the last read of the newest page, on Offcloud of the whole
// history. err is what keeps it from showing that a torrent is not there.
type keepPage struct {
	at     time.Time
	rows   []ObservedItem
	err    error
	broken int // reads in a row that failed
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

func (p *keepPermit) ready() { p.once.Do(func() { p.c = make(chan struct{}, 1) }) }

func (p *keepPermit) take(ctx context.Context) (release func(), err error) {
	p.ready()
	select {
	case p.c <- struct{}{}:
		return func() { <-p.c }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// try takes the permit if nobody has it.
func (p *keepPermit) try() (release func(), ok bool) {
	p.ready()
	select {
	case p.c <- struct{}{}:
		return func() { <-p.c }, true
	default:
		return nil, false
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
		// A quarter at once, so that not every change has to look for the oldest.
		oldest := slices.SortedFunc(maps.Keys(k.changes), func(a, b keepRowKey) int { return k.changes[a].at.Compare(k.changes[b].at) })
		for _, key := range oldest[:keepChangesMax/4] {
			delete(k.changes, key)
		}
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
	k.page.at = time.Time{}
}

// drop forgets the account.
func (k *keepKnown) drop() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.account, k.last, k.changes, k.page = "", nil, nil, keepPage{}
	k.want, k.failed, k.broken, k.pause, k.next = nil, nil, 0, 0, time.Time{}
}

// took takes a reading of the whole list that began and is over at the given
// times, and returns it when the matcher may use it. One that came to an end,
// at the list's or at Ether's own limit, replaces the last, with every change
// from before it began. One that broke off changes nothing, but from the third
// in a row on it serves as far as it got if it has the newest page: an account
// that never reads whole takes adds all the same. A reading Ether itself held
// back is as if it had not been made, and one without a time (no clock, no
// authority) is nobody's but its caller's.
func (k *keepKnown) took(o Observation, began, now time.Time) *keepSnapshot {
	if o.held || o.At.IsZero() {
		return nil
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.read++
	k.account = cmp.Or(o.AccountFP, k.account)
	early := len(k.want) > 0 || k.broken > 0
	if o.Coverage == CoverageComplete || o.reach.ended {
		k.broken = 0
	} else {
		k.broken++
		if early {
			k.rest(now, keepPauseMax)
		}
		if k.broken < keepPatience || !o.reach.newest {
			k.failed = &o
			return nil
		}
	}
	taken := &keepSnapshot{Observation: o, began: began, byHash: map[string][]ObservedItem{}, noted: map[string]bool{}}
	for _, r := range o.Rows {
		taken.byHash[r.Hash] = append(taken.byHash[r.Hash], r)
	}
	k.last, k.failed = taken, nil
	maps.DeleteFunc(k.changes, func(_ keepRowKey, c keepChange) bool { return c.at.Before(began) })
	if o.reach.newest && !o.reach.odd {
		k.page = keepPage{at: began, rows: o.Rows}
	}
	// What this reading does not show either, another at once would not.
	maps.DeleteFunc(k.want, func(hash string, _ bool) bool { return len(taken.byHash[hash]) > 0 })
	switch {
	case k.broken > 0:
	case len(k.want) > 0:
		k.rest(now, keepReadingLife)
	default:
		k.pause, k.next = 0, time.Time{}
	}
	k.want = nil
	return taken
}

// rest puts the next early reading off, each time for longer.
func (k *keepKnown) rest(now time.Time, longest time.Duration) {
	k.pause = min(max(2*k.pause, keepPageLife), longest)
	k.next = now.Add(k.pause)
}

// errKeepListChanged: the pages of a list did not belong together.
var errKeepListChanged = fmt.Errorf("debrid: the list changed while it was read: %w", ErrListIncomplete)

// missed asks for a reading, since the account has the torrent and the last
// one does not show it.
func (k *keepKnown) missed(hash string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.want == nil {
		k.want = map[string]bool{}
	}
	k.want[hash] = true
}

// readings counts those that were made.
func (k *keepKnown) readings() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.read
}

// answer is the one answer to a caller that needs the account: the last
// reading while it counts, or the one that failed. Neither means that the
// caller has to make one. before counts the readings when it came: one made
// while it waited is its answer, whatever came of it.
func (k *keepKnown) answer(now time.Time, before int) (*keepSnapshot, *Observation) {
	k.mu.Lock()
	defer k.mu.Unlock()
	last, waited := k.last, k.read != before
	if last != nil && !now.Before(last.began.Add(keepReadingLife)) {
		last = nil
	}
	due := (k.broken > 0 || len(k.want) > 0) && !now.Before(k.next)
	switch {
	case k.failed != nil && (waited || last == nil && !due):
		return nil, k.failed
	case last != nil && (waited || !due):
		return last, nil
	}
	return nil, nil
}

// left reports that nobody waits for the account to be read any more. One good
// reading, or page, brings it back.
func (k *keepKnown) left(err error) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return errors.Is(err, ErrAuth) || k.broken >= keepPatience || k.page.broken >= keepPatience
}

// items are the known items of one torrent, or all with no hash and the ones
// another reading saw, in a fixed order.
func (k *keepKnown) items(hash string, seen ...ObservedItem) (out []ObservedItem) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.last != nil {
		rows := k.last.Rows
		if hash != "" {
			rows = k.last.byHash[hash]
		}
		seen = slices.Concat(rows, seen)
	}
	for _, r := range seen {
		if _, ok := k.changes[r.known()]; !ok {
			out = append(out, r)
		}
	}
	for _, c := range k.changes {
		if c.State != ObservedFailed && (hash == "" || c.Hash == hash) {
			out = append(out, c.ObservedItem)
		}
	}
	slices.SortFunc(out, func(a, b ObservedItem) int {
		return cmp.Or(cmp.Compare(a.Hash, b.Hash), cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.ID, b.ID), cmp.Compare(a.State, b.State))
	})
	return slices.CompactFunc(out, func(a, b ObservedItem) bool { return a.ID != "" && a.Hash == b.Hash && a.known() == b.known() })
}

// user is the account's, as far as Ether has met it.
func (k *keepKnown) user() string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.account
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
	if it.ID == "" {
		return
	}
	k.learn(it, now)
	k.mu.Lock()
	defer k.mu.Unlock()
	k.page.rows = append(slices.Clip(k.page.rows), it) // it is there since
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
// that settles this by itself (keepPolicy.settles) reads nothing here. The
// caller holds the account's slot.
func (s *Service) keepLook(ctx context.Context, e *entry, hash, not string) (keepFound, error) {
	if keepListsAtAdd(e.p) {
		return keepFound{}, nil
	}
	perr := s.keepPage(ctx, e, nil)
	found, err := e.keepKnown().find(e.p, hash, not)
	if perr != nil && found.id == "" {
		return keepFound{}, perr
	}
	return found, err
}

// paged is what the newest page says of an account while its read serves: due
// when it is to be read. An account whose adds need none has none.
func (e *entry) paged(now time.Time) (due bool, err error) {
	if !keepFinds(e.p) || keepListsAtAdd(e.p) {
		return false, nil
	}
	k := e.keepKnown()
	k.mu.Lock()
	defer k.mu.Unlock()
	return !now.Before(k.page.at.Add(keepPageLife)), k.page.err
}

// keepPage reads the newest page unless it was read in the last minutes. One
// reads it at a time, and takes the account's slot (within current) once it is
// its turn. An add, which has the slot (current nil), waits for nobody: it
// reads the page itself.
func (s *Service) keepPage(ctx context.Context, e *entry, current func() bool) error {
	if due, err := e.paged(s.now()); !due {
		return err
	}
	if current == nil {
		if release, ok := e.keepKnown().paging.try(); ok {
			defer release()
		}
		return s.readKeepPage(ctx, e)
	}
	release, err := e.keepKnown().paging.take(ctx)
	if err != nil {
		return err
	}
	defer release()
	if due, err := e.paged(s.now()); !due {
		return err
	}
	return s.readForKeep(ctx, e, current, func(ctx context.Context) error { return s.readKeepPage(ctx, e) })
}

// readKeepPage reads the newest page now. An answer in part shows nothing. A
// row that may be any torrent is remembered as long as the page.
func (s *Service) readKeepPage(ctx context.Context, e *entry) error {
	k, now, key := e.keepKnown(), s.now(), e.config().APIKey
	caller := ctx
	ctx, whole := withKeepWhole(keepShared(ctx))
	rows, blind, err := keepNewest(ctx, e.p)
	scrubProviderError(ctx, &err, key)
	switch {
	case slices.ContainsFunc(rows, func(row ObservedItem) bool {
		return providerCredentialEcho(key, row.ID) || providerCredentialEcho(key, row.Hash)
	}):
		err = errProviderCredentialEcho
	case err == nil && !whole.complete():
		err = ErrListIncomplete
	}
	if err == nil {
		for _, r := range rows {
			k.learn(r, now)
		}
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	switch {
	case err == nil && blind == nil:
		k.page = keepPage{at: now, rows: rows}
	case err == nil:
		k.page = keepPage{at: now, rows: rows, err: blind, broken: k.page.broken + 1}
	case !keepHeldBack(caller, whole, err):
		k.page.broken++
	}
	return cmp.Or(err, blind)
}

// keepInventory is the matcher's view of one account: the last reading of its
// whole list while it counts, whoever asked for it, what happened since, and
// the newest page. With read, what of it is due is read first; without, the
// view says so (Due). An account nobody can read shows what is known of it and
// its error.
func (s *Service) keepInventory(ctx context.Context, e *entry, cfg config.DebridProvider, read bool) KeepInventory {
	k, before := e.keepKnown(), e.keepKnown().readings()
	o, due := s.keepView(e, cfg), false
	var seen []ObservedItem // by a reading that is not the last one
	err := func() error {
		release, err := k.reading.take(ctx)
		if err != nil {
			return err
		}
		defer release()
		last, failed := k.answer(s.now(), before)
		switch {
		case last == nil && failed == nil && !read:
			due = true
			return nil
		case last == nil && failed == nil:
			if o, last = s.readKeepAccount(ctx, e, cfg, nil); last == nil {
				seen = o.Rows
			}
		case last != nil:
			o.take(last.Observation)
		default:
			o.take(*failed)
			seen = o.Rows
			return nil
		}
		err = noteKeepReading(ctx, o, last)
		if last != nil {
			o.Err = nil
		}
		return err
	}()
	if err == nil && o.Err == nil && !due {
		if read {
			o.Err = s.keepPage(ctx, e, o.Current)
		} else {
			due, o.Err = e.paged(s.now())
		}
	}
	if err != nil { // what is not written down is not used
		o.Rows, o.Err = nil, err
	} else {
		o.Rows, o.AccountFP = k.items("", seen...), cmp.Or(o.AccountFP, k.user())
	}
	inv := o.inventory()
	if inv.Due = due; due {
		inv.Err = nil
	}
	inv.Left, inv.NoAdds = inv.Err != nil && k.left(inv.Err), !s.keepAdds.enabled(keepClass(cfg.Kind))
	inv.State = func(ctx context.Context, hash, id string) KeepLookup {
		return s.keepState(ctx, e, cfg.ID, hash, id)
	}
	inv.Files = func(ctx context.Context, hash, id string) ([]KeepFile, error) {
		out, err := o.Files(ctx, hash, id)
		if errors.Is(err, ErrGone) || errors.Is(err, ErrListIncomplete) && !errors.Is(err, ErrFilesIncomplete) {
			// The item may have ended since it was listed.
			if s.keepState(ctx, e, cfg.ID, hash, id).Ended(hash) {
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
	if hook.record == nil || !o.Identified() || taken != nil && taken.noted[o.ProviderID] {
		return nil
	}
	err := hook.record(ctx, o)
	if err == nil && taken != nil {
		taken.noted[o.ProviderID] = true
	}
	return err
}

// keepState is KeepInventory.State on e.
func (s *Service) keepState(ctx context.Context, e *entry, provider, hash, id string) KeepLookup {
	kind := ObservedTorrent
	id, queued := strings.CutPrefix(id, keepQueuedPrefix)
	if queued {
		kind = ObservedQueue
	}
	if s.entryByID(provider) != e {
		return KeepLookup{Kind: kind, Err: errKeepLookupAccount}
	}
	l := s.lookupKeepItem(ctx, e, kind, id)
	if IsKeepNotQueued(l.Err) {
		// It became a torrent or is gone: only the list tells.
		e.keepKnown().missed(hash)
	}
	return l
}

// keepNewest reads the newest page of an account's list: 100 rows on
// Real-Debrid; Offcloud answers with the whole list. blind means that a row may
// be any torrent, err that the page was not read.
func keepNewest(ctx context.Context, p Provider) (rows []ObservedItem, blind, err error) {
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
			return nil, nil, err
		}
		for _, r := range page {
			add(strings.TrimSpace(r.ID), r.Hash, classifyKeepRow(r))
		}
	case *offcloud:
		data, err := p.do(ctx, apiRequest{method: http.MethodGet, path: "/cloud/history", strict: true}, nil)
		if err != nil {
			return nil, nil, err
		}
		page, err := keepListedRows(data, func(r *keepCloudRow) bool { return r.OriginalLink != "" })
		if page == nil {
			return nil, nil, err
		}
		blind = err
		for _, r := range page {
			if link, skip := keepCloudHash(r.Row.OriginalLink); !skip {
				add(r.Row.RequestID, link, r.State)
			}
		}
	}
	return rows, blind, nil
}
