package keep

import (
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
		_, err = tx.ExecContext(ctx, `INSERT INTO keep_routes(hold_id,provider_id,account_fp,item_id,selection,origin,status,seen_at,updated_at,claim_id,next_due) VALUES(?,?,?,?,?,?,?,?,?,?,NULL)
ON CONFLICT(hold_id,provider_id,account_fp,item_id) DO UPDATE SET
 origin=CASE WHEN keep_routes.origin='matched' THEN keep_routes.origin ELSE excluded.origin END,
 selection=CASE WHEN excluded.selection='{}' THEN keep_routes.selection ELSE excluded.selection END,
 next_due=CASE WHEN excluded.status='present' THEN keep_routes.next_due END,
 status=excluded.status,misses=0,first_miss_at=NULL,seen_at=excluded.seen_at,updated_at=excluded.updated_at`, r.HoldID, r.ProviderID, r.AccountFP, r.ItemID, string(selection), r.Origin, r.Status, ms(r.SeenAt), ms(now), claimID)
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
	Items     map[string]ListedCopy
	Uncertain map[string]bool // hashes with a queued or undecidable copy
	CanMiss   bool            // the walk itself proves absence
	// CheckMissing verifies a missing item on a presence-only account.
	// Only RouteGone proves absence. An empty answer is inconclusive.
	CheckMissing func(id, hash string) RouteStatus
	// CopyFacts asks a finished item of a kept hash, once a recorded one is
	// missing, for the files bound to it, in their order. Nil: it could not
	// be read whole, or a removal of it has begun.
	CopyFacts     func(id, hash string, bound []BoundFile) []CopyFact
	StillComplete func() bool // exact requests can reveal a partial HTTP reading
	Current       func() bool

	copies map[string][]CopyFact // what CopyFacts answered; nil before it ran
	// asked is the files bound to each hold before its copies were read.
	asked map[int64][]boundFile
}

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
	Status RouteStatus // empty for an identified but unusable item
}

func trackedRoutesSQL(d store.Dialect) string {
	// Match Selection.Covers against the paths verified at binding.
	selected := `json_extract(r.selection,'$.all') OR b.file_path IN (SELECT value FROM json_each(r.selection,'$.paths'))`
	if d == store.Postgres {
		selected = `CAST(r.selection AS jsonb)->>'all'='true' OR jsonb_exists(CAST(r.selection AS jsonb)->'paths',b.file_path)`
	}
	return `SELECT r.provider_id,r.hold_id,r.item_id,h.content_key,r.status,r.updated_at,r.first_miss_at,r.gone_at,
 CASE WHEN ?=1 THEN NOT EXISTS(SELECT 1 FROM keep_bindings b WHERE b.hold_id=r.hold_id
 AND (b.file_path='' OR b.file_size<=0 OR NOT COALESCE((` + selected + `),FALSE))) ELSE FALSE END
 FROM keep_routes r JOIN keep_holds h ON h.id=r.hold_id
 WHERE r.account_fp=? AND r.next_due>0 AND r.item_id<>'' AND r.status IN ('present','gone')
 ORDER BY r.provider_id,r.hold_id,r.item_id`
}

type readRoute struct {
	provider, id, hash string
	hold, updated      int64
	status             RouteStatus
	first, gone        sql.NullInt64
	covers             bool
}

type readChanges struct {
	seen, reset, first, second []readRoute
	unchecked                  []readRoute
	unread                     []readRoute // copies to read: only id, hash and hold
	tied                       []Route     // copies to record
	outage, unresolved         bool

	// The holds whose copies were read, as they were judged, and as they
	// are once locked.
	judged map[int64]holdCopies
	again  func() (map[int64]holdCopies, error)
}

// doubt is a hold with a recorded copy missing from a reading that can miss,
// and no other listed copy that has every title's file on its own: only then
// do the files of the listed copies matter.
type doubt struct {
	hold     int64
	hash     string
	gone     bool     // a missing copy is proven gone
	finished []string // the listed finished items of the hash
	other    bool     // it lists one that is not finished as well
}

func (a ReadStart) doubts(routes []readRoute, l Listing, exact map[string]string) []*doubt {
	if !l.CanMiss {
		return nil
	}
	whole, by := map[int64]bool{}, map[int64]*doubt{}
	for _, r := range routes {
		whole[r.hold] = whole[r.hold] || r.covers && r.listed(l)
	}
	hashes := map[string][]*doubt{}
	var out []*doubt
	for _, r := range routes {
		if _, found := l.Items[r.id]; found || whole[r.hold] || r.updated >= ms(a.at) {
			continue
		}
		d := by[r.hold]
		if d == nil {
			d = &doubt{hold: r.hold, hash: r.hash}
			by[r.hold], out, hashes[r.hash] = d, append(out, d), append(hashes[r.hash], d)
		}
		d.gone = d.gone || r.status == RouteGone || r.proven(exact)
	}
	for _, id := range slices.Sorted(maps.Keys(l.Items)) {
		for _, d := range hashes[l.Items[id].Hash] {
			if l.Items[id].Status == RoutePresent {
				d.finished = append(d.finished, id)
			} else {
				d.other = true
			}
		}
	}
	return out
}

// proven reports that nothing more is asked about a missing item: the
// listing proves absence, or the exact lookup did.
func (r readRoute) proven(exact map[string]string) bool {
	return exact == nil || r.hash != "" && exact[r.id] == r.hash
}

// verdict is what the listed copies of a hold in doubt say together.
type verdict uint8

const (
	copyLost   verdict = iota // a title has its file on none of them
	copyHeld                  // each title has its file on one of them
	copyOpen                  // a later reading can settle it
	copyUnsaid                // no reading will: they are read whole and leave it open
)

// judge takes the copies of a hold together, title by title. A copy that has
// the exact file proves its title, whatever the others say. A title is lost
// only when each copy says it lacks the file. A miss counts for the whole
// recorded copy, so one title in question holds it back. Copies to read go to
// c.unread, proven ones to c.tied.
func (a ReadStart) judge(c *readChanges, d *doubt, h holdCopies, l Listing, now time.Time) verdict {
	has, unsaid := make([]bool, len(h.files)), make([]bool, len(h.files))
	wanted, open := false, false
	for i, f := range h.files {
		if !f.named() {
			continue
		}
		for _, id := range d.finished {
			has[i] = has[i] || slices.ContainsFunc(h.recorded[id], func(r Route) bool { return r.Selection.Covers(f.Path) })
		}
		wanted = wanted || !has[i]
	}
	for _, id := range d.finished {
		if !wanted || l.CopyFacts == nil {
			continue
		}
		// A recorded copy is asked as well: its selection cannot tell a file
		// it lacks from one that its answer left open.
		recorded := h.recorded[id]
		if h.adding && len(recorded) == 0 {
			open = true // it may be that add's: its settlement records it
			continue
		}
		if l.copies == nil {
			c.unread = append(c.unread, readRoute{id: id, hash: d.hash, hold: d.hold})
			continue
		}
		facts := l.copies[id]
		if facts == nil || !slices.Equal(h.files, l.asked[d.hold]) {
			// Not read, or the bindings are not the ones it was read under.
			// A removal cannot begin while the torrent is bound, so the check
			// made with the read stands as long as these are unchanged.
			// Asking again here would need the claims database inside this
			// write, which can block.
			open = true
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
				unsaid[i] = true
			}
		}
		c.tied = append(c.tied, a.ties(d.hold, id, recorded, paths, now)...)
	}
	lost, quiet := false, false
	for i := range h.files {
		lost, quiet = lost || !has[i], quiet || !has[i] && unsaid[i]
	}
	switch {
	case len(h.files) > 0 && !lost:
		return copyHeld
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

// listed reports that the reading shows the recorded copy finished.
func (r readRoute) listed(l Listing) bool {
	item := l.Items[r.id]
	return item.Hash == r.hash && item.Status == RoutePresent
}

// Count each hold once across all aliases. Missing holds include first
// negatives now and losses in the preceding day. Older losses fall out
// of both sets until the copy is seen again.
func (a ReadStart) changes(routes []readRoute, l Listing, now time.Time, exact map[string]string, doubts []*doubt, holds map[int64]holdCopies) readChanges {
	var c readChanges
	held, missing := map[int64]bool{}, map[int64]bool{}
	covered, listed := map[int64]bool{}, map[string]bool{}
	for _, item := range l.Items {
		listed[item.Hash] = true
	}
	for _, r := range routes {
		if r.listed(l) {
			covered[r.hold] = covered[r.hold] || r.covers
		}
	}
	unproven, verdicts := map[int64]bool{}, map[int64]verdict{}
	for _, d := range doubts {
		_, known := covered[d.hold]
		unproven[d.hold] = !known && (d.other || l.CopyFacts == nil && len(d.finished) > 0)
		if h, ok := holds[d.hold]; ok {
			verdicts[d.hold] = a.judge(&c, d, h, l, now)
			if known || verdicts[d.hold] == copyHeld {
				covered[d.hold] = verdicts[d.hold] == copyHeld
			}
		}
	}
	for _, r := range routes {
		item, found := l.Items[r.id]
		_, known := covered[r.hold]
		recent := r.gone.Valid && r.gone.Int64 >= ms(now.Add(-24*time.Hour))
		if r.status == RoutePresent || recent || known {
			held[r.hold] = true
		}
		if recent {
			missing[r.hold] = true
		}
		if r.updated >= ms(a.at) {
			continue
		}
		// Only a finished sighting or a proven absence resolves a copy.
		// An unresolved hold can contribute to an outage but never a loss.
		switch {
		case found && item.Hash == r.hash && item.Status == RoutePresent:
			c.seen = append(c.seen, r)
			continue
		case r.status == RouteGone:
			continue
		case found || l.Uncertain[r.hash] || unproven[r.hold] || !l.CanMiss && listed[r.hash] && !known:
			if r.first.Valid {
				c.reset = append(c.reset, r)
			}
		case !r.proven(exact):
			c.unchecked = append(c.unchecked, r)
		case verdicts[r.hold] == copyOpen:
			// The first miss stands and none is added: a later reading decides.
		case verdicts[r.hold] == copyUnsaid:
			// Nor here, and no later reading decides. A finished copy is
			// listed, so the hold neither weighs in an outage nor keeps a
			// freeze open.
			continue
		case l.CanMiss:
			missing[r.hold] = true
			if !r.first.Valid {
				c.first = append(c.first, r)
			} else if r.first.Int64 <= ms(a.at.Add(-accountInterval)) {
				c.second = append(c.second, r)
			}
			continue
		}
		if l.CanMiss && !covered[r.hold] {
			missing[r.hold] = true
			c.unresolved = true
		}
	}
	// A known copy of the same pack can select a different episode.
	for hold, covers := range covered {
		if covers {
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
	rows, err := s.db.QueryContext(ctx, trackedRoutesSQL(store.DialectOf(s.pool)), store.BoolInt(l.CanMiss), a.fp)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var routes []readRoute
	for rows.Next() {
		var r readRoute
		if err = rows.Scan(&r.provider, &r.hold, &r.id, &r.hash, &r.status, &r.updated, &r.first, &r.gone, &r.covers); err != nil {
			return nil, err
		}
		// Above the inventory bound retain only further exact
		// sightings. These are bounded by the listing itself, one
		// route per (provider, account, hash, item).
		if len(routes) >= 16000 {
			l.CanMiss, l.CheckMissing, l.CopyFacts = false, nil, nil
			item := l.Items[r.id]
			if r.provider != a.provider || item.Hash != r.hash || item.Status != RoutePresent {
				continue
			}
		}
		routes = append(routes, r)
	}
	return routes, rows.Err()
}

// boundFiles is the files bound to a hold, in key order.
func (s *Store) boundFiles(ctx context.Context, hold int64) ([]boundFile, error) {
	var out []boundFile
	err := s.each(ctx, `SELECT keep_id,title_key,revision,file_path,file_size FROM keep_bindings WHERE hold_id=? ORDER BY keep_id,title_key`, func(rows *sql.Rows) error {
		var f boundFile
		err := rows.Scan(&f.keep, &f.title, &f.revision, &f.Path, &f.Size)
		out = append(out, f)
		return err
	}, hold)
	return out, err
}

// holdCopies reads what changes needs of the holds in doubt whose missing
// copy is proven gone and that have a finished one listed.
func (s *Store) holdCopies(ctx context.Context, a ReadStart, routes []readRoute, doubts []*doubt) (map[int64]holdCopies, error) {
	out := map[int64]holdCopies{}
	for _, d := range doubts {
		if d.gone && len(d.finished) > 0 {
			out[d.hold] = holdCopies{recorded: map[string][]Route{}}
		}
	}
	type key struct {
		provider, id string
	}
	tracked := map[int64]map[key]bool{}
	for _, r := range routes {
		if _, ok := out[r.hold]; ok {
			if tracked[r.hold] == nil {
				tracked[r.hold] = map[key]bool{}
			}
			tracked[r.hold][key{r.provider, r.id}] = true
		}
	}
	for id, h := range out {
		var err error
		if h.files, err = s.boundFiles(ctx, id); err != nil {
			return nil, err
		}
		recorded, err := s.AllRoutes(ctx, id)
		if err != nil {
			return nil, err
		}
		for _, r := range recorded {
			if r.AccountFP == a.fp && tracked[id][key{r.ProviderID, r.ItemID}] {
				h.recorded[r.ItemID] = append(h.recorded[r.ItemID], r)
			}
		}
		if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM keep_dispatches d JOIN keep_holds h ON h.content_key=d.content_key WHERE h.id=? AND d.account_fp=?)`, id, a.fp).Scan(&h.adding); err != nil {
			return nil, err
		}
		out[id] = h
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

// budgetedHolds is budgeted for copies: all of a hold's or none, since only
// together do they say that a title is lost. Each hold comes first in turn.
// One with more copies than a budget is not read.
func budgetedHolds(unread []readRoute, generation int64) []readRoute {
	var holds [][]readRoute
	for _, r := range unread {
		if n := len(holds); n > 0 && holds[n-1][0].hold == r.hold {
			holds[n-1] = append(holds[n-1], r)
		} else {
			holds = append(holds, []readRoute{r})
		}
	}
	var out []readRoute
	for i := range holds {
		h := holds[(int(generation%int64(len(holds)))+i)%len(holds)]
		if len(out)+len(h) <= maxMissingChecks {
			out = append(out, h...)
		}
	}
	return out
}

// readCopies asks listed copies for the files bound to their hold, one
// budget per reading. The bound hold and its recorded route are the durable
// reference Keep commits before it reads the removals: they protect the hash,
// so every item of it, from a removal that begins later, and CopyFacts
// refuses one that has begun. The bindings read here must still be the hold's
// when the copy is recorded (judge): the reference has then stood all along,
// because a binding made or changed since has another keep or revision.
func (s *Store) readCopies(ctx context.Context, l *Listing, generation int64, unread []readRoute) error {
	l.copies, l.asked = map[string][]CopyFact{}, map[int64][]boundFile{}
	for _, r := range budgetedHolds(unread, generation) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !l.Current() {
			return ErrStale
		}
		files, done := l.asked[r.hold]
		if !done {
			var err error
			if files, err = s.boundFiles(ctx, r.hold); err != nil {
				return err
			}
			l.asked[r.hold] = files
		}
		if len(files) == 0 {
			continue // nothing is bound to it any more
		}
		bound := make([]BoundFile, len(files))
		for i, f := range files {
			bound[i] = f.BoundFile
		}
		if facts := l.CopyFacts(r.id, r.hash, bound); len(facts) == len(files) {
			l.copies[r.id] = facts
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
		hash := hashes[id]
		if hash == "" {
			continue
		}
		switch status := l.CheckMissing(id, hash); status {
		case RouteGone:
			gone[id] = hash
		case RoutePresent, RoutePending:
			if l.Items == nil {
				l.Items = map[string]ListedCopy{}
			}
			if status == RoutePending {
				status = ""
			}
			l.Items[id] = ListedCopy{Hash: hash, Status: status}
		}
	}
	return nil
}

// RecordSightings applies positive listings from other work. They can
// never supply a negative, regardless of walk coverage.
func (s *Store) RecordSightings(ctx context.Context, provider, fp string, at time.Time, l Listing) error {
	l.CanMiss, l.CheckMissing, l.CopyFacts = false, nil, nil
	return s.CompleteRead(ctx, ReadStart{provider: provider, fp: fp, at: at}, l)
}

// CompleteRead applies only to routes that predate the read. A sighting
// resets the first miss. Only complete walks may change the account freeze.
func (s *Store) CompleteRead(ctx context.Context, a ReadStart, l Listing) error {
	if a.at.IsZero() || l.Current == nil || !l.Current() {
		return ErrStale
	}
	for id, item := range l.Items {
		if id == "" || item.Hash == "" || item.Status != "" && item.Status != RoutePresent {
			return fmt.Errorf("keep: invalid sighting")
		}
	}
	var exact map[string]string
	if !l.CanMiss && l.CheckMissing != nil {
		exact = map[string]string{}
		l.CanMiss = true
	}
	var notice bool
	var unread, plan []readRoute
	apply := func(st *Store) (int64, error) {
		now, err := st.DatabaseTime(ctx)
		if err != nil {
			return 0, err
		}
		routes, err := st.readRoutes(ctx, a, &l)
		if err != nil {
			return 0, err
		}
		doubts := a.doubts(routes, l, exact)
		holds, err := st.holdCopies(ctx, a, routes, doubts)
		if err != nil {
			return 0, err
		}
		c := a.changes(routes, l, now, exact, doubts, holds)
		// A healthy reading finishes in this transaction. Only a walk
		// that needs provider I/O must recheck the routes in a new one.
		// The missing items come first: only for one that is gone are
		// the files of other copies read.
		if l.CheckMissing != nil && len(c.unchecked) > 0 {
			plan = c.unchecked
			return 0, nil
		}
		if len(c.unread) > 0 {
			unread = c.unread
			return 0, nil
		}
		if l.copies != nil {
			c.judged = holds
			c.again = func() (map[int64]holdCopies, error) { return st.holdCopies(ctx, a, routes, doubts) }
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
		if l.StillComplete != nil && !l.StillComplete() {
			l.CanMiss = false
		}
		_, err = s.fenced(ctx, apply)
	}
	if err == nil && len(unread) != 0 {
		if err = s.readCopies(ctx, &l, a.generation, unread); err != nil {
			return err
		}
		_, err = s.fenced(ctx, apply)
	}
	if err == nil && notice {
		slog.Warn("keep: account losses frozen", "provider", a.provider)
	}
	return err
}

const (
	missingRoutes = "account_fp=? AND next_due>0 AND status='present' AND first_miss_at IS NOT NULL"
	markGone      = "misses=2,status='gone',gone_at=?"
)

// readWriteSQL sets what a reading says of n routes, named by provider, hold
// and item. Each database gets the form that finds them quickly while its
// statistics are behind, as after many titles were just kept: in the other
// one it compares every copy of the account with every name.
func readWriteSQL(d store.Dialect, set string, n int) string {
	names := `(VALUES ` + strings.TrimSuffix(strings.Repeat("(?,CAST(? AS BIGINT),?),", n), ",") + `)`
	where := ` WHERE (provider_id,hold_id,item_id) IN ` + names
	if d == store.Postgres {
		where = ` FROM ` + names + ` v WHERE provider_id=v.column1 AND hold_id=v.column2 AND item_id=v.column3`
	}
	return `UPDATE keep_routes SET ` + set + `,updated_at=?` + where + ` AND account_fp=? AND next_due>0 AND updated_at<?`
}

func (s *Store) applyRead(ctx context.Context, a ReadStart, c readChanges, now time.Time, complete bool) (bool, error) {
	// An outage blocks every second miss. Record it once, on the first
	// reading that misses a copy in it: the provider can come back in
	// parts, and what it then still leaves out may be too little to look
	// like an outage. Recovery discards the whole account's negative run,
	// including misses on this reading.
	var notice, thawed bool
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
				values = append(values, r.provider, r.hold, r.id)
			}
			values = append(values, a.fp, ms(a.at))
			if _, err := s.db.ExecContext(ctx, readWriteSQL(store.DialectOf(s.pool), set, len(batch)), values...); err != nil {
				return err
			}
		}
		return nil
	}
	set := "status='present',misses=0,first_miss_at=NULL,seen_at=?"
	args := []any{ms(now)}
	if complete {
		set += ",seen_generation=CASE WHEN provider_id=? THEN ? ELSE seen_generation END"
		args = append(args, a.provider, a.generation+1)
	}
	// A copy seen again or lost changes what Ready reads; a sighting of a
	// present copy, a reset or a first miss does not.
	var keys []string
	holds := map[int64]string{}
	for _, r := range c.seen {
		if r.status != RoutePresent {
			keys = append(keys, EvidenceHold(r.hold))
			holds[r.hold] = r.provider
		}
	}
	for _, r := range c.second {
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
	return notice, write(c.second, markGone, ms(now))
}
