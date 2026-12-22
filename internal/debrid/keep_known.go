package debrid

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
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

// keepPauseMin and keepPauseMax bound the pause after a read that failed.
const keepPauseMin, keepPauseMax = time.Minute, 30 * time.Minute

// keepLeftAfter is the failed read of the newest page in a row at which nobody
// waits for the account any more.
const keepLeftAfter = 3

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
	account string                    // its user, as Keep names it (Observation.AccountFP)
	last    *keepSnapshot             // the last reading of the whole list that ended
	changes map[keepRowKey]keepChange // newer than last
	page    keepPage
	whole   keepTry // reading the whole list

	// The torrents that are on the account and not in the last reading ask for
	// another one. If that does not show them either, the next such reading
	// waits (seek).
	want map[string]bool
	seek keepTry
}

// keepSnapshot is a reading as it was. noted, guarded by the reading permit,
// are the entries the leader has written it down for: two can name the same
// account.
type keepSnapshot struct {
	Observation
	began  time.Time
	byHash map[string][]ObservedItem
	noted  map[*entry]bool
}

// keepPage is the last read of the newest page in its proper form, on Offcloud
// of the whole history, and what came of the reads since.
type keepPage struct {
	at   time.Time
	rows []ObservedItem
	keepTry
}

// keepTry is a read that failed so many times in a row. Its error is
// everybody's answer until the next try.
type keepTry struct {
	failed int
	err    error
	next   time.Time
}

func (t *keepTry) fails(err error, now time.Time, first, longest time.Duration) {
	t.next = now.Add(min(first<<min(t.failed, 10), longest))
	t.failed, t.err = t.failed+1, err
}

func (t *keepTry) rests(now time.Time) bool { return now.Before(t.next) }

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
	k.note(it, at)
}

// note is learn with the lock held. A torrent without a usable id is known as
// long as its page (items).
func (k *keepKnown) note(it ObservedItem, at time.Time) {
	key := it.known()
	if it.ID == "" || k.last != nil && at.Before(k.last.began) || k.changes[key].at.After(at) {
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

// took takes a reading of the whole list that began and is over at the given
// times, and returns it when it ended, at the list's end or at Ether's own
// limit: it replaces the last, with every change from before it began. Of one
// that broke off only the newest page is left. A reading Ether itself held back
// is as if it had not been made, and one without a time (no clock, no
// authority) is nobody's but its caller's.
func (k *keepKnown) took(p Provider, o Observation, began, now time.Time) *keepSnapshot {
	if o.held || o.At.IsZero() {
		return nil
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if o.AccountFP != "" {
		if k.account != "" && k.account != o.AccountFP { // another user's now
			k.last, k.changes, k.page = nil, nil, keepPage{}
		}
		k.account = o.AccountFP
	}
	if o.reach.newest {
		k.page = keepPage{at: began, rows: o.reach.page}
	} else if !keepReadsPage(p) {
		k.page.fails(o.Err, now, keepPauseMin, keepPauseMax)
	}
	if !o.reach.newest || o.Coverage != CoverageComplete && !o.reach.ended {
		for _, r := range o.reach.page {
			k.note(r, began)
		}
		k.whole.fails(o.Err, now, keepPauseMin, keepPauseMax)
		return nil
	}
	k.last = &keepSnapshot{Observation: o, began: began, byHash: map[string][]ObservedItem{}, noted: map[*entry]bool{}}
	for _, r := range o.Rows {
		k.last.byHash[r.Hash] = append(k.last.byHash[r.Hash], r)
	}
	maps.DeleteFunc(k.changes, func(_ keepRowKey, c keepChange) bool { return c.at.Before(began) })
	// What this reading does not show either, another at once would not.
	maps.DeleteFunc(k.want, func(hash string, _ bool) bool { return len(k.last.byHash[hash]) > 0 })
	if len(k.want) > 0 {
		k.seek.fails(nil, now, keepPageLife, keepReadingLife)
	} else {
		k.seek = keepTry{}
	}
	k.want, k.whole = nil, keepTry{}
	return k.last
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

// serves is the last reading while it counts. due means that another is to be
// made: there is none, the last try failed, or a torrent is missing from it.
func (k *keepKnown) serves(now time.Time) (last *keepSnapshot, due bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if last = k.last; last != nil && !now.Before(last.began.Add(keepReadingLife)) {
		last = nil
	}
	return last, !k.whole.rests(now) && (last == nil || k.whole.failed > 0 || len(k.want) > 0 && !k.seek.rests(now))
}

// unread is the read that keeps the account from being used: that of its newest
// page, or the whole reading if the account refuses the login or has never said
// whose it is. The caller holds the lock.
func (k *keepKnown) unread() keepTry {
	if k.account == "" || errors.Is(k.whole.err, ErrAuth) {
		return k.whole
	}
	return k.page.keepTry
}

// left reports that err is why nobody waits for the account any more. One good
// read brings it back.
func (k *keepKnown) left(err error) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	t := k.unread()
	return errors.Is(err, ErrAuth) || t.failed >= keepLeftAfter && errors.Is(err, t.err)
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
	for _, r := range k.page.rows {
		if r.ID == "" && (hash == "" || r.Hash == hash) {
			out = append(out, r)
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

// keepKnown is the knowledge of the account. Who asks the provider takes it
// first and writes the answer there: once the account is removed, that is
// nobody's any more.
func (p *accountPacer) keepKnown() *keepKnown {
	p.known.CompareAndSwap(nil, &keepKnown{})
	if k := p.known.Load(); k != nil {
		return k
	}
	return &keepKnown{} // removed just now
}

func (e *entry) keepKnown() *keepKnown {
	if e.api == nil {
		return &keepKnown{}
	}
	return e.api.keepKnown()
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
	k := e.keepKnown()
	perr := s.keepPage(ctx, e, k, nil)
	found, err := k.find(e.p, hash, not)
	if perr != nil && found.id == "" {
		return keepFound{}, perr
	}
	return found, err
}

// keepInventory is the matcher's view of one account: the last reading of its
// whole list, whoever asked for it, what happened since, and the newest page.
// With read, what of it is due is read first; without, the view says so (Due).
// An account whose list never reads whole is used by the rest, and one whose
// newest page nobody can read shows what is known of it and its error.
func (s *Service) keepInventory(ctx context.Context, e *entry, cfg config.DebridProvider, read bool) KeepInventory {
	k, o, due := e.keepKnown(), s.keepView(e, cfg), false
	var own []ObservedItem // of a reading that nobody else has
	err := func() error {
		release, err := k.reading.take(ctx)
		if err != nil {
			return err
		}
		defer release()
		last, again := k.serves(s.now())
		if due = again && !read; due {
			return nil
		}
		if again {
			o, last = s.readKeepAccount(ctx, e, cfg, nil)
		} else if last != nil {
			o.take(last.Observation)
		}
		err = noteKeepReading(ctx, e, o, last)
		if again && (o.held || o.At.IsZero()) {
			own = o.Rows
		} else {
			o.Err = nil // what it says of the account, took has written down
		}
		return err
	}()
	switch {
	case err != nil || o.Err != nil || due:
	case read:
		o.Err = s.keepPage(ctx, e, k, o.Current)
	default:
		due, o.Err = k.paged(e.p, s.now())
	}
	if err != nil { // what is not written down is not used
		o.Rows, o.Err = nil, err
	} else {
		o.Rows, o.AccountFP = k.items("", own...), cmp.Or(o.AccountFP, k.user())
	}
	inv := o.inventory()
	inv.Due = due
	inv.Left, inv.NoAdds = inv.Err != nil && k.left(inv.Err), !s.keepAdds.enabled(keepClass(cfg.Kind))
	inv.State = func(ctx context.Context, hash, id string) KeepLookup {
		return s.keepState(ctx, e, cfg.ID, hash, id)
	}
	inv.Files = func(ctx context.Context, hash, id string) ([]KeepFile, error) {
		out, err := o.Files(ctx, hash, id)
		if errors.Is(err, ErrGone) || errors.Is(err, ErrListIncomplete) && !errors.Is(err, ErrFilesIncomplete) {
			// The item may have ended since it was listed.
			switch l := s.keepState(ctx, e, cfg.ID, hash, id); {
			case l.Ended(hash):
				return nil, ErrGone
			case errors.Is(l.Err, ErrKeepRequestsSpent):
				return nil, ErrKeepRequestsSpent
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
func noteKeepReading(ctx context.Context, e *entry, o Observation, taken *keepSnapshot) error {
	hook, _ := ctx.Value(keepReadKey{}).(keepReadHook)
	if hook.record == nil || !o.Identified() || taken != nil && taken.noted[e] {
		return nil
	}
	err := hook.record(ctx, o)
	if err == nil && taken != nil {
		taken.noted[e] = true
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
	k := e.keepKnown()
	l := s.lookupKeepItem(ctx, e, kind, id)
	if IsKeepNotQueued(l.Err) {
		// It became a torrent or is gone: only the list tells.
		k.missed(hash)
	}
	return l
}
