package catalog

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

// Only positive TMDB classifications are stored. Older servers ignore the
// extra catalog_meta keys and continue to use catalog_titles.adult. Keeping
// the effective value there also keeps browse, ranks and counts in step.
type tmdbMark struct {
	raw    string
	hidden bool
}

func (c *Catalog) mark(key core.RatingKey) tmdbMark {
	v, _ := c.marks.Load(key)
	m, _ := v.(tmdbMark)
	return m
}

// Hidden is decided by classify and written by storeMarks, and nowhere else:
// a row being written only carries what is known (applyMark). No writer of rows
// waits for a flush or reload of the marks: one that ran beside it has the
// marked rows settled once more (writingRows).

// A mark waits in memory until a batch that stores the title, or the queue
// behind the answer, writes it.
type unwrittenMark struct {
	seq   uint64 // of this entry: a commit removes the one it wrote, no newer one
	stale bool   // a stored row showed the title otherwise than the mark says
	told  bool   // TMDB said something new, so the other servers are told
	// knewAdult is that this server knew the title as adult when TMDB said
	// otherwise. Only such a correction undoes a stored adult mark.
	knewAdult bool
}

// wait records that key is to be settled. unwrittenMu is held.
func (c *Catalog) wait(key core.RatingKey, stale, told bool) {
	if c.unwritten == nil {
		c.unwritten = map[core.RatingKey]unwrittenMark{}
	}
	old := c.unwritten[key]
	c.markSeq++
	c.unwritten[key] = unwrittenMark{seq: c.markSeq, stale: stale || old.stale, told: told || old.told, knewAdult: old.knewAdult}
}

// inquiry counts the answers TMDB has given for a key while any of them is
// being read.
type inquiry struct {
	n    uint64
	open int
}

// asked notes an answer for key and answers its number; done when it is read.
func (c *Catalog) asked(key core.RatingKey) (n uint64, done func()) {
	c.unwrittenMu.Lock()
	defer c.unwrittenMu.Unlock()
	if c.asking == nil {
		c.asking = map[core.RatingKey]inquiry{}
	}
	q := c.asking[key]
	q.n++
	q.open++
	c.asking[key] = q
	return q.n, func() {
		c.unwrittenMu.Lock()
		defer c.unwrittenMu.Unlock()
		q := c.asking[key]
		if q.open--; q.open == 0 {
			delete(c.asking, key)
			return
		}
		c.asking[key] = q
	}
}

// settling is held by a flush or a reload, and writers can tell that one ran.
func (c *Catalog) settling() (done func()) {
	c.markMu.Lock()
	c.settlesBegun.Add(1)
	return func() {
		c.settlesEnded.Add(1)
		c.markMu.Unlock()
	}
}

// writingRows is called before a transaction that writes title rows, and what
// it answers after it, with their keys: a flush or reload that ran meanwhile
// may have been written over, so the marked ones are settled again.
func (c *Catalog) writingRows() func(keys ...core.RatingKey) {
	ended := c.settlesEnded.Load()
	return func(keys ...core.RatingKey) {
		if c.settlesBegun.Load() == ended {
			return
		}
		found := false
		c.unwrittenMu.Lock()
		for _, key := range keys {
			if _, known := c.marks.Load(key); known {
				c.wait(key, true, false)
				found = true
			}
		}
		c.unwrittenMu.Unlock()
		if found {
			c.queueMarks()
		}
	}
}

type keepingKey struct{}

// Keeping is the context of somebody bringing in a title they keep: matching a
// file of their own, a Radarr or Sonarr import, or adding it by hand. The
// switch hides no title from them; porn stays refused.
func Keeping(ctx context.Context) context.Context {
	return context.WithValue(ctx, keepingKey{}, true)
}

// hiddenFrom is hiddenTitle for the caller of ctx.
func (c *Catalog) hiddenFrom(ctx context.Context, t *core.Title) bool {
	if !c.hiddenTitle(t) {
		return false
	}
	return t == nil || ctx.Value(keepingKey{}) == nil || c.mark(markKey(t)).raw != "softcore"
}

// Refused is whether the title is left out for the caller of ctx.
func (c *Catalog) Refused(ctx context.Context, t *core.Title) bool { return c.hiddenFrom(ctx, t) }

func markKey(t *core.Title) core.RatingKey {
	if t.ShowKey != 0 {
		return t.ShowKey
	}
	return t.Key
}

// Cached cards can outlive a switch change.
func (c *Catalog) hiddenTitle(t *core.Title) bool {
	return t == nil || t.Adult || c.mark(markKey(t)).hidden
}

func (c *Catalog) IncludeErotic() bool { return c.config().IncludeAdult }

// keptSQL is whether somebody keeps the title of catalog_titles AS t: kept in
// Keep, added by hand, or held as a file of their own or a Radarr or Sonarr
// download. Such a title stays visible with the switch off, under the usual age
// limits.
func (c *Catalog) keptSQL() string {
	return "(t.manual_type<>'' OR t.attached_source<>0 OR EXISTS " + c.arrDownloadMatchSQL("") + " OR " + localLibraryMatchSQL("") +
		" OR t.manual_library>0" + // added by hand to a library, also after Fix match
		" OR EXISTS (SELECT 1 FROM libraries_catalogue_members m WHERE m.key=t.key AND m.source_id LIKE 'manual:%')" +
		" OR EXISTS (SELECT 1 FROM catalog_manual_sources s JOIN catalog_titles a ON a.key=s.key WHERE a.show_key=t.key)" +
		" OR " + keep.TitleKeptSQL("t") + ")"
}

func (c *Catalog) classify(raw string, owned bool) tmdbMark {
	return tmdbMark{raw, raw == "adult" || raw == "softcore" && !owned && !c.IncludeErotic()}
}

// TMDBHidden records what TMDB says of a title and answers whether it is
// hidden. It reads, and never writes: the answer does not wait for a writer.
// A missing field in an older cached response keeps a known classification.
func (c *Catalog) TMDBHidden(ctx context.Context, key core.RatingKey, adult bool, soft *bool) bool {
	raw := ""
	switch {
	case adult:
		raw = "adult"
	case soft == nil:
		return c.mark(key).hidden
	case *soft:
		raw = "softcore"
	}
	// An answer belongs to the moment it was asked: one that TMDB has answered
	// again since, the same or not, is dropped. A slow softcore answer or an old
	// correction so never undoes a later adult one.
	mine, done := c.asked(key)
	defer done()
	old := c.mark(key)
	if old.raw == raw {
		return old.hidden
	}
	var shown sql.NullBool // the stored row's, where there is one
	if err := c.db.QueryRowContext(ctx, `SELECT adult FROM catalog_titles WHERE key=?`, key).Scan(&shown); err != nil && !errors.Is(err, sql.ErrNoRows) {
		c.log.Debug("catalog: read TMDB classification", "err", err)
	}
	m := c.classify(raw, c.isOwnerIncluded(key))
	if m.hidden && raw == "softcore" && shown.Valid {
		var kept bool
		if err := c.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM catalog_titles t WHERE t.key=? AND `+c.keptSQL()+`)`, key).Scan(&kept); err != nil {
			c.log.Debug("catalog: read who keeps a title", "err", err)
		}
		m = c.classify(raw, kept)
	}
	c.unwrittenMu.Lock()
	if c.asking[key].n != mine {
		c.unwrittenMu.Unlock()
		return c.mark(key).hidden
	}
	differs := shown.Valid && shown.Bool != m.hidden
	c.wait(key, differs, true)
	if old.raw == "adult" {
		w := c.unwritten[key]
		w.knewAdult = true
		c.unwritten[key] = w
	}
	// A cleared mark stays, as raw "": a row queued before the correction
	// must not bring the old answer back.
	c.marks.Store(key, m)
	c.unwrittenMu.Unlock()
	c.queueMarks()
	// Browse reads stored rows: where a viewer's request changes one, it is
	// written now, behind the answer. A walk's batch writes its own.
	if differs && !tmdb.IsBackground(ctx) {
		c.settleMarksNow()
	}
	return m.hidden
}

// tmdbRefused is whether a search answer leaves the title out for the caller of
// ctx: for somebody bringing in a title they keep, porn only.
func (c *Catalog) tmdbRefused(ctx context.Context, key core.RatingKey, adult bool, soft *bool) bool {
	hidden := c.TMDBHidden(ctx, key, adult, soft)
	if ctx.Value(keepingKey{}) != nil {
		return c.mark(key).raw == "adult" || adult
	}
	return hidden
}

// marksDelay lets the batch that stores a title write its mark with it.
const marksDelay = 5 * time.Second

func (c *Catalog) queueMarks() {
	c.unwrittenMu.Lock()
	if c.markWrites == nil {
		c.markWrites = store.NewOutbox(store.OutboxOptions[struct{}, struct{}]{
			SQLiteDB: c.db, Name: "erotic film marks", Logger: c.log,
			FlushInterval: marksDelay, Timeout: 30 * time.Second,
			Apply: func(ctx context.Context, _, _ struct{}) error { return c.flushMarks(ctx) },
		})
	}
	queue := c.markWrites
	c.unwrittenMu.Unlock()
	queue.Enqueue(struct{}{}, struct{}{})
}

func (c *Catalog) settleMarksNow() {
	if !c.beginBackground() {
		return
	}
	if !c.settlingMarks.CompareAndSwap(false, true) {
		c.background.Done() // one is about to run and takes these with it
		return
	}
	go func() {
		defer c.background.Done()
		c.settlingMarks.Store(false)
		ctx, cancel := c.shutdownContext(context.Background())
		defer cancel()
		ctx, stop := context.WithTimeout(ctx, 30*time.Second)
		defer stop()
		if err := c.flushMarks(ctx); err != nil {
			c.log.Debug("catalog: write TMDB classification", "err", err) // the queue tries again
		}
	}()
}

// keptEvery is the least time between two looks at the marks while changes keep
// coming, as during an import; keptTimeout bounds one look.
const (
	keptEvery   = 10 * time.Second
	keptTimeout = time.Minute
)

// KeptChanged is told that who keeps what may have changed: Keep's list, a
// library, a file match, a folder, an import. Behind the caller every mark is
// looked at again, so that what is kept now is shown and what is not is hidden.
// A change sooner than keptEvery after a look waits for the next one.
func (c *Catalog) KeptChanged() {
	soft := false
	c.marks.Range(func(_, v any) bool {
		soft = v.(tmdbMark).raw == "softcore"
		return !soft
	})
	if !soft || c.IncludeErotic() {
		return
	}
	c.keptMu.Lock()
	due, wait := c.keptDue, time.Until(c.keptLooked.Add(keptEvery))
	c.keptDue = true
	c.keptMu.Unlock()
	switch {
	case due: // the look to come reads this change too
	case wait > 0:
		time.AfterFunc(wait, c.lookAtKept)
	default:
		c.lookAtKept()
	}
}

func (c *Catalog) lookAtKept() {
	if !c.beginBackground() {
		return
	}
	c.keptMu.Lock()
	c.keptDue, c.keptLooked = false, time.Now()
	c.keptMu.Unlock()
	go func() {
		defer c.background.Done()
		ctx, cancel := c.shutdownContext(context.Background())
		defer cancel()
		ctx, stop := context.WithTimeout(ctx, keptTimeout)
		defer stop()
		if err := c.reloadMarks(ctx); err != nil {
			c.log.Warn("catalog: update TMDB visibility", "err", err)
		}
	}()
}

func (c *Catalog) flushMarks(ctx context.Context) error {
	defer c.settling()()
	return c.flushMarksLocked(ctx)
}

func (c *Catalog) flushMarksLocked(ctx context.Context) error {
	for {
		c.unwrittenMu.Lock()
		keys := make([]core.RatingKey, 0, min(len(c.unwritten), syncWriteBatch))
		for key := range c.unwritten {
			if keys = append(keys, key); len(keys) == syncWriteBatch {
				break
			}
		}
		c.unwrittenMu.Unlock()
		if len(keys) == 0 {
			return nil
		}
		var committed func()
		if err := c.runWriteChunk(ctx, func(ctx context.Context, tx *sql.Tx) (err error) {
			committed, err = c.storeMarks(ctx, tx, keys)
			return err
		}); err != nil {
			return err
		}
		committed()
	}
}

// storeMarks is the one writer of what a mark hides. In tx, after any rows of
// these titles, it writes the marks that are new and settles every marked one:
// hidden, or shown because somebody keeps it now. The function it answers runs
// after the commit: it drops cached lists once, and only if a stored row
// changed what it shows, and tells the title search index about those titles.
func (c *Catalog) storeMarks(ctx context.Context, tx *sql.Tx, keys []core.RatingKey) (func(), error) {
	keys = slices.Clone(keys)
	slices.Sort(keys)
	type wrote struct {
		m   tmdbMark
		seq uint64 // of the waiting entry it wrote, 0 for none
	}
	written := map[core.RatingKey]wrote{}
	var rewritten []core.Title // rows that now show or hide otherwise
	changed, notify := false, false
	for _, key := range slices.Compact(keys) {
		c.unwrittenMu.Lock() // the mark and its entry as of one moment
		pending, unwritten := c.unwritten[key]
		v, known := c.marks.Load(key)
		c.unwrittenMu.Unlock()
		if !known {
			if unwritten { // nothing is known to write: the flush must not wait for it
				c.unwrittenMu.Lock()
				delete(c.unwritten, key)
				c.unwrittenMu.Unlock()
			}
			continue
		}
		id := "tmdb-mark/" + strconv.FormatInt(int64(key), 10)
		if pending.told {
			// Only an answer from TMDB writes the stored mark, and none but a
			// correction of an adult one undoes it. The database checks that on
			// the row as it is, also after waiting for another server's write.
			m := v.(tmdbMark)
			undo := 0
			if m.raw == "adult" || pending.knewAdult {
				undo = 1
			}
			var err error
			if m.raw == "" {
				_, err = tx.ExecContext(ctx, "DELETE FROM catalog_meta WHERE k=? AND (v<>'adult' OR 1=?)", id, undo)
			} else {
				_, err = tx.ExecContext(ctx, `INSERT INTO catalog_meta(k,v) VALUES(?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v WHERE catalog_meta.v<>'adult' OR 1=?`, id, m.raw, undo)
			}
			if err != nil {
				return nil, err
			}
		}
		// The row and memory go by what is stored now.
		var raw string
		if err := tx.QueryRowContext(ctx, `SELECT v FROM catalog_meta WHERE k=?`, id).Scan(&raw); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		m := c.classify(raw, c.isOwnerIncluded(key))
		if raw == "softcore" {
			var kept bool
			if !c.IncludeErotic() {
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM catalog_titles t WHERE t.key=? AND `+c.keptSQL()+`)`, key).Scan(&kept); err != nil {
					return nil, err
				}
			}
			m = c.classify(raw, kept || c.isOwnerIncluded(key))
		}
		rows, err := writeHidden(ctx, tx, key, m.hidden)
		if err != nil {
			return nil, err
		}
		written[key] = wrote{m, pending.seq}
		if rows > 0 {
			typ := core.TypeMovie
			if key.Kind() == core.KindShow {
				typ = core.TypeShow
			}
			rewritten = append(rewritten, core.Title{Key: key, Type: typ})
		}
		changed = changed || rows > 0 || pending.stale
		notify = notify || pending.told || !unwritten && rows > 0
	}
	return func() {
		if len(written) == 0 {
			return
		}
		again := false
		c.unwrittenMu.Lock()
		for key, w := range written {
			now, waiting := c.unwritten[key]
			switch {
			case waiting && now.seq != w.seq:
				continue // a newer word or look waits for the flush
			case !waiting && w.seq != 0: // another settle took it while this ran
				c.wait(key, true, false)
				again = true
				continue
			}
			delete(c.unwritten, key)
			c.marks.Store(key, w.m)
		}
		c.unwrittenMu.Unlock()
		if again {
			c.queueMarks()
		}
		if changed {
			c.invalidateMarks()
		}
		// Search keeps its own copy of the titles: without this one that is
		// shown again stays missing until the index is next rebuilt.
		c.noteSearchWrites(ctx, rewritten)
		if notify {
			c.ownerIncludes.RLock()
			iv := c.ownerIncludes.bus
			c.ownerIncludes.RUnlock()
			iv.Notify("tmdb-marks")
		}
	}, nil
}

func itemMarkKeys(items []upsertItem) []core.RatingKey {
	keys := make([]core.RatingKey, len(items))
	for i := range items {
		keys[i] = markKey(&items[i].t)
	}
	return keys
}

// writeHidden answers how many stored rows it changed.
func writeHidden(ctx context.Context, tx *sql.Tx, key core.RatingKey, hidden bool) (int64, error) {
	value := 0
	if hidden {
		value = 1
	}
	res, err := tx.ExecContext(ctx, `UPDATE catalog_titles SET adult=? WHERE key=? AND adult<>?`, value, key, value)
	if err != nil {
		return 0, err
	}
	rows, err := res.RowsAffected()
	if err != nil || key.Kind() != core.KindShow {
		return rows, err
	}
	res, err = tx.ExecContext(ctx, `UPDATE catalog_titles SET adult=? WHERE show_key=? AND adult<>?`, value, key, value)
	if err != nil {
		return 0, err
	}
	children, err := res.RowsAffected()
	return rows + children, err
}

// applyMark carries what is known of a title into a row about to be written, so
// that the row is right as written. A queued summary or child write can cross a
// change of the setting or a correction. storeMarks has the last word.
func (c *Catalog) applyMark(t *core.Title, o *upsertOpts) {
	if v, known := c.marks.Load(markKey(t)); known {
		m := v.(tmdbMark)
		o.softcore = m.raw == "softcore"
		t.Adult = m.hidden && !(o.softcore && t.ManualType != "")
	}
}

func (c *Catalog) invalidateMarks() {
	c.cacheMu.Lock()
	clear(c.titleCache)
	c.cacheMu.Unlock()
	c.writeGen.Add(1)
	c.clearTitleLists()
}

func (c *Catalog) refreshMarks() {
	if err := c.reloadMarks(context.Background()); err != nil {
		c.log.Error("catalog: update TMDB visibility", "err", err)
	}
}

// readMarks reads the sparse marks, with a primary-key lookup for the mirrored
// title, and which rows they change. Where no title has a mark there is nothing
// to ask about who keeps what.
func (c *Catalog) readMarks(ctx context.Context) (map[core.RatingKey]tmdbMark, []core.RatingKey, error) {
	marks := map[core.RatingKey]tmdbMark{}
	var marked bool
	if err := c.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM catalog_meta WHERE k LIKE 'tmdb-mark/%')`).Scan(&marked); err != nil || !marked {
		return marks, nil, err
	}
	rows, err := c.db.QueryContext(ctx, `SELECT m.id,m.v,t.adult,COALESCE(`+c.keptSQL()+`,FALSE)
 FROM (SELECT CAST(substr(k,11) AS BIGINT) id,v FROM catalog_meta WHERE k LIKE 'tmdb-mark/%') m
 LEFT JOIN catalog_titles t ON t.key=m.id`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var changes []core.RatingKey
	for rows.Next() {
		var key core.RatingKey
		var raw string
		var adult sql.NullBool
		var owned bool
		if err := rows.Scan(&key, &raw, &adult, &owned); err != nil {
			return nil, nil, err
		}
		m := c.classify(raw, owned || c.isOwnerIncluded(key))
		marks[key] = m
		if adult.Valid && adult.Bool != m.hidden {
			changes = append(changes, key)
		}
	}
	return marks, changes, rows.Err()
}

// Only changed rows need writing, including after an offline config change.
func (c *Catalog) reloadMarks(ctx context.Context) error {
	defer c.settling()()
	if err := c.flushMarksLocked(ctx); err != nil {
		return err
	}
	marks, changes, err := c.readMarks(ctx)
	if err != nil {
		return err
	}
	visibilityChanged := len(changes) > 0
	// What TMDB told this server and is not stored yet stands. Where memory and
	// the read say otherwise, the flush reads which holds now.
	c.unwrittenMu.Lock()
	c.marks.Range(func(k, v any) bool {
		key := k.(core.RatingKey)
		if _, ok := marks[key]; !ok && !c.unwritten[key].told && v.(tmdbMark).raw != "" {
			c.wait(key, true, false)
		}
		return true
	})
	for k, m := range marks {
		v, known := c.marks.Load(k)
		switch {
		case c.unwritten[k].told:
		case known && v.(tmdbMark).raw != m.raw:
			c.wait(k, true, false)
		default:
			visibilityChanged = visibilityChanged || c.mark(k).hidden != m.hidden
			c.marks.Store(k, m)
		}
	}
	for _, k := range changes {
		if !c.unwritten[k].told {
			c.wait(k, true, false)
		}
	}
	c.unwrittenMu.Unlock()
	if err := c.flushMarksLocked(ctx); err != nil {
		c.queueMarks()
		return err
	}
	if visibilityChanged {
		c.invalidateMarks()
	}
	if len(changes) > 0 {
		titles := make([]core.Title, 0, len(changes))
		ids := make([]int64, 0, len(changes))
		for _, k := range changes {
			typ := core.TypeMovie
			if k.Kind() == core.KindShow {
				typ = core.TypeShow
			}
			titles = append(titles, core.Title{Key: k, Type: typ})
			ids = append(ids, int64(k))
		}
		c.noteSearchWrites(ctx, titles)
		// A hidden title has no name in the search file. Restore it immediately
		// when possible. The normal change feed follows if it is being built.
		if f := &c.searchFile; f.mu.TryLock() {
			defer f.mu.Unlock()
			if ix := f.index.Load(); ix != nil {
				return c.applySearchChanges(ctx, ix, ids, ix.State().Applied)
			}
		}
	}
	return nil
}
