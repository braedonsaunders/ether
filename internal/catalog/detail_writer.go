package catalog

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Detail fills arrive in clumps (WarmDetails keeps eight fetches in flight,
// a Home build hydrates a page of titles), and a transaction per title
// rewrote the same shared index pages over and over: on the lab catalogue
// each page a fill touched was written about five times. Detail writes are
// group-committed: one that finds no flush running commits at once (no
// added latency), and those that arrive while a flush runs commit together
// as soon as it ends. A group holds as many titles as fit in
// backgroundWriteHold at the hold measured so far (write_hold.go), at most
// detailBatchMax: a fixed count held the writer 1-5 s at a time on a small
// Docker host (#804). A failed group is retried title by title, so one bad
// title fails only its own write.
const detailBatchMax = 32

// detailWriteBudget bounds a group of several detail titles: one that
// runs over is rolled back and retried as smaller groups, so queued viewer
// writes get their turn. A single title is not budgeted: rolling it back
// would only repeat the same hold on the next fetch, every time (#804).
// This bounds SQL execution, not an uninterruptible OS fsync.
const detailWriteBudget = 2 * time.Second

type detailWrites struct {
	mu       sync.Mutex
	pending  []detailWrite
	flushing bool
}

type detailWrite struct {
	ctx  context.Context // the writer's, for its values (query stats)
	item upsertItem
	// extra is written after the title commits, as summaries (the
	// recommendations a detail fetch carried), before the writer returns;
	// a failure of extra never fails item.
	extra *detailExtra
	done  chan error
}

// detailExtra is more writes that follow a detail write.
type detailExtra struct {
	items []upsertItem
	after func(context.Context, *sql.Tx) error
}

// writeDetail stores one fetched title, batched with concurrent detail
// writes. It returns once the title's transaction committed (or failed).
func (c *Catalog) writeDetail(ctx context.Context, t core.Title, o upsertOpts, extra ...*detailExtra) error {
	w := detailWrite{ctx: ctx, item: upsertItem{t: t, o: o}, done: make(chan error, 1)}
	if len(extra) > 0 {
		w.extra = extra[0]
	}
	dw := &c.detailWrites
	dw.mu.Lock()
	start := !dw.flushing
	if start && !c.beginBackground() {
		dw.mu.Unlock()
		return sql.ErrConnDone
	}
	dw.pending = append(dw.pending, w)
	dw.flushing = true
	dw.mu.Unlock()
	if start {
		go c.flushDetailsLoop()
	}
	select {
	case err := <-w.done:
		return err
	case <-ctx.Done():
		// The write goes ahead; the caller stops waiting for it.
		return ctx.Err()
	}
}

func (c *Catalog) flushDetailsLoop() {
	defer c.background.Done()
	dw := &c.detailWrites
	for {
		dw.mu.Lock()
		n := min(len(dw.pending), c.holds.detail.size(detailHold))
		if n == 0 {
			dw.flushing = false
			dw.mu.Unlock()
			return
		}
		batch := append([]detailWrite(nil), dw.pending[:n]...)
		dw.pending = append(dw.pending[:0], dw.pending[n:]...)
		dw.mu.Unlock()
		c.flushDetails(batch)
	}
}

func (c *Catalog) flushDetails(batch []detailWrite) {
	c.flushDetailsBudget(batch, c.detailChunkBudget())
}

func (c *Catalog) detailChunkBudget() time.Duration {
	if store.DialectOf(c.db) == store.SQLite {
		return catalogWriteChunkBudget
	}
	return detailWriteBudget
}

func (c *Catalog) flushDetailsBudget(batch []detailWrite, budget time.Duration) {
	if len(batch) == 0 {
		return
	}
	// Not cancelled with any one caller: a cancelled request must not fail
	// the others' writes. The first writer's values (its query stats) see
	// the batch's work. Bounded like a background refresh.
	ctx := context.WithoutCancel(batch[0].ctx)
	// A batch with a show publication must let the primary commit finish.
	// Catalogue shutdown still releases its workers and their store access.
	for _, w := range batch {
		if w.item.t.Type == core.TypeShow && w.ctx.Value(hydrationPublicationKey{}) != nil {
			var cancel context.CancelFunc
			ctx, cancel = c.publicationContext(ctx)
			defer cancel()
			break
		}
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var flush func([]detailWrite)
	flush = func(ws []detailWrite) {
		items := make([]upsertItem, len(ws))
		for i, w := range ws {
			items[i] = w.item
		}
		// upsertTx gives every attempt a fresh execution budget, without
		// extending this group's original one-minute lifetime.
		b := budget
		if len(ws) == 1 {
			b = 0
		}
		held, err := c.upsertTx(ctx, items, b)
		c.holds.detail.observe(detailHold, len(ws), held)
		if err != nil && len(ws) > 1 && ctx.Err() == nil {
			// upsertTx has rolled back and released admission before
			// this split. Never replay a partially committed group.
			n := len(ws) / 2
			flush(ws[:n])
			flush(ws[n:])
			return
		}
		// A failed primary write is reported; it is never counted as a
		// successful touch or silently discarded.
		if err != nil {
			for _, w := range ws {
				w.done <- err
			}
			return
		}
		for _, w := range ws {
			if w.item.t.Type == core.TypeShow {
				signalHydrationPublication(w.ctx)
			}
		}
		// The recommendations follow as summaries, in transactions sized
		// like any summary write, so a title's hold does not carry a few
		// dozen more rows. Each list row commits after its titles, and
		// the callers return once they are stored, as when they shared
		// the title's transaction.
		var extra []upsertItem
		var after []func(context.Context, *sql.Tx) error
		for _, w := range ws {
			if w.extra != nil {
				extra = append(extra, w.extra.items...)
				if w.extra.after != nil {
					after = append(after, w.extra.after)
				}
			}
		}
		if len(extra) > 0 || len(after) > 0 {
			if err := c.upsertSummaryChunks(ctx, extra, budget, after...); err != nil && ctx.Err() == nil {
				c.log.Debug("catalog: detail recommendations not stored", "err", err)
			}
		}
		for _, w := range ws {
			w.done <- nil
		}
	}
	flush(batch)
}

// upsertSeasonRows publishes provider season payloads in short transactions.
// In particular guest-star credits must not hold the sole writer for an entire
// long anime season: chunks are sized by measured hold (write_hold.go), and a
// timed-out chunk rolls back before smaller retries. A single row is not
// budgeted, so a heavy episode is stored rather than retried forever.
func (c *Catalog) upsertSeasonRows(ctx context.Context, titles []core.Title, o upsertOpts) error {
	return c.upsertSeasonChunks(ctx, titles, o, nil, nil)
}

// Lock every batch title and its show parents before any statement can take
// a credit, step-aside version or projection lock.
func lockUpsertShows(ctx context.Context, tx *sql.Tx, items []upsertItem, aliases sourceAliasLocks) error {
	if len(aliases) == 0 && len(items) == 0 {
		return nil
	}
	if len(aliases) > 0 {
		if err := beginAliasLockSnapshot(ctx, tx); err != nil {
			return err
		}
	}
	var shows, children []int64
	keys := aliases.appendKeys(make([]int64, 0, len(items)+len(aliases)))
	for _, item := range items {
		keys = append(keys, int64(item.t.Key))
		switch item.t.Type {
		case core.TypeSeason, core.TypeEpisode:
			if item.t.ShowKey != 0 {
				shows = append(shows, int64(item.t.ShowKey))
			}
			children = append(children, int64(item.t.Key))
		}
	}

	// A row lock cannot cover a first insert. Reserve the keys in the
	// title-match namespace, in numeric key order, before locking rows.
	reserved := append(slices.Clone(keys), shows...)
	slices.Sort(reserved)
	reserved = slices.Compact(reserved)
	for i, key := range reserved {
		reserved[i] = store.LockHash("title-match:" + core.RatingKey(key).String())
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(locks.id)
		FROM unnest(?::bigint[]) WITH ORDINALITY AS locks(id, position)
		ORDER BY locks.position`, reserved); err != nil {
		return err
	}
	_, err := store.LockCatalogueTitles(ctx, tx, keys, shows, children)
	return err
}

func lockTitleBatchShows(ctx context.Context, tx *sql.Tx, keys []core.RatingKey) error {
	if !containsChildTitle(keys) {
		return nil
	}
	titleKeys := make([]int64, 0, len(keys))
	for _, key := range keys {
		titleKeys = append(titleKeys, int64(key))
	}
	_, err := store.LockCatalogueShows(ctx, tx, nil, titleKeys)
	return err
}

func containsChildTitle(keys []core.RatingKey) bool {
	return slices.ContainsFunc(keys, func(key core.RatingKey) bool {
		return key.Kind() == core.KindSeason || key.Kind() == core.KindEpisode
	})
}

func containsMultipleShows(keys []core.RatingKey) bool {
	var first core.RatingKey
	for _, key := range keys {
		if key.Kind() == core.KindShow {
			if first != 0 && first != key {
				return true
			}
			first = key
		}
	}
	return false
}

// execTitleUpdate keeps standalone updates in autocommit unless the write
// includes children or multiple shows and must acquire ordered show locks.
// shows names the parents of children selected by show_key in the update.
func (c *Catalog) execTitleUpdate(ctx context.Context, keys []core.RatingKey, shows []int64, query string, args ...any) (sql.Result, error) {
	db := store.WorkDB(ctx, c.db)
	if store.DialectOf(db) != store.Postgres || (len(shows) == 0 && !containsChildTitle(keys) && !containsMultipleShows(keys)) {
		return db.ExecContext(ctx, query, args...)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	titleKeys := make([]int64, 0, len(keys))
	for _, key := range keys {
		titleKeys = append(titleKeys, int64(key))
	}
	if _, err := store.LockCatalogueShows(ctx, tx, shows, titleKeys); err != nil {
		return nil, err
	}
	result, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return result, tx.Commit()
}

// Keep the publication header with the final chunk, even when a retry splits
// that chunk. An empty season publishes its header on its own.
func (c *Catalog) upsertSeasonChunks(ctx context.Context, titles []core.Title, o upsertOpts, publish *upsertItem, after func(context.Context, *sql.Tx) error) error {
	var write func([]core.Title, bool) error
	write = func(titles []core.Title, last bool) error {
		items := make([]upsertItem, 0, len(titles)+1)
		for _, t := range titles {
			items = append(items, upsertItem{t: t, o: o})
		}
		if last && publish != nil {
			items = append(items, *publish)
		}
		budget := c.detailChunkBudget()
		if len(titles) <= 1 {
			budget = 0
		}
		held, err := c.upsertTx(ctx, items, budget, func(ctx context.Context, tx *sql.Tx) error {
			if err := writeProviderEpisodeAir(ctx, tx, items); err != nil {
				return err
			}
			if last && after != nil {
				return after(ctx, tx)
			}
			return nil
		})
		c.holds.seasonRows.observe(seasonRowHold, len(titles), held)
		if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil || len(titles) <= 1 {
			return err
		}
		n := len(titles) / 2
		if err := write(titles[:n], false); err != nil {
			return err
		}
		return write(titles[n:], last)
	}
	if len(titles) == 0 && publish != nil {
		return write(nil, true)
	}
	for start := 0; start < len(titles); {
		end := min(start+c.holds.seasonRows.size(seasonRowHold), len(titles))
		if err := write(titles[start:end], end == len(titles)); err != nil {
			return err
		}
		start = end
	}
	return nil
}

// writeProviderEpisodeAir keeps the provider date separate from release
// evidence, which may move the playable date ahead of the broadcast.
func writeProviderEpisodeAir(ctx context.Context, tx *sql.Tx, items []upsertItem) error {
	args := make([]any, 0, 2*min(len(items), 500))
	flush := func() error {
		if len(args) == 0 {
			return nil
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO catalog_episode_provider_air(key,air_ts) VALUES `+valueRows(len(args)/2, 2)+`
 ON CONFLICT(key) DO UPDATE SET air_ts=excluded.air_ts
 WHERE catalog_episode_provider_air.air_ts<>excluded.air_ts`, args...)
		args = args[:0]
		return err
	}
	for _, item := range items {
		if !item.o.airDates || (item.t.Type != core.TypeEpisode && item.t.Type != core.TypeSeason) {
			continue
		}
		var stamp int64
		if !item.t.Released.IsZero() {
			stamp = item.t.Released.Unix()
		}
		args = append(args, item.t.Key, stamp)
		if len(args) == 1000 {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	return flush()
}
