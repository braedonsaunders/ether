package app

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/store"
)

// A library of kept titles is a view of what Keep has: its members are a copy of
// that (keep.LibraryTitles), which can be made again at any time. The leader compares
// the two when it starts, after the kept list or a library changed and once an hour, and
// writes what differs. Nobody waits for it: keeping a title, or making a library, writes
// no member.

// keptListTopic tells the leader that the kept list, or a library of kept titles, changed
// on some node.
const keptListTopic = "libraries.kept-list"

const (
	// keptLibraryEvery is the least time between two comparisons after changes: each
	// change of members has libraries read again. It is also the first wait after one
	// that failed.
	keptLibraryEvery = 15 * time.Second
	keptLibraryIdle  = time.Hour
	keptWriteLimit   = 10 * time.Second
)

// wakeKept has the leader compare the libraries of kept titles soon.
func (a *App) wakeKept(ctx context.Context) {
	if a.cluster != nil {
		_ = a.cluster.Publish(ctx, keptListTopic, nil)
	}
}

// followKept has compare keep the libraries of kept titles as the kept list is, until ctx
// ends. It waits longer after each try that failed, or for which Keep has not read its
// list yet; a change wakes it all the same.
func (a *App) followKept(ctx context.Context, every time.Duration, compare func(context.Context) error) {
	wake := make(chan struct{}, 1)
	heard := func([]byte) {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
	if a.cluster != nil {
		defer a.cluster.Subscribe(keptListTopic, heard)()
		defer a.cluster.Subscribe(cluster.TopicResync, heard)() // changes can have gone unheard
	}
	if a.awaitSnapshot(ctx) != nil { // it reads every kept title and writes their libraries
		return
	}
	var failed time.Duration
	for {
		err := compare(ctx)
		if ctx.Err() != nil {
			return
		}
		again := keptLibraryIdle
		if failed = keptRetry(err, failed, every); err != nil {
			again = failed
			if !errors.Is(err, keep.ErrPending) && !errors.Is(err, errKeptOvertaken) {
				a.log.Warn("libraries of kept titles were not brought up to date", "error", err, "again_in", again)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
		select {
		case <-ctx.Done():
			return
		case <-wake:
		case <-time.After(again - every):
		}
	}
}

// keptRetry is the wait after a comparison that ended in err, the one before it having
// waited for last: none after a success, and twice as long after each failure.
func keptRetry(err error, last, every time.Duration) time.Duration {
	if err == nil {
		return 0
	}
	return min(max(2*last, every), keptLibraryIdle)
}

// syncKeptLibraries is syncKeptSources for the kept sources that libraries have.
func (a *App) syncKeptLibraries(ctx context.Context) error {
	if a.libraries == nil {
		return nil
	}
	libs, err := a.libraries.ListCurrent(ctx)
	if err != nil {
		return err
	}
	var ids []string
	for _, lib := range libs {
		ids = append(ids, lib.Sources...)
	}
	return a.syncKeptSources(ctx, ids...)
}

// errKeptOvertaken: the members were written by another node meanwhile, from what may be
// newer.
var errKeptOvertaken = errors.New("the members of a kept source were changed meanwhile")

// syncKeptSources makes the members of the kept sources among ids what Keep says now. It
// returns keep.ErrPending, and leaves all as it is, while Keep has not read its list. A
// source that fails does not stop the others.
func (a *App) syncKeptSources(ctx context.Context, ids ...string) error {
	if ids = keptSourcesOf(ids); len(ids) == 0 {
		return nil
	}
	a.keptSyncMu.Lock()
	defer a.keptSyncMu.Unlock()
	return a.compareKeptSources(ctx, ids)
}

func keptSourcesOf(ids []string) []string {
	ids = slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return !core.IsKeptCatalogueSource(id) })
	slices.Sort(ids)
	return slices.Compact(ids)
}

// compareKeptSources has keptSyncMu. It reads and compares everything on the background
// pool before a transaction begins, which has only what differs. Keep's tables are read by
// themselves, so a node that does none of Keep's work can lead this as well.
func (a *App) compareKeptSources(ctx context.Context, ids []string) (err error) {
	ctx = store.WithBackgroundDB(ctx)
	before := map[string]int64{}
	for _, id := range ids {
		if before[id], err = memberGeneration(ctx, store.WorkDB(ctx, a.db), id); err != nil {
			return err
		}
	}
	titles, err := keep.NewStore(store.WorkDB(ctx, a.db), nil).LibraryTitles(ctx)
	if err != nil {
		return err
	}
	var changed bool
	var failed, overtaken error
	for _, id := range ids {
		wrote, err := a.syncKeptSource(ctx, id, keptMembersOf(id, titles), before[id], keptWriteLimit)
		changed = changed || wrote
		if errors.Is(err, errKeptOvertaken) {
			overtaken = err
		} else if err != nil {
			failed = errors.Join(failed, fmt.Errorf("%s: %w", id, err))
		}
	}
	if changed && a.catalog != nil {
		a.catalog.CatalogueSourcesChanged()
	}
	return cmp.Or(failed, overtaken)
}

func keptMembersOf(id string, titles map[core.MediaType]keep.LibraryTitles) []core.RatingKey {
	typ, here, _ := core.KeptCatalogueSource(id)
	if here {
		return titles[typ].Here
	}
	return titles[typ].Kept
}

// memberGeneration counts the changes of a source's members.
func memberGeneration(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, id string) (n int64, err error) {
	err = q.QueryRowContext(ctx, `SELECT COALESCE((SELECT generation FROM section_hub_membership WHERE source=?),0)`, id).Scan(&n)
	return n, err
}

// syncKeptSource writes where the members of a source, or what is said about them, are not
// as wanted, and nothing where they are. before is their generation from before wanted was
// read.
func (a *App) syncKeptSource(ctx context.Context, id string, wanted []core.RatingKey, before int64, limit time.Duration) (changed bool, err error) {
	db := store.WorkDB(ctx, a.db)
	stored, err := a.sourceMembers(ctx, id)
	if err != nil {
		return false, err
	}
	var added, removed []int64
	for _, key := range wanted {
		if _, ok := stored[key]; ok {
			delete(stored, key)
		} else {
			added = append(added, int64(key))
		}
	}
	for key := range stored {
		removed = append(removed, int64(key))
	}
	changed = len(added)+len(removed) > 0
	var refreshed int64
	var count int
	var trouble string
	_ = db.QueryRowContext(ctx, `SELECT refreshed,item_count,last_error FROM libraries_catalogue_state WHERE source_id=?`, id).Scan(&refreshed, &count, &trouble)
	if !changed && refreshed > 0 && count == len(wanted) && trouble == "" {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), limit)
	defer cancel()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	dialect := store.DialectOf(a.db)
	if err := store.LockKey(ctx, dialect, tx, "catalogue-members:"+id); err != nil {
		return false, err
	}
	if now, err := memberGeneration(ctx, tx, id); err != nil || now != before {
		return false, cmp.Or(err, errKeptOvertaken)
	}
	if changed {
		if err := writeCatalogueKeys(ctx, tx, dialect, id, added, removed); err != nil {
			return false, err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO libraries_catalogue_state(source_id,refreshed,item_count,last_error,listed,item_limit) VALUES(?,?,?,'',?,0)
 ON CONFLICT(source_id) DO UPDATE SET refreshed=excluded.refreshed,item_count=excluded.item_count,last_error='',listed=excluded.listed,item_limit=0`, id, time.Now().Unix(), len(wanted), len(wanted)); err != nil {
		return false, err
	}
	err = tx.Commit()
	return changed && err == nil, err
}

func (a *App) sourceMembers(ctx context.Context, id string) (map[core.RatingKey]struct{}, error) {
	rows, err := store.WorkDB(ctx, a.db).QueryContext(ctx, `SELECT key FROM libraries_catalogue_members WHERE source_id=?`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[core.RatingKey]struct{}{}
	for rows.Next() {
		var key core.RatingKey
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		out[key] = struct{}{}
	}
	return out, rows.Err()
}

// fillKeptOnce compares the kept sources among ids that nobody follows, for a preview:
// those that no library has now, and those that were not filled yet. It does not wait for a
// comparison that is running.
func (a *App) fillKeptOnce(ctx context.Context, ids []string) {
	if ids = keptSourcesOf(ids); len(ids) == 0 {
		return
	}
	libs, err := a.libraries.ListCurrent(ctx)
	if err != nil {
		a.log.Warn("the kept titles of a library to be were not read", "error", err)
		return
	}
	ids = slices.DeleteFunc(ids, func(id string) bool {
		var known int
		return slices.ContainsFunc(libs, func(lib core.Library) bool { return slices.Contains(lib.Sources, id) }) && a.db.QueryRowContext(ctx, `SELECT 1 FROM libraries_catalogue_state WHERE source_id=?`, id).Scan(&known) == nil
	})
	if len(ids) == 0 || !a.keptSyncMu.TryLock() {
		return
	}
	defer a.keptSyncMu.Unlock()
	if err := a.compareKeptSources(ctx, ids); err != nil && !errors.Is(err, keep.ErrPending) {
		a.log.Warn("the kept titles of a library to be were not read", "error", err)
	}
}

type withoutKeptKey struct{}

// withoutKeptLibraries has the quality rules pass over what is in a library only for
// being kept: the profile a title is kept with never comes of its being kept.
func withoutKeptLibraries(ctx context.Context) context.Context {
	return context.WithValue(ctx, withoutKeptKey{}, true)
}

// withoutKept answers for a library of kept titles, by what else it has, where the
// context asks for that. A library that cannot be read does not have it.
func (l *libraryProfiles) withoutKept(ctx context.Context, t *core.Title, id core.LibraryID) (in, known bool) {
	if ctx.Value(withoutKeptKey{}) == nil {
		return false, false
	}
	lib, err := l.app.libraries.Get(ctx, id)
	if err != nil || !slices.ContainsFunc(lib.Sources, core.IsKeptCatalogueSource) {
		return false, err != nil
	}
	rest, some := lib.WithoutKept()
	if some {
		in, _ = l.checkMembership(ctx, rest, t, libraryMembershipKey(rest, t.Key, l.resolveLibraryProfileKey(ctx, t)))
	}
	return in, true
}

// keptCatalogueSources are the kept sources a library can have, what is here first.
// While Keep is off only those that libraries have already are named.
func (a *App) keptCatalogueSources(libs []core.Library) (out []catalogueSource) {
	on := a.keepRunner.Store != nil && a.keepOn()
	for _, src := range []struct {
		id, name string
		typ      core.MediaType
	}{
		{core.KeptMoviesHere, "Kept movies that are here", core.TypeMovie},
		{core.KeptShowsHere, "Kept TV shows that are here", core.TypeShow},
		{core.KeptMovies, "Kept movies", core.TypeMovie},
		{core.KeptShows, "Kept TV shows", core.TypeShow},
	} {
		if on || slices.ContainsFunc(libs, func(lib core.Library) bool { return slices.Contains(lib.Sources, src.id) }) {
			out = append(out, catalogueSource{ID: src.id, Name: src.name, Owner: "Keep", Group: "kept", MediaTypes: []string{string(src.typ)}, Enabled: on, Health: "unknown", Libraries: []catalogueLibrary{}})
		}
	}
	return out
}
