package store

import (
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"
)

// Dropping an index or a table visits each of its pages while it holds the writer, and
// SQLite can't end that once it has begun. From a cold disk with 150 accesses a second an
// index of 190 MB held it for five minutes. To have read it before is not enough: reading it
// took as long, and the system had given up those pages again when the drop came to them.
//
// So nothing is dropped that isn't known to go in a moment. Its pages are read in the order
// in which they lie in the file, which takes a small part of the time that the order of the
// index does. Then all are gone through again, twice: before the writer is taken, and with
// it, right before the drop. A pass that comes from memory takes a few microseconds a page,
// which no disk does, and one that doesn't is broken off. What isn't in memory stays, and so
// does what is too large to go in a moment from there (dropPages).
const (
	// dropHold is how long a turn may hold the writer, with the pass before the drop, and
	// dropPageCost what dropping a page is reckoned at until this machine has done it.
	dropHold     = 800 * time.Millisecond
	dropPageCost = 15 * time.Microsecond
	// Before that nothing larger than dropFirstPages goes while something smaller can.
	dropFirstPages = 8000
	// A pass from memory takes no longer than dropPassBase and dropPassPage for each page.
	dropPassBase = 200 * time.Millisecond
	dropPassPage = 6 * time.Microsecond
	dropPasses   = 3
	// dropReadPages are read at once. In between the reading gives way to clients, for
	// dropGiveWay at most.
	dropReadPages = 512
	dropGiveWay   = 5 * time.Second
	// A turn is followed by a rest of so many times its length, and a longer one while
	// somebody is there or was within dropThere.
	dropPause      = 5
	dropPauseThere = 15
	dropThere      = 2 * time.Minute
	// dropAnyPages are read by the drop itself if they have to be.
	dropAnyPages = 32
)

// dropRests is how long something stays that couldn't be dropped, after each try. The last
// goes on: reading what never stays in memory is for nothing.
var dropRests = []time.Duration{10 * time.Minute, time.Hour, 24 * time.Hour, 7 * 24 * time.Hour}

type dropTry struct {
	tries int
	next  time.Time
}

// dropRegistry is what the drops of a database share.
type dropRegistry struct {
	mu       sync.Mutex
	tries    map[string]dropTry
	page     time.Duration          // what dropping a page has cost here
	pause    time.Time              // until then nothing more is dropped
	cold     func(name string) bool // says in tests that something isn't in memory
	mostRows int                    // as many as can be read before a turn, in tests
	large    map[string]bool        // whether a table on its way out is too large to go (leaves)
}

func (o droppedObject) name() string {
	if o.index != "" {
		return o.index
	}
	return o.table
}

// rests reports whether o has been tried and stays for now. After two tries it waits for
// somebody to be gone as well.
func (r *dropRegistry) rests(ctx context.Context, db *sql.DB, o droppedObject) bool {
	r.mu.Lock()
	try := r.tries[o.name()]
	r.mu.Unlock()
	return time.Now().Before(try.next) || try.tries >= 2 && somebodyThere(ctx, db)
}

// somebodyThere reports whether somebody watches or has asked for a page a moment ago.
func somebodyThere(ctx context.Context, db *sql.DB) bool {
	g := gateOfDB(ctx, db)
	if g == nil {
		return false
	}
	watching := g.watching.Load()
	return g.clients.Load().clientSince(dropThere) || watching != nil && (*watching)()
}

// rest keeps the drops of many indexes apart: each holds everybody up for a moment.
func (r *dropRegistry) rest(ctx context.Context) error {
	r.mu.Lock()
	wait := time.Until(r.pause)
	r.mu.Unlock()
	if wait <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (r *dropRegistry) held(ctx context.Context, db *sql.DB, took time.Duration) {
	times := time.Duration(dropPause)
	if somebodyThere(ctx, db) {
		times = dropPauseThere
	}
	r.mu.Lock()
	r.pause = time.Now().Add(times * took)
	r.mu.Unlock()
}

// unmeasured reports that no drop has said yet what a page costs here.
func (r *dropRegistry) unmeasured() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.page == 0
}

// stays notes that o couldn't be dropped.
func (r *dropRegistry) stays(o droppedObject, pages int, why string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.tries == nil {
		r.tries = map[string]dropTry{}
	}
	try := r.tries[o.name()]
	rest := dropRests[min(try.tries, len(dropRests)-1)]
	if try.tries++; try.tries == 1 {
		storeLog().Info("store: something that is no longer used stays for now", "name", o.name(), "bytes", int64(pages)*4096, "why", why)
	}
	try.next = time.Now().Add(rest)
	r.tries[o.name()] = try
}

// most is how many pages go in left: the pass before the drop has to end in it as well.
func (r *dropRegistry) most(left time.Duration) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	cost := r.page
	if cost == 0 {
		cost = dropPageCost
	}
	return int((left - dropPassBase) / (cost + dropPassPage))
}

func (r *dropRegistry) went(pages int, took time.Duration) {
	if pages < 1000 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.page = max(took/time.Duration(pages), dropPageCost/5, r.page/2)
}

// reads reports whether so many rows can be read before a turn. Only tests say no.
func (r *dropRegistry) reads(rows int) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.mostRows == 0 || rows <= r.mostRows
}

func (r *dropRegistry) tested() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cold != nil
}

func (r *dropRegistry) isCold(o droppedObject) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cold != nil && r.cold(o.name())
}

// objectTrees names the b-trees that dropping o frees.
func objectTrees(ctx context.Context, q queryer, o droppedObject) ([]string, error) {
	if o.index != "" {
		return []string{o.index}, nil
	}
	// The indexes that keep a table's PRIMARY KEY and UNIQUE go with it.
	keys, err := keyIndexes(ctx, q, o.table)
	if err != nil {
		return nil, err
	}
	var virtual bool
	if err := q.QueryRowContext(ctx, `SELECT rootpage=0 FROM main.sqlite_schema WHERE type='table' AND name=? COLLATE NOCASE`, o.table).Scan(&virtual); err != nil {
		return nil, err
	}
	if !virtual {
		return append(keys, o.table), nil
	}
	rows, err := q.QueryContext(ctx, `SELECT name FROM pragma_table_list WHERE schema='main' AND type='shadow' AND name LIKE replace(?,'_','\_')||'\_%' ESCAPE '\'`, o.table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		keys = append(keys, name)
	}
	return keys, rows.Err()
}

var errTreePage = errors.New("store: a page is not part of a b-tree")

// treePages lists the pages of a b-tree, without those that long values spill into. It reads
// only the ones inside, about one in a hundred.
func treePages(ctx context.Context, q queryer, name string) ([]int64, error) {
	var root int64
	if err := q.QueryRowContext(ctx, `SELECT rootpage FROM main.sqlite_schema WHERE name=? COLLATE NOCASE AND rootpage<>0`, name).Scan(&root); err != nil {
		return nil, err
	}
	pages, level := []int64{root}, []int64{root}
	for range 20 {
		// The tree is balanced: if the first of a level is a leaf, all are.
		below, err := childPages(ctx, q, level[0])
		if err != nil || below == nil {
			return pages, err
		}
		for _, n := range level[1:] {
			more, err := childPages(ctx, q, n)
			if err != nil {
				return nil, err
			}
			below = append(below, more...)
		}
		pages, level = append(pages, below...), below
	}
	return nil, errTreePage
}

func databasePage(ctx context.Context, q queryer, n int64) (page []byte, err error) {
	err = q.QueryRowContext(ctx, `SELECT data FROM sqlite_dbpage WHERE pgno=?`, n).Scan(&page)
	if err == nil && len(page) < 512 {
		err = errTreePage
	}
	return page, err
}

// childPages lists the pages below page n of a b-tree, none if it is a leaf.
func childPages(ctx context.Context, q queryer, n int64) ([]int64, error) {
	page, err := databasePage(ctx, q, n)
	if err != nil {
		return nil, err
	}
	switch page[0] {
	case 0x0a, 0x0d:
		return nil, nil
	case 0x02, 0x05:
	default:
		return nil, errTreePage
	}
	cells := int(binary.BigEndian.Uint16(page[3:]))
	if 12+2*cells > len(page) {
		return nil, errTreePage
	}
	out := make([]int64, 0, cells+1)
	for i := range cells {
		at := int(binary.BigEndian.Uint16(page[12+2*i:]))
		if at+4 > len(page) {
			return nil, errTreePage
		}
		out = append(out, int64(binary.BigEndian.Uint32(page[at:])))
	}
	return append(out, int64(binary.BigEndian.Uint32(page[8:]))), nil
}

// movedRoots lists the pages that dropping so many b-trees visits of others: in a file that
// gives its space back the b-tree with the last root moves to the place of the one that goes,
// and the map says of each page below that root where it hangs.
func movedRoots(ctx context.Context, q queryer, trees int) ([]int64, error) {
	head, err := databasePage(ctx, q, 1)
	if err != nil {
		return nil, err
	}
	last := int64(binary.BigEndian.Uint32(head[52:]))
	var out []int64
	for n := last; n > 2 && n >= last-int64(trees); n-- {
		below, err := childPages(ctx, q, n)
		if errors.Is(err, errTreePage) {
			continue // a page of the map
		}
		if err != nil {
			return nil, err
		}
		below = append(below, n)
		maps, err := mapPages(ctx, q, below)
		if err != nil {
			return nil, err
		}
		out = append(append(out, n), maps...)
	}
	return out, nil
}

// mapPages lists the pages in which SQLite keeps what each of pages is for. A file that gives
// its space back has them, one for some eight hundred pages, and freeing a page writes its
// own. Those of the pages that long values spill into are left out: in an index they are few.
// No reading of an index touches them: with the pages of an index all over a large file
// they were thousands of accesses that only the drop made.
func mapPages(ctx context.Context, q queryer, pages []int64) ([]int64, error) {
	head, err := databasePage(ctx, q, 1)
	if err != nil {
		return nil, err
	}
	if binary.BigEndian.Uint32(head[52:]) == 0 {
		return nil, nil // it doesn't give space back
	}
	size := int64(len(head))
	each := (size-int64(head[20]))/5 + 1
	pending := int64(1<<30)/size + 1 // never used
	seen := map[int64]bool{}
	var out []int64
	for _, n := range pages {
		at := (n-2)/each*each + 2
		if at == pending {
			at++
		}
		if n > 2 && !seen[at] {
			seen[at] = true
			out = append(out, at)
		}
	}
	return out, nil
}

// readPages reads pages in the order of the file.
func readPages(ctx context.Context, db *sql.DB, pages []int64) error {
	slices.Sort(pages)
	for part := range slices.Chunk(pages, dropReadPages) {
		if err := GiveWay(ctx, db, dropGiveWay); err != nil {
			return err
		}
		if err := readAll(ctx, db, part); err != nil {
			return err
		}
	}
	return nil
}

func readAll(ctx context.Context, q queryer, pages []int64) error {
	list, err := json.Marshal(pages)
	if err != nil {
		return err
	}
	var bytes sql.NullInt64
	return q.QueryRowContext(ctx, `SELECT SUM(length(p.data)) FROM json_each(?) j CROSS JOIN sqlite_dbpage p ON p.pgno=j.value`, string(list)).Scan(&bytes)
}

// inMemory goes through all pages that the drop visits, those of long values too, and reports
// whether they came from memory.
func (d readyDrop) inMemory(ctx context.Context, q queryer) (bool, error) {
	limit := dropPassBase + time.Duration(d.pages)*dropPassPage
	pass, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	began := time.Now()
	// Which one moves changes with every drop.
	moved, err := movedRoots(pass, q, len(d.trees))
	if err == nil {
		err = readAll(pass, q, append(moved, d.maps...))
	}
	if err != nil {
		if pass.Err() != nil {
			return false, ctx.Err()
		}
		return false, err
	}
	for _, tree := range d.trees {
		var n int64
		if err := q.QueryRowContext(pass, `SELECT COUNT(*) FROM dbstat WHERE name=?`, tree).Scan(&n); err != nil {
			if pass.Err() != nil {
				return false, ctx.Err()
			}
			return false, err
		}
	}
	return time.Since(began) <= limit, nil
}

// readyDrop is something that goes in a moment.
type readyDrop struct {
	droppedObject
	trees []string
	maps  []int64 // mapPages
	pages int     // all of them
	small bool    // so few that the drop may read them itself
}

// fetch reads what dropping o visits. ready is false if o has to stay for now, or if first
// says that something smaller goes first.
func (r *dropRegistry) fetch(ctx context.Context, db *sql.DB, o droppedObject, first bool) (drop readyDrop, ready bool, err error) {
	drop.droppedObject = o
	if drop.trees, err = objectTrees(ctx, db, o); err != nil {
		return drop, false, err
	}
	var pages []int64
	for _, tree := range drop.trees {
		of, err := treePages(ctx, db, tree)
		if errors.Is(err, sql.ErrNoRows) {
			continue // a table of a virtual one that has none
		}
		if err != nil {
			return drop, false, err
		}
		pages = append(pages, of...)
	}
	if drop.maps, err = mapPages(ctx, db, pages); err != nil {
		return drop, false, err
	}
	moved, err := movedRoots(ctx, db, len(drop.trees)+1)
	if err != nil {
		return drop, false, err
	}
	pages = append(append(pages, drop.maps...), moved...)
	if drop.pages = len(pages); first && drop.pages > dropFirstPages && r.unmeasured() {
		return drop, false, nil
	}
	if drop.pages > r.most(dropHold) {
		r.stays(o, drop.pages, "it is too large to go in a moment")
		return drop, false, nil
	}
	if drop.pages <= dropAnyPages {
		few := 0
		for _, tree := range drop.trees {
			var n int
			// Long values spill into pages that were not counted.
			if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT 1 FROM dbstat WHERE name=? LIMIT ?)`, tree, 2*dropAnyPages+1).Scan(&n); err != nil {
				return drop, false, err
			}
			few += n
		}
		if drop.small = few <= 2*dropAnyPages; drop.small {
			return drop, true, nil
		}
	}
	if err := readPages(ctx, db, pages); err != nil {
		return drop, false, err
	}
	for range dropPasses {
		if r.isCold(o) {
			break
		}
		// What long values spill into is read by the first pass, if it has the time.
		if ready, err = drop.inMemory(ctx, db); err != nil || ready {
			return drop, ready, err
		}
	}
	r.stays(o, drop.pages, "it doesn't stay in memory")
	return drop, false, nil
}

// snapshotUnderWay reports whether the copy from before the upgrade is still being written.
// It reads and writes the whole file, for half an hour with 30 GB: what is read beside it
// for a drop doesn't stay in memory, and both take longer.
func snapshotUnderWay(ctx context.Context, db *sql.DB) bool {
	select {
	case <-UpgradeSnapshotGone(ctx, db):
		return false
	default:
		return true
	}
}

// dropEmpty drops objects that have nothing left in them.
func dropEmpty(ctx context.Context, db *sql.DB, objects []droppedObject) (bool, error) {
	// Empty as they are, for each of their b-trees the last root moves.
	count := 0
	for _, o := range objects {
		trees, err := objectTrees(ctx, db, o)
		if err != nil {
			return false, err
		}
		count += len(trees)
	}
	moved, err := movedRoots(ctx, db, count+1)
	if err != nil {
		return false, err
	}
	if err := readPages(ctx, db, moved); err != nil {
		return false, err
	}
	return runOnlineStep(ctx, db, func(ctx context.Context, tx *sql.Tx) (bool, error) {
		gateOfDB(ctx, db).extendHeld(time.Now().Add(maintenanceHold))
		for _, o := range objects {
			trees, err := objectTrees(ctx, tx, o)
			if err != nil {
				return false, err
			}
			for _, tree := range trees {
				if pages, err := treePages(ctx, tx, tree); err != nil && !errors.Is(err, sql.ErrNoRows) {
					return false, err
				} else if len(pages) > dropAnyPages {
					return false, nil // somebody writes to it
				}
			}
			if _, err := tx.ExecContext(ctx, o.statement()); err != nil {
				return false, err
			}
		}
		return true, nil
	})
}

// gather reads the first of objects that can go, as many as fit in a turn. more says that it
// has ended before it had looked at all.
func (r *dropRegistry) gather(ctx context.Context, db *sql.DB, objects []droppedObject, alone, first bool) (ready []readyDrop, more bool, err error) {
	if alone { // as many as the turn has time for: each turn changes the schema
		for _, o := range objects {
			ready = append(ready, readyDrop{droppedObject: o})
		}
		return ready, false, nil
	}
	began, pages, looked := time.Now(), 0, false
	for _, o := range objects {
		if r.rests(ctx, db, o) {
			continue
		}
		// Not before one has been read or noted: the next turn would begin at the same.
		if looked && time.Since(began) > schemaReadAhead || len(ready) > 0 && pages >= r.most(dropHold) {
			return ready, true, nil
		}
		drop, ok, err := r.fetch(ctx, db, o, first)
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		if err != nil {
			// Whatever it is, the drop would have to read it.
			storeLog().Debug("store: could not read what is to be dropped", "name", o.name(), "err", err)
			r.stays(o, drop.pages, "it could not be read")
			looked = true
			continue
		}
		looked = looked || ok || r.rests(ctx, db, o)
		if ok {
			ready = append(ready, drop)
			pages += drop.pages
		}
	}
	return ready, false, nil
}

// dropTurn drops the first of objects in one turn, as many as fit in it, and reports how
// many. Those that have to stay for now it passes over; with 0 and not more none can go.
func dropTurn(ctx context.Context, db *sql.DB, objects []droppedObject) (dropped int, more bool, err error) {
	g := gateOfDB(ctx, db)
	r := &dropRegistry{}
	if g != nil {
		r = &g.drops
	}
	alone := ctx.Value(onlineAloneKey{}) != nil && !r.tested()
	if !alone && snapshotUnderWay(ctx, db) {
		return 0, false, errOnlinePutOff
	}
	if !alone {
		if err := r.rest(ctx); err != nil {
			return 0, false, err
		}
	}
	ready, more, err := r.gather(ctx, db, objects, alone, true)
	if err == nil && len(ready) == 0 && !more && !alone && r.unmeasured() {
		ready, more, err = r.gather(ctx, db, objects, alone, false)
	}
	if err != nil || len(ready) == 0 {
		return 0, more, err
	}
	var stay []readyDrop
	var began time.Time
	_, err = runOnlineStep(ctx, db, func(ctx context.Context, tx *sql.Tx) (bool, error) {
		dropped, stay = 0, nil
		began = time.Now()
		for i, o := range ready {
			if i > 0 && o.pages > r.most(dropHold-time.Since(began)) {
				break
			}
			// The writer may have been long in coming.
			if !alone && !o.small {
				if still, err := o.inMemory(ctx, tx); ctx.Err() != nil {
					return false, ctx.Err()
				} else if err != nil || !still || r.isCold(o.droppedObject) {
					stay = append(stay, o)
					break
				}
			}
			now := time.Now()
			// Should it take long all the same, those who save wait for it, and none fails.
			g.extendHeld(now.Add(maintenanceHold))
			if _, err := tx.ExecContext(ctx, o.statement()); err != nil {
				return false, err
			}
			r.went(o.pages, time.Since(now))
			dropped++
		}
		return true, nil
	})
	if err != nil {
		return 0, false, err
	}
	r.held(ctx, db, time.Since(began))
	for _, o := range stay {
		r.stays(o.droppedObject, o.pages, "it doesn't stay in memory")
	}
	return dropped, more, nil
}

// dropOrLeave drops an index of a table that stays in use. One that can't go in a moment is
// tried once more, and then it stays under its name, as the version before has it: it costs
// space, and nothing waits for it. left says so.
func dropOrLeave(ctx context.Context, db *sql.DB, name string) (left bool, err error) {
	var o droppedObject
	err = db.QueryRowContext(ctx, `SELECT tbl_name,name FROM main.sqlite_schema WHERE type='index' AND name=? COLLATE NOCASE`, name).Scan(&o.table, &o.index)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if n, _, err := dropTurn(ctx, db, []droppedObject{o}); err != nil || n != 0 {
		return false, err
	}
	if g := gateOfDB(ctx, db); g != nil && g.drops.triedTwice(o) {
		return true, nil
	}
	return false, errOnlinePutOff
}

func (r *dropRegistry) triedTwice(o droppedObject) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.tries[o.name()].tries >= 2
}

// leavePages is how many pages a table on its way out may have with all that goes with it,
// 50 MB. Emptying it holds the writer for a moment in each turn, but its pages lie all over
// the file, and what a turn has changed must be written: on a disk with 150 writes a second
// that filled half an hour for an index of 500 MB, and who saved waited for up to 52 seconds.
// A larger one stays as it is in this release. It costs its room, and nothing waits for it.
// Only one of each table does: a rebuild can be given up and begin again, and each time would
// leave gigabytes.
const leavePages = 50 << 20 / 4096

// leaves reports whether table is on its way out and too large to go beside a server. It says
// so once, and reads little more than a page in a hundred to know it.
func (g *writeGate) leaves(ctx context.Context, db *sql.DB, table string) (bool, error) {
	if g == nil || ctx.Value(onlineAloneKey{}) != nil {
		return false, nil // nobody waits
	}
	g.drops.mu.Lock()
	large, known := g.drops.large[table]
	g.drops.mu.Unlock()
	if known {
		return large, nil
	}
	objects, err := droppedObjects(ctx, db, table)
	if err != nil || len(objects) == 0 {
		return false, err
	}
	var trees []string
	for _, o := range objects {
		of, err := objectTrees(ctx, db, o)
		if err != nil {
			return false, err
		}
		trees = append(trees, of...)
	}
	left := leavePages
	for _, tree := range trees {
		n, err := countTree(ctx, db, tree, left)
		if errors.Is(err, errTreePage) {
			n, err = left+1, nil // who knows
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		left -= n
		if left < 0 {
			break
		}
	}
	if left >= 0 { // long values spill into pages that were not counted
		left = leavePages
		for _, tree := range trees {
			var n int
			if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT 1 FROM dbstat WHERE name=? LIMIT ?)`, tree, left+1).Scan(&n); err != nil {
				return false, err
			}
			if left -= n; left < 0 {
				break
			}
		}
	}
	large = left < 0
	g.drops.mu.Lock()
	for other, stays := range g.drops.large {
		large = large && !(stays && other != table && rebuiltTable(other) == rebuiltTable(table))
	}
	g.drops.mu.Unlock()
	if large {
		storeLog().Info("store: a table that is no longer used stays: it is too large to go beside people", "table", table, "megabytes_over", leavePages*4096>>20)
	}
	g.drops.mu.Lock()
	defer g.drops.mu.Unlock()
	if g.drops.large == nil {
		g.drops.large = map[string]bool{}
	}
	g.drops.large[table] = large
	return large, nil
}

// rebuiltTable is the table that one on its way out was, or was a copy of.
func rebuiltTable(name string) string {
	for {
		short := strings.TrimSuffix(strings.TrimSuffix(name, "_swap_retired"), "_swap")
		if short == name {
			return strings.TrimRight(strings.TrimRight(name, "0123456789"), "_")
		}
		name = short
	}
}

func (g *writeGate) forgetLeaves(table string) {
	if g == nil {
		return
	}
	g.drops.mu.Lock()
	defer g.drops.mu.Unlock()
	delete(g.drops.large, table)
}

// countTree counts the pages of a b-tree as treePages lists them, and stops above most.
func countTree(ctx context.Context, q queryer, name string, most int) (n int, err error) {
	var root int64
	if err := q.QueryRowContext(ctx, `SELECT rootpage FROM main.sqlite_schema WHERE name=? COLLATE NOCASE AND rootpage<>0`, name).Scan(&root); err != nil {
		return 0, err
	}
	n = 1
	level := []int64{root}
	for range 20 {
		var below []int64
		for i, page := range level {
			children, err := childPages(ctx, q, page)
			if err != nil {
				return 0, err
			}
			if i == 0 && children == nil {
				return n, nil // a leaf: all are
			}
			below = append(below, children...)
			if n += len(children); n > most {
				return n, nil
			}
		}
		level = below
	}
	return 0, errTreePage
}
