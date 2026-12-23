package keep

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func sighting(status RouteStatus) bool {
	return status == RoutePresent || status == RoutePending || status == RouteCached
}

// PutRoute records positive evidence, including from presence-only lists.
// Only a complete account read can advance the generation or count a miss.
func (s *Store) PutRoute(ctx context.Context, r Route) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		st := s.WithTx(tx)
		if err := st.lockHolds(ctx, r.HoldID); err != nil {
			return err
		}
		if err := st.lockHoldRoutes(ctx, r.HoldID); err != nil {
			return err
		}
		return st.putRoute(ctx, r, nil)
	})
}

// Only a settlement that proved creation supplies a claim. A later sighting
// never replaces it or fills one in for an existing route.
func (s *Store) putRoute(ctx context.Context, r Route, claimID *string) error {
	if r.AccountFP == "" || r.ProviderID == "" || !sighting(r.Status) || r.Origin != OriginAdded && r.Origin != OriginMatched && r.Origin != OriginServed {
		return fmt.Errorf("keep: invalid route")
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		h, err := scanHold(tx.QueryRowContext(ctx, `UPDATE keep_holds SET name=name WHERE id=? RETURNING `+holdColumns, r.HoldID))
		if err != nil {
			return err
		}
		if _, err = rememberSelections(ctx, tx, h, []Selection{r.Selection}); err != nil {
			return err
		}
		selection, err := json.Marshal(r.Selection)
		if err != nil {
			return err
		}
		now, err := s.WithTx(tx).DatabaseTime(ctx)
		if err != nil {
			return err
		}
		// Ready reads a route's status and selection: a new route, or one
		// whose status or (supplied) selection changes, is evidence. The
		// row is locked, so a concurrent change cannot hide behind it.
		var status, stored string
		err = tx.QueryRowContext(ctx, `SELECT status,selection FROM keep_routes WHERE hold_id=? AND provider_id=? AND account_fp=? AND item_id=?`+store.ForUpdate(store.DialectOf(s.pool)), r.HoldID, r.ProviderID, r.AccountFP, r.ItemID).Scan(&status, &stored)
		if errors.Is(err, sql.ErrNoRows) || err == nil && (status != string(r.Status) || string(selection) != "{}" && string(selection) != stored) {
			if err = s.WithTx(tx).noteCopies(ctx, map[int64]string{r.HoldID: r.ProviderID}); err == nil {
				err = s.evidence(ctx, tx, EvidenceHold(r.HoldID))
			}
		}
		if err != nil {
			return err
		}
		erase := ""
		if r.Status == RoutePresent {
			// Whatever time the sighting carries, an earlier failure counts no more.
			failures, err := s.WithTx(tx).applied(ctx, "keep", failedCopyStep)
			if err != nil {
				return err
			}
			erase = eraseFailure(failures)
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO keep_routes(hold_id,provider_id,account_fp,item_id,selection,origin,status,seen_at,updated_at,claim_id,next_due) VALUES(?,?,?,?,?,?,?,?,?,?,NULL)
ON CONFLICT(hold_id,provider_id,account_fp,item_id) DO UPDATE SET
 origin=CASE WHEN keep_routes.origin='matched' THEN keep_routes.origin ELSE excluded.origin END,
 selection=CASE WHEN excluded.selection='{}' THEN keep_routes.selection ELSE excluded.selection END,
 next_due=CASE WHEN excluded.status='present' THEN keep_routes.next_due END,
 status=excluded.status,misses=0,first_miss_at=NULL,seen_at=excluded.seen_at,updated_at=excluded.updated_at`+erase, r.HoldID, r.ProviderID, r.AccountFP, r.ItemID, string(selection), r.Origin, r.Status, ms(r.SeenAt), ms(now), claimID)
		if err != nil || h.Protocol != "torrent" {
			return err
		}
		return s.WithTx(tx).trackHold(ctx, h.ID, now)
	})
}

// ReadStart captures the generation and database time before fetching an inventory.
type ReadStart struct {
	provider, fp string
	generation   int64
	at           time.Time
}

func (s *Store) StartRead(ctx context.Context, provider, fp string) (ReadStart, error) {
	if provider == "" || fp == "" {
		return ReadStart{}, fmt.Errorf("keep: missing account")
	}
	a, err := s.AccountRead(ctx, provider, fp)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return ReadStart{}, err
	}
	at, err := s.DatabaseTime(ctx)
	if err != nil {
		return ReadStart{}, err
	}
	return ReadStart{provider, fp, a.Generation, at}, nil
}

// Listing contains identified torrent rows. Only the scheduled reader
// may supply listing or exact absence evidence. Other sightings can
// break a pair of negatives but never complete one.
type Listing struct {
	// Answered: no list request of the scheduled reading was refused, failed
	// or cut, and the account refused no question about an item, so an item it
	// marks failed did fail. Only such a reading can count towards a failed
	// copy.
	Answered bool
	// Whole: it is Answered and was walked to its end with nothing left out.
	// One that is not leaves open what else an account holds of a torrent.
	Whole     bool
	Items     map[string]ListedCopy
	Place     map[string]int  // the items' order in the list; nil: not known
	Uncertain map[string]bool // hashes with a queued, unfinished or undecidable copy
	CanMiss   bool            // the walk itself proves absence
	// CheckMissing verifies a missing item on a presence-only account.
	// Only RouteGone proves absence. RouteFailed is an item that is there
	// and failed. An empty answer is inconclusive.
	CheckMissing func(id, hash string) RouteStatus
	// CopyFacts asks a finished item of a kept hash, once a recorded one
	// cannot be used, for the files bound to it, in their order. Nil: its answer
	// cannot be used, or a removal of it has begun. NotAsked: it never was.
	CopyFacts func(id, hash string, bound []BoundFile) []CopyFact
	// StillAnswered is asked again after the last request: when the account has
	// refused one by then, the reading counts for no miss and no failure, only
	// for what it shows. Nil: it asks nothing.
	StillAnswered func() bool
	// Over: nothing more can be asked in this reading, as its time is up or the
	// account refused. Nil: it has no end.
	Over    func() bool
	Current func() bool

	failures bool // the server knows failed copies (failedCopyStep)

	// copies is what CopyFacts answered about each item that was asked; nil
	// before it ran. bound is the files bound to each hold before that.
	copies  map[string][]CopyFact
	bound   map[int64][]boundFile
	refused bool                // StillAnswered said no
	stored  map[string]copyTurn // keep_copy_turns of the account, read once
}

// NotAsked is CopyFacts' answer for an item that no question reached: the
// account refused, or the time was up. It keeps its turn.
var NotAsked = []CopyFact{}

// CopyFact is what one listed copy says about one bound file.
type CopyFact uint8

const (
	CopyUnknown CopyFact = iota // its whole answer leaves it open
	CopyHas                     // it has exactly this file
	CopyLacks
)

// BoundFile is a file a title is bound to: its path within the release and
// its size.
type BoundFile struct {
	Path string
	Size int64
}

// boundFile is the file one title is bound to on a hold.
type boundFile struct {
	keep, revision int64
	title          core.RatingKey
	BoundFile
}

// named reports a binding with an exact file. One without has a file that no
// copy has.
func (f boundFile) named() bool { return f.Path != "" && f.Size > 0 }

// holdCopies is what a reading needs of a hold to judge its copies.
type holdCopies struct {
	files    []boundFile
	recorded map[string][]Route // its tracked routes on the account, by item
	adding   bool               // an add of it by Keep is open on the account
}

type ListedCopy struct {
	Hash   string
	Status RouteStatus // RoutePresent, RouteFailed, RoutePending on its way, or empty when it says nothing
}

// failedCopyStep is the keep version that adds what is stored of failed
// copies. Before it no copy is judged failed, and no turn is kept.
const failedCopyStep = 27

// eraseFailure is what every write of a finished sighting adds.
func eraseFailure(failures bool) string {
	if !failures {
		return ""
	}
	return ",first_failed_at=NULL,failed_open_at=NULL"
}

const trackedRoutes = ` FROM keep_routes r JOIN keep_holds h ON h.id=r.hold_id
 WHERE r.account_fp=? AND r.next_due>0 AND r.item_id<>'' AND r.status IN ('present','failed','gone')
 ORDER BY r.provider_id,r.hold_id,r.item_id`

func trackedRoutesSQL(failures bool) string {
	stored := `r.first_failed_at,r.failed_open_at`
	if !failures {
		stored = `CAST(NULL AS BIGINT),CAST(NULL AS BIGINT)`
	}
	return `SELECT r.provider_id,r.hold_id,r.item_id,h.content_key,r.status,r.updated_at,r.first_miss_at,r.gone_at,r.seen_at,` + stored + trackedRoutes
}

type readRoute struct {
	provider, id, hash string
	hold, updated      int64
	seenAt             int64
	status             RouteStatus
	first, gone        sql.NullInt64
	firstFailed, open  sql.NullInt64 // first_failed_at, failed_open_at
}

// failing reports a first failure that still counts. A finished sighting
// erases it; one recorded by an older server, which does not know the column,
// leaves it but is seen later. One in the future was written before the clock
// went back.
func (r readRoute) failing(now time.Time) bool {
	return r.firstFailed.Valid && r.firstFailed.Int64 > r.seenAt && r.firstFailed.Int64 <= ms(now)
}

// known reports a copy confirmed as failed, also after its item is gone.
func (r readRoute) known() bool {
	return r.status == RouteFailed || r.status == RouteGone && r.firstFailed.Valid && r.firstFailed.Int64 > r.seenAt
}

// listed reports that the reading shows the recorded copy finished.
func (r readRoute) listed(l Listing) bool {
	item := l.Items[r.id]
	return item.Hash == r.hash && item.Status == RoutePresent
}

// unusable reports that a reading leaves nothing of the recorded copy to
// play: it is missing where that can be proven, or listed as failed, or it
// was confirmed as failed and not seen finished since, whatever its item is
// listed as now.
func (r readRoute) unusable(l Listing) bool {
	item, found := l.Items[r.id]
	return !found && l.CanMiss || l.Answered && (r.known() && !r.listed(l) || item.Hash == r.hash && item.Status == RouteFailed)
}

// proven reports that nothing more is asked about a missing item: the
// listing proves absence, or the exact lookup did.
func (r readRoute) proven(exact map[string]string) bool {
	return exact == nil || r.hash != "" && exact[r.id] == r.hash
}

type readChanges struct {
	seen, reset, first, second []readRoute
	failing, failed            []readRoute // first reading that says failed, and the one that decides
	open                       []int64     // holds of a failing copy that this reading leaves open
	unchecked                  []readRoute
	unread                     []*readHold         // holds with copies to read
	tied                       []Route             // copies to record
	before, turns              map[string]copyTurn // of the items asked, before and after
	stale                      []string            // items whose turn goes
	outage, unresolved         bool
	failures                   bool // Listing.failures

	// The holds whose copies were read, as they were judged, and as they
	// are once locked.
	judged map[int64]holdCopies
	again  func() (map[int64]holdCopies, error)
}

// verdict is what a reading says of a torrent whose recorded copies are not
// all listed as finished. It is one answer, for a missing and for a failed
// copy, and everything that asks about the torrent asks it.
type verdict uint8

const (
	copyLost   verdict = iota // a title has its file on no copy
	copyHeld                  // each title has its file on a listed copy
	copyUnsaid                // its copies are read whole and leave it open
	copyOpen                  // something about it was not read or not answered
	copyWaits                 // the turn of one of its copies has not come
)

// copyTurn is what is stored of the questions to one listed copy: when it was
// last asked, and since when its answers leave something open, or 0.
type copyTurn struct{ asked, open int64 }

func (t copyTurn) next(said bool, now time.Time) copyTurn {
	t.asked = ms(now)
	switch {
	case said:
		t.open = 0
	case t.open == 0:
		t.open = t.asked
	}
	return t
}

// uncounted is t after a reading that counts for nothing asked the copy: it is
// at the end of the line, and what its answers left open is as old as it was.
func (t copyTurn) uncounted(now time.Time) copyTurn {
	if t.open > 0 {
		t.open += ms(now) - t.asked
	}
	t.asked = ms(now)
	return t
}

// spent reports that the copy was asked twice, a day apart, and said nothing
// either time: nobody waits for it any longer.
func (t copyTurn) spent() bool { return t.open > 0 && t.asked-t.open >= openFailure.Milliseconds() }

// readHold is such a torrent.
type readHold struct {
	id   int64
	hash string
	holdCopies
	lost, certain bool                // a recorded copy cannot be used; for certain: it failed, or is proven gone
	unsure        bool                // a recorded copy is not listed, and not proven gone
	finished      []string            // the listed finished items of the hash
	turns         map[string]copyTurn // Listing's, by item
	busy, odd     bool                // it lists one still on its way; one that says nothing
	seen          bool                // a recorded copy is listed as finished
	covered       bool                // one of those has every title's file on its own
	there         bool                // so has a recorded copy listed in any state
	verdict       verdict
	loose         bool // the reading itself leaves open what the account has of it
	pending       bool // so does the answer of a copy that is not spent
}

// asks is how many of its copies are asked: a torrent with more than a
// reading's budget has only the first in the list asked, and stays open.
func (h *readHold) asks() int { return min(len(h.finished), maxMissingChecks) }

// unsettled reports an item that an open add of Keep's may have made.
func (h *readHold) unsettled(id string) bool { return h.adding && len(h.recorded[id]) == 0 }

// covers reports that a recorded item has the files of all titles, against
// the paths verified at binding.
func (h *readHold) covers(id string) bool {
	return !slices.ContainsFunc(h.files, func(f boundFile) bool {
		return !f.named() || !slices.ContainsFunc(h.recorded[id], func(r Route) bool { return r.Selection.Covers(f.Path) })
	})
}

// holds gathers the torrents with a recorded copy that the reading does not
// list as finished. A reading that proves nothing has none.
func (a ReadStart) holds(ctx context.Context, s *Store, routes []readRoute, l Listing, now time.Time, exact map[string]string) (map[int64]*readHold, error) {
	out := map[int64]*readHold{}
	if !l.CanMiss && !l.Answered {
		return out, nil
	}
	for _, r := range routes {
		if out[r.hold] == nil && !r.listed(l) {
			out[r.hold] = &readHold{id: r.hold, hash: r.hash}
		}
	}
	if len(out) == 0 {
		return out, nil
	}
	copies, err := s.holdCopies(ctx, a, slices.Sorted(maps.Keys(out)))
	if err != nil {
		return nil, err
	}
	of := map[string][]*readHold{}
	for id, h := range out {
		h.holdCopies = copies[id]
		of[h.hash] = append(of[h.hash], h)
	}
	for _, r := range routes {
		h := out[r.hold]
		if h == nil {
			continue
		}
		if l.Items[r.id].Hash == r.hash && h.covers(r.id) {
			h.there = true
			h.covered = h.covered || r.listed(l)
		}
		h.seen = h.seen || r.listed(l)
		if _, found := l.Items[r.id]; !found && r.status == RoutePresent && exact != nil && !r.proven(exact) {
			h.unsure = true
		}
		if r.unusable(l) && !a.newer(r, now) {
			h.lost = true
			_, found := l.Items[r.id]
			h.certain = h.certain || found || r.status != RoutePresent || r.proven(exact)
		}
	}
	for id, item := range l.Items {
		for _, h := range of[item.Hash] {
			switch item.Status {
			case RoutePresent:
				h.finished = append(h.finished, id)
			case RouteFailed: // no copy, and none to wait for
			case RoutePending:
				h.busy = true
			default:
				h.odd = true
			}
		}
	}
	for _, h := range out {
		slices.SortFunc(h.finished, func(x, y string) int {
			return cmp.Or(cmp.Compare(l.Place[x], l.Place[y]), cmp.Compare(len(y), len(x)), cmp.Compare(y, x))
		})
	}
	return out, nil
}

// turnsKept is how long the turn of an item that no list has any more is
// stored, where none of them was whole.
const turnsKept = 30 * 24 * time.Hour

// copyTurns reads the turns of the account's items, and which of them go: the
// item is gone from a whole list or for turnsKept, or no copy of its torrent
// is lost any more, or the turn is from before the clock went back. An open
// time counts only within the present failure of the recorded copy.
func (s *Store) copyTurns(ctx context.Context, fp string, routes []readRoute, l *Listing, now time.Time) (turns map[string]copyTurn, stale []string, err error) {
	if l.CopyFacts == nil || !l.failures {
		return nil, nil, nil
	}
	since := map[string]int64{} // by torrent with a lost copy: when that failed, or 0
	for _, r := range routes {
		at := int64(0)
		switch item, found := l.Items[r.id]; {
		case r.firstFailed.Valid && (r.known() || r.failing(now)):
			at = r.firstFailed.Int64
		case item.Status == RouteFailed:
			at = ms(now)
		case r.status == RoutePresent && found:
			continue
		}
		since[r.hash] = max(since[r.hash], at)
	}
	if l.stored == nil {
		stored := map[string]copyTurn{}
		if err := s.each(ctx, `SELECT item_id,asked_at,open_at FROM keep_copy_turns WHERE account_fp=?`, func(rows *sql.Rows) error {
			var id string
			var t copyTurn
			err := rows.Scan(&id, &t.asked, &t.open)
			stored[id] = t
			return err
		}, fp); err != nil {
			return nil, nil, err
		}
		l.stored = stored
	}
	turns = map[string]copyTurn{}
	for id, t := range l.stored {
		item, found := l.Items[id]
		first, lost := since[item.Hash]
		if t.asked > ms(now) || found && !lost || !found && (l.Whole || t.asked < ms(now.Add(-turnsKept))) {
			stale = append(stale, id)
			continue
		}
		if t.open < first {
			t.open = 0
		}
		turns[id] = t
	}
	return turns, stale, nil
}

// newer reports a route written since the reading began, which it says
// nothing about. A time later than now is from before the clock went back.
func (a ReadStart) newer(r readRoute, now time.Time) bool {
	return r.updated >= ms(a.at) && r.updated <= ms(now)
}

// judge takes the copies of a torrent together, title by title. A copy that
// has the exact file proves its title, whatever the others say. A title is
// lost only when each copy says it lacks the file and nothing is left open.
// Copies to read go to c.unread, proven ones to c.tied. One that the reading
// did not come to keeps its title waiting, unless it is spent.
func (a ReadStart) judge(c *readChanges, h *readHold, l Listing, now time.Time) verdict {
	if h.covered {
		return copyHeld
	}
	has, unsaid, fresh := make([]bool, len(h.files)), make([]bool, len(h.files)), make([]bool, len(h.files))
	wanted := false
	for i, f := range h.files {
		if !f.named() {
			continue
		}
		for _, id := range h.finished {
			has[i] = has[i] || slices.ContainsFunc(h.recorded[id], func(r Route) bool { return r.Selection.Covers(f.Path) })
		}
		wanted = wanted || !has[i]
	}
	h.loose, h.pending = h.odd || h.adding || h.unsure || !l.Whole && !l.CanMiss, false
	open, waits := h.odd || h.adding || !l.Whole && !l.CanMiss, false
	for i, id := range h.finished {
		if !wanted || !h.lost || !h.certain || l.CopyFacts == nil {
			break
		}
		// A recorded copy is asked as well: its selection cannot tell a file
		// it lacks from one that its answer left open.
		recorded := h.recorded[id]
		if h.unsettled(id) {
			open = true // it may be that add's: its settlement records it
			continue
		}
		if i >= h.asks() {
			open, h.loose = true, true
			break
		}
		if l.copies == nil {
			if n := len(c.unread); n == 0 || c.unread[n-1] != h {
				c.unread = append(c.unread, h)
			}
			continue
		}
		turn := h.turns[id]
		facts, asked := l.copies[id]
		if !asked {
			open, waits = true, waits || !turn.spent()
			continue
		}
		// No answer, or the bindings are not the ones it was read under.
		// A removal cannot begin while the torrent is bound, so the check
		// made with the read stands as long as these are unchanged.
		// Asking again here would need the claims database inside this
		// write, which can block.
		read := facts != nil && slices.Equal(h.files, l.bound[h.id])
		said := read
		for i, f := range h.files {
			said = said && (!f.named() || facts[i] != CopyUnknown)
		}
		turn = turn.next(said, now)
		c.turns[id] = turn
		if !read {
			open, h.pending = true, h.pending || !turn.spent()
			continue
		}
		var paths []string
		for i, f := range h.files {
			switch {
			case !f.named():
			case facts[i] == CopyHas:
				if has[i] = true; !slices.Contains(paths, f.Path) {
					paths = append(paths, f.Path)
				}
			case facts[i] == CopyUnknown:
				unsaid[i], fresh[i] = true, fresh[i] || !turn.spent()
			}
		}
		c.tied = append(c.tied, a.ties(h.id, id, recorded, paths, now)...)
	}
	lost, quiet := false, false
	for i := range h.files {
		lost, quiet = lost || !has[i], quiet || !has[i] && unsaid[i]
		h.pending = h.pending || !has[i] && fresh[i]
	}
	switch {
	case len(h.files) > 0 && !lost:
		return copyHeld
	case waits:
		return copyWaits
	case open:
		return copyOpen
	case quiet:
		return copyUnsaid
	}
	return copyLost
}

// ties is the routes to write for an item proven to have the files at paths:
// a new one with just these, or its recorded ones with those they miss.
func (a ReadStart) ties(hold int64, id string, recorded []Route, paths []string, now time.Time) []Route {
	if len(paths) == 0 {
		return nil
	}
	if len(recorded) == 0 {
		return []Route{{HoldID: hold, ProviderID: a.provider, AccountFP: a.fp, ItemID: id, Selection: Selection{Paths: paths}, Origin: OriginMatched, Status: RoutePresent, SeenAt: now}}
	}
	var out []Route
	for _, r := range recorded {
		more := slices.DeleteFunc(slices.Clone(paths), r.Selection.Covers)
		if len(more) > 0 {
			r.Selection.Paths = append(slices.Clone(r.Selection.Paths), more...)
			r.Status, r.SeenAt = RoutePresent, now
			out = append(out, r)
		}
	}
	return out
}

// openFailure is how long a torrent with a failed copy is asked about while it
// is open whether another copy has the file. Without an end, an item that can
// never be read would keep a failed copy in Ready.
const openFailure = 24 * time.Hour

// open reports that the reading came to all of the torrent's copies and itself
// leaves open whether there is another one.
func (h *readHold) open() bool {
	return h.loose && h.verdict != copyHeld && h.verdict != copyWaits
}

// fails reports that a second reading that says failed decides: the first is
// accountInterval old, no title has another copy, and what is left open was so
// a day ago: of the list (r.open), and of each copy that was asked (copyTurn).
// A torrent with a copy whose turn has not come is not judged.
func (a ReadStart) fails(r readRoute, h *readHold) bool {
	old := func(at sql.NullInt64, wait time.Duration) bool { return at.Valid && at.Int64 <= ms(a.at.Add(-wait)) }
	return old(r.firstFailed, accountInterval) && (h.verdict == copyHeld || h.verdict != copyWaits && !h.pending && (!h.loose || old(r.open, openFailure)))
}

// Count each hold once across all aliases. Missing holds include first
// negatives now and losses in the preceding day. Older losses fall out
// of both sets until the copy is seen again. A copy confirmed as failed that
// is no longer listed was cleaned up: it is in neither set.
//
// An item the listing names is on the account, so a hold with one that has
// every title's file is never missing, whatever the item's state and whatever
// other copies are gone. One marked failed is an answer about it. One in any
// other unfinished state says nothing: it cannot end a freeze.
//
// A copy is failed after two answered scheduled readings that both say so
// (fails), with no finished sighting between them. A finished sighting makes
// it present again. No other answer counts, and neither does a reading taken
// in an outage (applyRead).
func (a ReadStart) changes(routes []readRoute, l Listing, now time.Time, exact map[string]string, holds map[int64]*readHold) readChanges {
	c := readChanges{failures: l.failures, turns: map[string]copyTurn{}}
	held, missing := map[int64]bool{}, map[int64]bool{}
	listed := map[string]bool{}
	for _, item := range l.Items {
		listed[item.Hash] = true
	}
	for _, id := range slices.Sorted(maps.Keys(holds)) {
		h := holds[id]
		h.verdict = a.judge(&c, h, l, now)
	}
	for _, r := range routes {
		h := holds[r.hold]
		if h == nil {
			h = &readHold{seen: r.listed(l), covered: true, verdict: copyHeld}
		}
		item, found := l.Items[r.id]
		here := found && item.Hash == r.hash
		cleaned := r.known() && !found
		recent := r.gone.Valid && r.gone.Int64 >= ms(now.Add(-24*time.Hour))
		if h.seen || !cleaned && (r.status != RouteGone || recent) {
			held[r.hold] = true
		}
		newer := a.newer(r, now)
		if recent && !cleaned && (newer || !here) {
			missing[r.hold] = true
		}
		if newer {
			continue
		}
		covered := h.verdict == copyHeld
		// Only a finished sighting or a proven absence resolves a copy.
		// An unresolved hold can contribute to an outage but never a loss.
		switch {
		case here && item.Status == RoutePresent:
			c.seen = append(c.seen, r)
			continue
		case r.status == RouteGone:
			if recent && here && item.Status != RouteFailed && l.CanMiss && !covered {
				c.unresolved = true
			}
			continue
		case here && item.Status == RouteFailed:
			if l.Answered && r.status == RoutePresent && h.open() {
				c.open = append(c.open, r.hold)
			}
			switch {
			case l.Answered && r.status == RoutePresent && !r.failing(now):
				c.failing = append(c.failing, r)
			case l.Answered && r.status == RoutePresent && a.fails(r, h):
				c.failed = append(c.failed, r)
			case r.first.Valid:
				c.reset = append(c.reset, r)
			}
			continue
		case found || l.Uncertain[r.hash] || !l.CanMiss && listed[r.hash] && !h.seen,
			!h.seen && (h.busy || h.odd || l.CopyFacts == nil && len(h.finished) > 0):
			if r.first.Valid {
				c.reset = append(c.reset, r)
			}
		case !r.proven(exact):
			c.unchecked = append(c.unchecked, r)
		case h.verdict == copyOpen || h.verdict == copyWaits:
			// The first miss stands and none is added: a later reading decides.
		case h.verdict == copyUnsaid:
			// Nor here, and no later reading decides. A finished copy is
			// listed, so the hold neither weighs in an outage nor keeps a
			// freeze open.
			continue
		case l.CanMiss:
			if !cleaned {
				missing[r.hold] = true
			}
			if !r.first.Valid {
				c.first = append(c.first, r)
			} else if r.first.Int64 <= ms(a.at.Add(-accountInterval)) {
				c.second = append(c.second, r)
			}
			continue
		}
		if l.CanMiss && !covered && !cleaned {
			if !here {
				missing[r.hold] = true
			}
			c.unresolved = true
		}
	}
	// A known copy of the same pack can select a different episode.
	for hold := range missing {
		if h := holds[hold]; h != nil && (h.verdict == copyHeld || h.there) {
			delete(missing, hold)
		}
	}
	empty := l.CanMiss && len(l.Items) == 0 && len(l.Uncertain) == 0
	c.outage = outage(len(held), len(missing), empty)
	return c
}

// outage reports that a reading misses too much of what is kept on the
// account to be believed: a quarter, and of fewer than ten copies at least
// three and half of them. An account that lists nothing at all is not
// believed about even one.
func outage(held, missing int, empty bool) bool {
	switch {
	case empty:
		return missing > 0
	case held < 10:
		return missing >= 3 && 2*missing >= held
	}
	return 4*missing >= held
}

func (s *Store) readRoutes(ctx context.Context, a ReadStart, l *Listing) ([]readRoute, error) {
	failures, err := s.applied(ctx, "keep", failedCopyStep)
	if err != nil {
		return nil, err
	}
	l.failures, l.Answered = failures, l.Answered && failures
	rows, err := s.db.QueryContext(ctx, trackedRoutesSQL(failures), a.fp)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var routes []readRoute
	for rows.Next() {
		var r readRoute
		if err = rows.Scan(&r.provider, &r.hold, &r.id, &r.hash, &r.status, &r.updated, &r.first, &r.gone, &r.seenAt, &r.firstFailed, &r.open); err != nil {
			return nil, err
		}
		// Above the inventory bound retain only further exact
		// sightings. These are bounded by the listing itself, one
		// route per (provider, account, hash, item).
		if len(routes) >= 16000 {
			l.CanMiss, l.CheckMissing, l.CopyFacts, l.Answered, l.Whole = false, nil, nil, false, false
			item := l.Items[r.id]
			if r.provider != a.provider || item.Hash != r.hash || item.Status != RoutePresent {
				continue
			}
		}
		routes = append(routes, r)
	}
	return routes, rows.Err()
}

// boundFiles is the files bound to holds, each in key order.
func (s *Store) boundFiles(ctx context.Context, holds ...int64) (map[int64][]boundFile, error) {
	out := map[int64][]boundFile{}
	for part := range slices.Chunk(holds, 256) {
		if err := s.each(ctx, `SELECT hold_id,keep_id,title_key,revision,file_path,file_size FROM keep_bindings WHERE hold_id IN (`+marks(len(part))+`) ORDER BY hold_id,keep_id,title_key`, func(rows *sql.Rows) error {
			var hold int64
			var f boundFile
			err := rows.Scan(&hold, &f.keep, &f.title, &f.revision, &f.Path, &f.Size)
			out[hold] = append(out[hold], f)
			return err
		}, anys(part)...); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// holdCopies reads what a reading needs of holds to judge their copies.
func (s *Store) holdCopies(ctx context.Context, a ReadStart, holds []int64) (map[int64]holdCopies, error) {
	files, err := s.boundFiles(ctx, holds...)
	if err != nil {
		return nil, err
	}
	out := map[int64]holdCopies{}
	for _, id := range holds {
		out[id] = holdCopies{files: files[id], recorded: map[string][]Route{}}
	}
	for part := range slices.Chunk(holds, 256) {
		in := ` IN (` + marks(len(part)) + `)`
		if err := s.each(ctx, `SELECT hold_id,provider_id,account_fp,selection,item_id,origin,status,misses,seen_generation,seen_at,updated_at FROM keep_routes
 WHERE hold_id`+in+` AND account_fp=? AND next_due>0 AND item_id<>'' AND status IN ('present','failed','gone') ORDER BY hold_id,provider_id,item_id`, func(rows *sql.Rows) error {
			r, err := scanRoute(rows)
			if err == nil {
				out[r.HoldID].recorded[r.ItemID] = append(out[r.HoldID].recorded[r.ItemID], r)
			}
			return err
		}, append(anys(part), a.fp)...); err != nil {
			return nil, err
		}
		if err := s.each(ctx, `SELECT h.id FROM keep_holds h WHERE h.id`+in+` AND EXISTS(SELECT 1 FROM keep_dispatches d WHERE d.content_key=h.content_key AND d.account_fp=?)`, func(rows *sql.Rows) error {
			var id int64
			err := rows.Scan(&id)
			h := out[id]
			h.adding = true
			out[id] = h
			return err
		}, append(anys(part), a.fp)...); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Match the reconciliation pass's per-account lookup budget. Each ID
// gets at most one check across aliases. Conflicts and excess IDs stay
// unresolved. No cursor or transaction is held during these requests.
const maxMissingChecks = 16

// Advance one budget through the distinct IDs per completed reading.
// The account generation survives a restart or leadership change. A list
// within the budget starts elsewhere each time too: on a slow account only
// its first ones are answered in time.
func budgeted(ids []string, generation int64) []string {
	if len(ids) == 0 {
		return nil
	}
	step := 1
	if len(ids) > maxMissingChecks {
		step = maxMissingChecks
	}
	start := int(generation%int64(len(ids))) * step
	out := make([]string, min(len(ids), maxMissingChecks))
	for i := range out {
		out[i] = ids[(start+i)%len(ids)]
	}
	return out
}

// holdTurn is the copies to ask of one torrent, in their order.
type holdTurn struct {
	*readHold
	items []string
}

// inTurn is the copies this reading asks for, within one budget. A turn is a
// copy's own: those never asked come first, then those asked the longest ago.
// A torrent has all of its copies asked for or none, since only together do
// they say that a title is lost, and its place is that of the first of them.
func inTurn(unread []*readHold) []holdTurn {
	var all []holdTurn
	for _, h := range unread {
		t := holdTurn{h, slices.DeleteFunc(slices.Clone(h.finished[:h.asks()]), h.unsettled)}
		slices.SortStableFunc(t.items, func(x, y string) int {
			return cmp.Or(cmp.Compare(h.turns[x].asked, h.turns[y].asked), cmp.Compare(h.turns[x].open, h.turns[y].open))
		})
		all = append(all, t)
	}
	slices.SortStableFunc(all, func(x, y holdTurn) int {
		return cmp.Compare(x.turns[x.items[0]].asked, y.turns[y.items[0]].asked)
	})
	left := maxMissingChecks
	return slices.DeleteFunc(all, func(t holdTurn) bool {
		if len(t.items) > left {
			return true
		}
		left -= len(t.items)
		return false
	})
}

// readCopies asks listed copies for the files bound to their hold, one
// budget per reading. The bound hold and its recorded route are the durable
// reference Keep commits before it reads the removals: they protect the hash,
// so every item of it, from a removal that begins later, and CopyFacts
// refuses one that has begun. The bindings read here must still be the hold's
// when the copy is recorded (judge): the reference has then stood all along,
// because a binding made or changed since has another keep or revision.
//
// The copies left when the reading is Over were not asked and keep their turn.
// The one it ends in had its turn: a slow one would be first for ever.
func (s *Store) readCopies(ctx context.Context, l *Listing, turn []holdTurn) error {
	l.copies = map[string][]CopyFact{}
	ids := make([]int64, len(turn))
	for i, h := range turn {
		ids[i] = h.id
	}
	var err error
	if l.bound, err = s.boundFiles(ctx, ids...); err != nil {
		return err
	}
	for _, h := range turn {
		files := l.bound[h.id]
		want := make([]BoundFile, len(files))
		for i, f := range files {
			want[i] = f.BoundFile
		}
		for _, id := range h.items {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !l.Current() {
				return ErrStale
			}
			if len(files) == 0 {
				break // nothing is bound to it any more
			}
			if l.Over != nil && l.Over() {
				return nil
			}
			facts := l.CopyFacts(id, h.hash, want)
			if facts != nil && len(facts) == 0 {
				continue // NotAsked
			}
			if len(facts) != len(files) {
				facts = nil
			}
			l.copies[id] = facts
		}
	}
	return nil
}

func (l *Listing) checkMissing(ctx context.Context, generation int64, routes []readRoute, gone map[string]string) error {
	hashes := map[string]string{}
	var ids []string
	for _, r := range routes {
		if hash, ok := hashes[r.id]; ok {
			if hash != r.hash {
				hashes[r.id] = ""
			}
		} else {
			hashes[r.id] = r.hash
			ids = append(ids, r.id)
		}
	}
	for _, id := range budgeted(ids, generation) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !l.Current() {
			return ErrStale
		}
		if l.Over != nil && l.Over() {
			return nil
		}
		hash := hashes[id]
		if hash == "" {
			continue
		}
		switch status := l.CheckMissing(id, hash); status {
		case RouteGone:
			gone[id] = hash
		case RoutePresent, RoutePending, RouteFailed:
			if l.Items == nil {
				l.Items = map[string]ListedCopy{}
			}
			l.Items[id] = ListedCopy{Hash: hash, Status: status}
		}
	}
	return nil
}

// RecordSightings applies positive listings from other work. They can
// never supply a negative or a failure, regardless of walk coverage.
func (s *Store) RecordSightings(ctx context.Context, provider, fp string, at time.Time, l Listing) error {
	l.CanMiss, l.CheckMissing, l.CopyFacts, l.Answered, l.Whole = false, nil, nil, false, false
	return s.CompleteRead(ctx, ReadStart{provider: provider, fp: fp, at: at}, l)
}

// CompleteRead applies only to routes that predate the read. A sighting
// resets the first miss. Only complete walks may change the account freeze.
func (s *Store) CompleteRead(ctx context.Context, a ReadStart, l Listing) error {
	if a.at.IsZero() || l.Current == nil || !l.Current() {
		return ErrStale
	}
	for id, item := range l.Items {
		if id == "" || item.Hash == "" || item.Status != "" && item.Status != RoutePresent && item.Status != RoutePending && item.Status != RouteFailed {
			return fmt.Errorf("keep: invalid sighting")
		}
	}
	var exact map[string]string
	if !l.CanMiss && l.CheckMissing != nil {
		exact = map[string]string{}
		l.CanMiss = true
	}
	var notice bool
	var plan []readRoute
	var unread []*readHold
	apply := func(st *Store) (int64, error) {
		if l.StillAnswered != nil && !l.StillAnswered() {
			l.CanMiss, l.Answered, l.Whole, l.refused = false, false, false, true
		}
		routes, err := st.readRoutes(ctx, a, &l)
		if err != nil {
			return 0, err
		}
		now, err := st.DatabaseTime(ctx)
		if err != nil {
			return 0, err
		}
		holds, err := a.holds(ctx, st, routes, l, now, exact)
		if err != nil {
			return 0, err
		}
		turns, stale, err := st.copyTurns(ctx, a.fp, routes, &l, now)
		if err != nil {
			return 0, err
		}
		for _, h := range holds {
			h.turns = turns
		}
		c := a.changes(routes, l, now, exact, holds)
		if c.before, c.stale = turns, stale; l.refused {
			for id := range l.copies {
				c.turns[id] = turns[id].uncounted(now)
			}
		}
		// A healthy reading finishes in this transaction. Only a walk
		// that needs provider I/O must recheck the routes in a new one.
		// The missing items come first: only for one that is gone or
		// failed are the files of other copies read.
		if l.CheckMissing != nil && len(c.unchecked) > 0 {
			plan = c.unchecked
			return 0, nil
		}
		if len(c.unread) > 0 {
			unread = c.unread
			return 0, nil
		}
		if l.copies != nil {
			c.judged = map[int64]holdCopies{}
			for id := range l.bound {
				if h := holds[id]; h != nil {
					c.judged[id] = h.holdCopies
				}
			}
			c.again = func() (map[int64]holdCopies, error) {
				return st.holdCopies(ctx, a, slices.Sorted(maps.Keys(c.judged)))
			}
		}
		if l.CanMiss {
			if _, err = st.db.ExecContext(ctx, `INSERT INTO keep_account_reads(provider_id,account_fp,updated_at) VALUES(?,?,?) ON CONFLICT DO NOTHING`, a.provider, a.fp, ms(now)); err != nil {
				return 0, err
			}
			if err = changed(st.db.ExecContext(ctx, `UPDATE keep_account_reads SET generation=generation+1,previous_complete_at=complete_at,complete_at=?,attempted_at=?,items=?,updated_at=? WHERE provider_id=? AND account_fp=? AND generation=?`, ms(now), ms(a.at), len(l.Items), ms(now), a.provider, a.fp, a.generation)); err != nil {
				return 0, err
			}
		}
		notice, err = st.applyRead(ctx, a, c, now, l.CanMiss)
		if err == nil && !l.Current() {
			return 0, ErrStale
		}
		return 0, err
	}
	_, err := s.fenced(ctx, apply)
	if err == nil && len(plan) != 0 {
		if err = l.checkMissing(ctx, a.generation, plan, exact); err != nil {
			return err
		}
		l.CheckMissing = nil
		_, err = s.fenced(ctx, apply)
	}
	if err == nil && len(unread) != 0 {
		if err = s.readCopies(ctx, &l, inTurn(unread)); err != nil {
			return err
		}
		_, err = s.fenced(ctx, apply)
	}
	if err == nil && notice {
		slog.Warn("keep: account losses frozen", "provider", a.provider)
	}
	return err
}

const missingRoutes = "account_fp=? AND next_due>0 AND status IN ('present','failed') AND first_miss_at IS NOT NULL"

// markGone is what a proven loss writes. The first failure of a copy that
// was confirmed as failed stays: it says so of one that is gone.
func markGone(failures bool) string {
	set := "misses=2,status='gone',gone_at=?"
	if failures {
		set += ",failed_open_at=NULL,first_failed_at=CASE WHEN status='failed' THEN first_failed_at END"
	}
	return set
}

// markOpen writes that a reading left torrents of its account open. The first
// such time counts, unless it is from before the clock went back. The routes
// are locked (lockRead). updated_at stays: this is no evidence about a copy,
// and the reading's other writes go by it.
func (s *Store) markOpen(ctx context.Context, fp string, holds []int64, now time.Time) error {
	for part := range slices.Chunk(holds, 256) {
		if _, err := s.db.ExecContext(ctx, markOpenSQL(len(part)), append([]any{ms(now), ms(now), fp}, anys(part)...)...); err != nil {
			return err
		}
	}
	return nil
}

func markOpenSQL(holds int) string {
	return `UPDATE keep_routes SET failed_open_at=CASE WHEN status='present' AND first_failed_at IS NOT NULL AND (failed_open_at IS NULL OR failed_open_at>?) THEN ? ELSE failed_open_at END
 WHERE account_fp=? AND next_due>0 AND hold_id IN (` + marks(holds) + `)`
}

func (s *Store) keepTurns(ctx context.Context, fp string, turns map[string]copyTurn, stale []string) error {
	for part := range slices.Chunk(stale, 256) {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM keep_copy_turns WHERE account_fp=? AND item_id IN (`+marks(len(part))+`)`, append([]any{fp}, anys(part)...)...); err != nil {
			return err
		}
	}
	for _, id := range slices.Sorted(maps.Keys(turns)) {
		if _, err := s.db.ExecContext(ctx, `INSERT INTO keep_copy_turns(account_fp,item_id,asked_at,open_at) VALUES(?,?,?,?)
ON CONFLICT(account_fp,item_id) DO UPDATE SET asked_at=excluded.asked_at,open_at=excluded.open_at`, fp, id, turns[id].asked, turns[id].open); err != nil {
			return err
		}
	}
	return nil
}

// readWriteSQL sets what a reading says of n routes, named by provider, hold
// and item, with the time each had when it was read. Each database gets the
// form that finds them quickly while its statistics are behind, as after many
// titles were just kept: in the other one it compares every copy of the
// account with every name.
func readWriteSQL(d store.Dialect, set string, n int) string {
	names := `(VALUES ` + strings.TrimSuffix(strings.Repeat("(?,CAST(? AS BIGINT),?,CAST(? AS BIGINT)),", n), ",") + `)`
	where := ` WHERE (provider_id,hold_id,item_id,updated_at) IN ` + names
	if d == store.Postgres {
		where = ` FROM ` + names + ` v WHERE provider_id=v.column1 AND hold_id=v.column2 AND item_id=v.column3 AND updated_at=v.column4`
	}
	return `UPDATE keep_routes SET ` + set + `,updated_at=?` + where + ` AND account_fp=? AND next_due>0`
}

func (s *Store) applyRead(ctx context.Context, a ReadStart, c readChanges, now time.Time, complete bool) (bool, error) {
	// An outage blocks every second miss. Record it once, on the first
	// reading that misses a copy in it: the provider can come back in
	// parts, and what it then still leaves out may be too little to look
	// like an outage. Recovery discards the whole account's negative run,
	// including misses on this reading.
	var notice, thawed bool
	if len(c.failing)+len(c.failed)+len(c.open)+len(c.turns)+len(c.stale) > 0 {
		// An account in trouble is not believed about single copies either:
		// such a reading neither begins nor completes a failure, and leaves
		// nothing open, and no turn goes. The items are listed all the same,
		// which ends a run of misses, and the copies it asked go to the end of
		// the line.
		suspect := c.outage
		if !suspect {
			if err := s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM keep_account_freezes WHERE account_fp=?)", a.fp).Scan(&suspect); err != nil {
				return false, err
			}
		}
		if suspect {
			for _, r := range slices.Concat(c.failing, c.failed) {
				if r.first.Valid {
					c.reset = append(c.reset, r)
				}
			}
			c.failing, c.failed, c.open = nil, nil, nil
			for id := range c.turns {
				c.turns[id] = c.before[id].uncounted(now)
			}
			c.stale = nil
		}
	}
	if c.outage && len(c.first)+len(c.second) > 0 {
		err := changed(s.db.ExecContext(ctx, `INSERT INTO keep_account_freezes(account_fp,frozen_at) VALUES(?,?) ON CONFLICT DO NOTHING`, a.fp, ms(now)))
		if err != nil && err != ErrStale {
			return false, err
		}
		if notice = err == nil; notice {
			s.tellList()
			if err := s.record(ctx, now, HistoryEvent{Event: EventAccountFrozen, Account: a.provider}); err != nil {
				return false, err
			}
		}
		c.second = nil
	} else if c.unresolved {
		// A low share cannot release a freeze until every hold resolves.
		if len(c.second) > 0 {
			var frozen bool
			if err := s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM keep_account_freezes WHERE account_fp=?)", a.fp).Scan(&frozen); err != nil {
				return false, err
			}
			if frozen {
				c.second = nil
			}
		}
	} else if complete && !c.outage {
		err := changed(s.db.ExecContext(ctx, `DELETE FROM keep_account_freezes WHERE account_fp=?`, a.fp))
		if err != nil && err != ErrStale {
			return false, err
		}
		if thawed = err == nil; thawed {
			c.first, c.second = nil, nil
			s.tellList()
			if err := s.record(ctx, now, HistoryEvent{Event: EventAccountReleased, Result: "seen-again", Account: a.provider}); err != nil {
				return false, err
			}
		}
	}
	write := func(group []readRoute, set string, args ...any) error {
		for batch := range store.Chunks(group, 300) {
			values := append(args, ms(now))
			for _, r := range batch {
				values = append(values, r.provider, r.hold, r.id, r.updated) // unchanged since it was read
			}
			values = append(values, a.fp)
			if _, err := s.db.ExecContext(ctx, readWriteSQL(store.DialectOf(s.pool), set, len(batch)), values...); err != nil {
				return err
			}
		}
		return nil
	}
	set := "status='present',misses=0,first_miss_at=NULL,seen_at=?" + eraseFailure(c.failures)
	args := []any{ms(now)}
	if complete {
		set += ",seen_generation=CASE WHEN provider_id=? THEN ? ELSE seen_generation END"
		args = append(args, a.provider, a.generation+1)
	}
	// A copy seen again, failed or lost changes what Ready reads; a sighting
	// of a present copy, a reset, a first miss or a first failure does not.
	var keys []string
	holds := map[int64]string{}
	for _, r := range c.seen {
		if r.status != RoutePresent {
			keys = append(keys, EvidenceHold(r.hold))
			holds[r.hold] = r.provider
		}
	}
	for _, r := range slices.Concat(c.second, c.failed) {
		keys = append(keys, EvidenceHold(r.hold))
		holds[r.hold] = r.provider
	}
	for _, r := range c.tied {
		holds[r.HoldID] = r.ProviderID
	}
	// Every hold is locked, and what its titles have is noted, before the
	// first write to a route (locks.go).
	lock := slices.Collect(maps.Keys(holds))
	for id := range c.judged {
		if _, ok := holds[id]; !ok {
			lock = append(lock, id)
		}
	}
	if err := s.lockHolds(ctx, lock...); err != nil {
		return false, err
	}
	if len(c.judged) > 0 {
		// Their bindings now stay as they are until the commit. The verdicts
		// stand only if that is how they were judged.
		if now, err := c.again(); err != nil {
			return false, err
		} else if !reflect.DeepEqual(now, c.judged) {
			return false, ErrStale
		}
	}
	if err := s.noteCopies(ctx, holds); err != nil {
		return false, err
	}
	if len(keys) > 0 {
		if err := s.evidence(ctx, s.db, keys...); err != nil {
			return false, err
		}
	}
	if err := s.lockRead(ctx, a.fp, c.tied); err != nil {
		return false, err
	}
	for _, r := range c.tied {
		// An item Keep added itself and does not track yet stays its own.
		err := s.db.QueryRowContext(ctx, `SELECT origin FROM keep_routes WHERE hold_id=? AND provider_id=? AND account_fp=? AND item_id=?`, r.HoldID, r.ProviderID, r.AccountFP, r.ItemID).Scan(&r.Origin)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		if err = s.PutRoute(ctx, r); err != nil {
			return false, err
		}
	}
	if thawed {
		if _, err := s.db.ExecContext(ctx, `UPDATE keep_routes SET misses=0,first_miss_at=NULL WHERE `+missingRoutes, a.fp); err != nil {
			return false, err
		}
		// Nor does a first failure from before the freeze count. One already
		// confirmed, also of a copy that is gone since, stays.
		if c.failures {
			if _, err := s.db.ExecContext(ctx, `UPDATE keep_routes SET first_failed_at=NULL,failed_open_at=NULL WHERE account_fp=? AND next_due>0 AND status='present' AND first_failed_at IS NOT NULL`, a.fp); err != nil {
				return false, err
			}
			if _, err := s.db.ExecContext(ctx, `UPDATE keep_copy_turns SET open_at=0 WHERE account_fp=? AND open_at>0`, a.fp); err != nil {
				return false, err
			}
			for id, t := range c.turns {
				c.turns[id] = copyTurn{asked: t.asked}
			}
		}
	}
	if err := write(c.seen, set, args...); err != nil {
		return false, err
	}
	if err := write(c.reset, "misses=0,first_miss_at=NULL"); err != nil {
		return false, err
	}
	if err := write(c.first, "misses=1,first_miss_at=?", ms(now)); err != nil {
		return false, err
	}
	// The item is listed, so either also ends a run of misses.
	if err := write(c.failing, "misses=0,first_miss_at=NULL,first_failed_at=?,failed_open_at=NULL", ms(now)); err != nil {
		return false, err
	}
	if err := write(c.failed, "misses=0,first_miss_at=NULL,status='failed'"); err != nil {
		return false, err
	}
	if err := write(c.second, markGone(c.failures), ms(now)); err != nil {
		return false, err
	}
	if err := s.markOpen(ctx, a.fp, slices.Compact(c.open), now); err != nil {
		return false, err
	}
	if !c.failures {
		return notice, nil
	}
	return notice, s.keepTurns(ctx, a.fp, c.turns, c.stale)
}
