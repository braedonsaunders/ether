package keep

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// copyWorld is a store with configured accounts, and what each one lists.
type copyWorld struct {
	t      *testing.T
	s      *Store
	db     *sql.DB
	clock  *testClock
	config map[string]string // provider to credential
	listed map[string]map[string]string
}

// useAccounts configures each provider with an account, by its fingerprint.
func useAccounts(t *testing.T, s *Store, db *sql.DB, accounts map[string]string) *copyWorld {
	t.Helper()
	nameTables(t, db)
	w := &copyWorld{t: t, s: s, db: db, config: map[string]string{}, listed: map[string]map[string]string{}}
	s.IndexList(func() ListAccounts {
		return ListAccounts{Configured: maps.Clone(w.config), Kinds: map[string]string{"p": "torbox", "q": "premiumize"}}
	})
	for provider, fp := range accounts {
		w.account(provider, fp)
	}
	return w
}

func newCopyWorld(t *testing.T) *copyWorld {
	s, db, clock := newTestStore(t)
	w := useAccounts(t, s, db, map[string]string{"p": "fp-p", "q": "fp-q"})
	w.clock = clock
	return w
}

func (w *copyWorld) account(provider, fp string) {
	w.t.Helper()
	w.config[provider] = "cred-" + fp
	check(w.t, w.s.RememberAccount(w.t.Context(), provider, "cred-"+fp, fp, func() bool { return true }))
}

// hold is a release by its content's number; keep binds title to a file of it.
func (w *copyWorld) hold(n int) int64 {
	w.t.Helper()
	return must(w.s.PutHold(w.t.Context(), Hold{Protocol: "torrent", ContentKey: hash(n), Name: fmt.Sprintf("Release.%d", n), Size: int64(n)})).ID
}

func (w *copyWorld) keep(title core.RatingKey, slot string, n int, path string) {
	w.t.Helper()
	ctx := w.t.Context()
	k := must(w.s.Add(ctx, Keep{TitleKey: title, Slot: slot}, owner))
	check(w.t, w.s.Bind(ctx, Binding{KeepID: k.ID, TitleKey: title, HoldID: w.hold(n), KeepRevision: k.Revision, Revision: 1, BoundBy: BoundByMatch, FilePath: path, FileSize: 1}))
}

func (w *copyWorld) route(n int, provider string, status RouteStatus, paths ...string) Route {
	return Route{HoldID: w.hold(n), ProviderID: provider, AccountFP: "fp-" + provider, ItemID: fmt.Sprint(n), Status: status, Origin: OriginMatched, Selection: Selection{Paths: paths}}
}

// put has PutRoute write a copy of release n, which its account then lists.
func (w *copyWorld) put(n int, provider string, status RouteStatus, paths ...string) {
	w.t.Helper()
	check(w.t, w.s.PutRoute(w.t.Context(), w.route(n, provider, status, paths...)))
	w.lists(provider, n)
}

func (w *copyWorld) lists(provider string, n int) {
	if w.listed[provider] == nil {
		w.listed[provider] = map[string]string{}
	}
	w.listed[provider][fmt.Sprint(n)] = hash(n)
}

func (w *copyWorld) read(provider string, times int) {
	w.t.Helper()
	ctx := w.t.Context()
	for range times {
		items := map[string]ListedCopy{"other": {Hash: hashB, Status: RoutePresent}} // an empty account loses nothing
		for id, hash := range w.listed[provider] {
			items[id] = ListedCopy{Hash: hash, Status: RoutePresent}
		}
		w.clock.db = w.clock.db.Add(accountInterval)
		check(w.t, w.s.CompleteRead(ctx, must(w.s.StartRead(ctx, provider, "fp-"+provider)), Listing{Items: items, CanMiss: true, Current: func() bool { return true }}))
	}
}

// lose reads an account until releases are gone from it for good.
func (w *copyWorld) lose(provider string, releases ...int) {
	w.t.Helper()
	for _, n := range releases {
		delete(w.listed[provider], fmt.Sprint(n))
	}
	w.read(provider, 3)
}

func (w *copyWorld) confirm(s *Store, fp string) error {
	var at int64
	if err := w.db.QueryRowContext(w.t.Context(), `SELECT frozen_at FROM keep_account_freezes WHERE account_fp=?`, fp).Scan(&at); err != nil {
		return err
	}
	return Service{Store: s}.ConfirmAccountLoss(w.t.Context(), Principal{ID: 3, Owner: true}, fp, fromMS(at))
}

// overlap starts next while first has written and not committed, and waits
// until next is behind it or done. SQLite runs them in turn.
func (w *copyWorld) overlap(first, next func(*Store) error) {
	w.t.Helper()
	if store.DialectOf(w.db) != store.Postgres {
		check(w.t, first(w.s))
		check(w.t, next(w.s))
		return
	}
	s := *w.s
	ready, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	s.commit = func(tx *sql.Tx) error {
		close(ready)
		<-release
		return tx.Commit()
	}
	go func() { done <- first(&s) }()
	select {
	case <-ready:
	case err := <-done:
		w.t.Fatal(err)
	}
	var ended atomic.Bool
	over := make(chan error, 1)
	go func() {
		err := next(w.s)
		ended.Store(true)
		over <- err
	}()
	for waiting := false; !waiting && !ended.Load(); {
		check(w.t, w.db.QueryRowContext(w.t.Context(), `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock')`).Scan(&waiting))
	}
	close(release)
	check(w.t, <-done)
	check(w.t, <-over)
}

func (w *copyWorld) publish(title core.RatingKey, n int, provider string, status RouteStatus, path string) {
	w.t.Helper()
	ctx := w.t.Context()
	var keepID int64
	check(w.t, w.db.QueryRowContext(ctx, `SELECT id FROM keep_titles WHERE title_key=?`, title).Scan(&keepID))
	j := must(w.s.AddJob(ctx, Job{KeepID: keepID, Kind: JobAdd, Status: JobRunning, OwnerNode: "a", LeaseUntil: w.clock.db.Add(time.Hour)}))
	r := w.route(n, provider, status, path)
	if status == RoutePresent {
		r.Selection = Selection{All: true}
	}
	check(w.t, w.s.Publish(ctx, j, Hold{Protocol: "torrent", ContentKey: hash(n), Name: fmt.Sprintf("Release.%d", n), Size: int64(n)}, r, Binding{BoundBy: BoundByMatch, FilePath: path, FileSize: 1}))
	w.lists(provider, n)
}

// What is told of a title's copies: the first title is the one of the row.
func TestHistoryCopies(t *testing.T) {
	film := core.MovieKey(1)
	one, two := core.EpisodeKey(9, 1, 1), core.EpisodeKey(9, 1, 2)
	const f = "f.mkv"
	type told map[core.RatingKey][]string
	for _, tc := range []struct {
		name string
		run  func(w *copyWorld)
		want told // after "kept owner"
	}{
		{"two copies, one lost", func(w *copyWorld) {
			w.keep(film, "", 1, f)
			w.put(1, "p", RoutePresent, f)
			w.put(1, "q", RoutePresent, f)
			w.lose("p", 1)
		}, told{film: {}}},
		{"both lost, one back", func(w *copyWorld) {
			w.keep(film, "", 1, f)
			w.put(1, "p", RoutePresent, f)
			w.put(1, "q", RoutePresent, f)
			w.lose("p", 1)
			w.lose("q", 1)
			w.lists("p", 1)
			w.read("p", 2)
			w.lists("q", 1)
			w.read("q", 2)
		}, told{film: {"lost", "found-again"}}},
		{"back by PutRoute", func(w *copyWorld) {
			w.keep(film, "", 1, f)
			w.put(1, "p", RoutePresent, f)
			w.lose("p", 1)
			w.put(1, "p", RoutePresent, f)
			w.put(1, "p", RoutePresent, f)
		}, told{film: {"lost", "found-again"}}},
		{"back on two accounts in one transaction", func(w *copyWorld) {
			w.keep(film, "", 1, f)
			w.put(1, "p", RoutePresent, f)
			w.lose("p", 1)
			p, q := w.route(1, "p", RoutePresent, f), w.route(1, "q", RoutePresent, f)
			check(w.t, w.s.tx(w.t.Context(), func(tx *sql.Tx) error {
				s := w.s.WithTx(tx)
				return errors.Join(s.PutRoute(w.t.Context(), p), s.PutRoute(w.t.Context(), q))
			}))
		}, told{film: {"lost", "found-again"}}},
		{"another file of the release is back", func(w *copyWorld) {
			w.keep(film, "", 1, f)
			w.put(1, "p", RoutePresent, f)
			w.lose("p", 1)
			w.put(1, "q", RoutePresent, "other.mkv")
		}, told{film: {"lost"}}},
		{"a first copy", func(w *copyWorld) {
			w.keep(film, "", 1, f)
			w.put(1, "p", RoutePending, f)
			w.put(1, "p", RoutePresent, f)
		}, told{film: {}}},
		{"replaced account", func(w *copyWorld) {
			w.keep(film, "", 1, f)
			w.put(1, "p", RoutePresent, f)
			w.put(1, "q", RoutePresent, f)
			w.account("q", "fp-new")
			w.lose("p", 1)
		}, told{film: {"lost"}}},
		{"removed account", func(w *copyWorld) {
			w.keep(film, "", 1, f)
			w.put(1, "p", RoutePresent, f)
			w.put(1, "q", RoutePresent, f)
			delete(w.config, "q")
			w.lose("p", 1)
		}, told{film: {"lost"}}},
		{"account removed, then Keep writes first", func(w *copyWorld) {
			w.keep(film, "", 1, f)
			w.put(1, "p", RoutePresent, f)
			delete(w.config, "p")
			w.put(1, "q", RoutePending, f)
			w.lose("p", 1)
		}, told{film: {}}},
		{"configuration not known", func(w *copyWorld) {
			w.keep(film, "", 1, f)
			w.put(1, "p", RoutePresent, f)
			w.config = nil
			w.lose("p", 1)
		}, told{film: {}}},
		{"cached copy", func(w *copyWorld) {
			w.keep(film, "", 1, f)
			w.put(1, "p", RoutePresent, f)
			w.put(1, "q", RouteCached, f)
			w.lose("p", 1)
		}, told{film: {}}},
		{"two keeps on different releases, one lost", func(w *copyWorld) {
			w.keep(film, "", 1, f)
			w.keep(film, "hdr", 2, f)
			w.put(1, "p", RoutePresent, f)
			w.put(2, "p", RoutePresent, f)
			w.lose("p", 1)
		}, told{film: {"kept owner"}}},
		{"two keeps on different releases, both lost", func(w *copyWorld) {
			w.keep(film, "", 1, f)
			w.keep(film, "hdr", 2, f)
			w.put(1, "p", RoutePresent, f)
			w.put(2, "p", RoutePresent, f)
			w.lose("p", 1, 2)
		}, told{film: {"kept owner", "lost"}}},
		{"pack added again by one episode", func(w *copyWorld) {
			w.keep(one, "", 1, "e1.mkv")
			w.keep(two, "", 1, "e2.mkv")
			w.put(1, "p", RoutePresent, "e1.mkv", "e2.mkv")
			w.lose("p", 1)
			w.publish(one, 1, "p", RoutePresent, "e1.mkv")
		}, told{one: {"lost", "tied match"}, two: {"lost", "found-again"}}},
		{"pack downloaded again by one episode", func(w *copyWorld) {
			w.keep(one, "", 1, "e1.mkv")
			w.keep(two, "", 1, "e2.mkv")
			w.put(1, "p", RoutePresent, "e1.mkv", "e2.mkv")
			w.lose("p", 1)
			w.put(1, "p", RoutePending, "e1.mkv", "e2.mkv")
			w.publish(one, 1, "p", RoutePresent, "e1.mkv")
		}, told{one: {"lost", "tied match"}, two: {"lost", "found-again"}}},
		{"freeze and confirmation", func(w *copyWorld) {
			for i := range 4 {
				w.keep(core.MovieKey(int64(i+1)), "", i+1, f)
				w.put(i+1, "p", RoutePresent, f)
			}
			w.put(4, "q", RoutePresent, f)
			w.lose("p", 1, 2, 3, 4)
			wantSaid(w.t, w.s, film, "kept owner")
			check(w.t, w.confirm(w.s, "fp-p"))
		}, told{film: {"lost"}, core.MovieKey(2): {"lost"}, core.MovieKey(3): {"lost"}, core.MovieKey(4): {}}},
		{"swap to another release", func(w *copyWorld) {
			w.keep(film, "", 1, f)
			w.put(1, "p", RoutePresent, f)
			w.publish(film, 2, "p", RoutePresent, f)
			w.lose("p", 1)
		}, told{film: {"tied match"}}},
		{"swap of a lost release", func(w *copyWorld) {
			w.keep(film, "", 1, f)
			w.put(1, "p", RoutePresent, f)
			w.lose("p", 1)
			w.publish(film, 2, "p", RoutePresent, f)
		}, told{film: {"lost", "tied match"}}},
		{"list not built yet", func(w *copyWorld) {
			w.keep(film, "", 1, f)
			w.put(1, "p", RoutePresent, f)
			must(w.db.ExecContext(w.t.Context(), `DELETE FROM keep_list`))
			must(w.db.ExecContext(w.t.Context(), `UPDATE keep_list_reads SET done=0`))
			w.lose("p", 1)
			must(w.db.ExecContext(w.t.Context(), `DELETE FROM keep_list`))
			w.put(1, "p", RoutePresent, f)
		}, told{film: {"lost", "found-again"}}},
		{"restore", func(w *copyWorld) {
			ctx := w.t.Context()
			w.keep(film, "", 1, f)
			w.put(1, "p", RoutePresent, f)
			w.lose("p", 1)
			must(w.db.ExecContext(ctx, `DROP TABLE catalog_titles`))
			must(w.db.ExecContext(ctx, `DROP TABLE resolver_pins`))
			var dump bytes.Buffer
			check(w.t, store.ExportLogical(ctx, w.db, &dump))
			db := store.OpenTest(w.t)
			check(w.t, store.ImportLogical(ctx, db, &dump))
			listed, clock := w.listed, w.clock
			*w = *useAccounts(w.t, clock.store(db), db, map[string]string{"p": "fp-p", "q": "fp-q"})
			w.listed, w.clock = listed, clock
			// The list's worker writes the rows anew and tells nothing.
			check(w.t, newListWorker().read(ctx, w.s))
			wantSaid(w.t, w.s, film, "kept owner", "lost")
			w.lists("p", 1)
			w.read("p", 2)
		}, told{film: {"lost", "found-again"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newCopyWorld(t)
			tc.run(w)
			for title, want := range tc.want {
				got := wantSaid(t, w.s, title, append([]string{"kept owner"}, want...)...)
				for _, e := range got {
					if (e.Event == EventLost || e.Event == EventFoundAgain) && (e.Name == "" || e.Size == 0 || e.Service == "") {
						t.Errorf("%+v", e)
					}
				}
			}
		})
	}
}

// Of two accounts confirmed at the same moment the second sees what the
// first did, also where a title's copies are of different releases.
func TestHistoryTwoConfirmations(t *testing.T) {
	w := newCopyWorld(t)
	ctx := t.Context()
	same, other := core.MovieKey(1), core.MovieKey(2)
	w.keep(same, "", 1, "f")
	w.keep(other, "", 2, "f")
	w.keep(other, "hdr", 3, "f")
	w.put(1, "p", RoutePresent, "f")
	w.put(1, "q", RoutePresent, "f")
	w.put(2, "p", RoutePresent, "f")
	w.put(3, "q", RoutePresent, "f")
	w.read("p", 1)
	w.read("q", 1)
	must(w.db.ExecContext(ctx, `UPDATE keep_routes SET misses=1,first_miss_at=1`))
	must(w.db.ExecContext(ctx, `INSERT INTO keep_account_freezes(account_fp,frozen_at) VALUES('fp-p',7),('fp-q',8)`))
	w.overlap(func(s *Store) error { return w.confirm(s, "fp-p") }, func(s *Store) error { return w.confirm(s, "fp-q") })
	wantSaid(t, w.s, same, "kept owner", "lost")
	wantSaid(t, w.s, other, "kept owner", "kept owner", "lost")
	if got := said(historyOf(t, w.s, 0)); !slices.Equal(got, []string{"account-released confirmed", "account-released confirmed"}) {
		t.Fatal(got)
	}
}

// A reading that ends a freeze locks its holds before it writes any route,
// as PutRoute does: neither can wait for the other in turn.
func TestReadingLocksHoldsFirst(t *testing.T) {
	w := newCopyWorld(t)
	if store.DialectOf(w.db) != store.Postgres {
		t.Skip("SQLite has one writer")
	}
	ctx := t.Context()
	for i := 1; i <= 2; i++ {
		w.keep(core.MovieKey(int64(i)), "", i, "f")
		w.put(i, "p", RoutePresent, "f")
	}
	w.lose("p", 1)
	w.lists("p", 1)
	must(w.db.ExecContext(ctx, `UPDATE keep_routes SET misses=1,first_miss_at=1 WHERE status='present'`))
	must(w.db.ExecContext(ctx, `INSERT INTO keep_account_freezes(account_fp,frozen_at) VALUES('fp-p',7)`))
	blocker := must(w.db.BeginTx(ctx, nil))
	defer blocker.Rollback()
	must(blocker.ExecContext(ctx, `SELECT 1 FROM keep_holds WHERE content_key=? FOR UPDATE`, hash(1)))
	w.clock.db = w.clock.db.Add(accountInterval)
	start := must(w.s.StartRead(ctx, "p", "fp-p"))
	items := map[string]ListedCopy{"1": {Hash: hash(1), Status: RoutePresent}, "2": {Hash: hash(2), Status: RoutePresent}}
	done := make(chan error, 1)
	go func() {
		done <- w.s.CompleteRead(ctx, start, Listing{Items: items, CanMiss: true, Current: func() bool { return true }})
	}()
	for waiting := false; !waiting; {
		select {
		case err := <-done:
			t.Fatal("the reading took no lock of the hold", err)
		default:
		}
		check(t, w.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock')`).Scan(&waiting))
	}
	if _, err := blocker.ExecContext(ctx, `SELECT 1 FROM keep_routes FOR UPDATE NOWAIT`); err != nil {
		t.Error("the reading holds a route while it waits for a hold:", err)
	}
	check(t, blocker.Rollback())
	check(t, <-done)
	wantSaid(t, w.s, core.MovieKey(1), "kept owner", "lost", "found-again")
	wantSaid(t, w.s, 0, "account-released seen-again")
}

// A confirmation waits for a copy being written to the same release: what is
// there when it commits is not lost.
func TestHistoryCopyBesideConfirmation(t *testing.T) {
	w := newCopyWorld(t)
	film := core.MovieKey(1)
	w.keep(film, "", 1, "f")
	w.put(1, "p", RoutePresent, "f")
	w.read("p", 1)
	must(w.db.ExecContext(t.Context(), `UPDATE keep_routes SET misses=1,first_miss_at=1`))
	must(w.db.ExecContext(t.Context(), `INSERT INTO keep_account_freezes(account_fp,frozen_at) VALUES('fp-p',7)`))
	r := w.route(1, "q", RoutePresent, "f")
	w.overlap(func(s *Store) error { return s.PutRoute(t.Context(), r) }, func(s *Store) error { return w.confirm(s, "fp-p") })
	wantSaid(t, w.s, film, "kept owner")
}
