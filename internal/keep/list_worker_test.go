package keep

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// Whatever happens to the list's writes, a title that becomes Ready is held
// for Play as soon as the record has read it.
func TestListNeverHoldsUpPlay(t *testing.T) {
	for name, write := range map[string]func(context.Context) error{
		"fails": func(context.Context) error { return errors.New("no write") },
		"hangs": func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() },
	} {
		t.Run(name, func(t *testing.T) {
			w, _ := newListWorld(t)
			w.readyFilm(1, "p", "a")
			m := &Mirror{Configured: w.configured, now: func() time.Time { return testEpoch }}
			defer m.Attach(w.s, nil, nil)()
			writes, never := make(chan struct{}, 1), make(chan time.Time)
			m.list.write = func(ctx context.Context, _ *Store, _ []int64) error {
				select {
				case writes <- struct{}{}:
				default:
				}
				return write(ctx)
			}
			m.list.timer = func(time.Duration) <-chan time.Time { return never }
			must(w.db.ExecContext(t.Context(), `UPDATE keep_list SET size=1`))
			ctx, stop := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() { defer close(done); m.Run(ctx, w.s, nil, nil) }()
			defer func() { stop(); <-done }()
			<-writes
			film, _ := w.readyFilm(2, "p", "a")
			for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(time.Millisecond) {
				if _, ok := m.Lookup(film.TitleKey, AutoSlot); ok {
					break
				} else if time.Now().After(deadline) {
					t.Fatalf("not held for Play: %+v", m.Status())
				}
			}
			if st := m.Status(); st.Failures != 0 || st.Failing != 0 {
				t.Errorf("the list's failure is the record's: %+v", st)
			}
		})
	}
}

// A record removed from the vault, and stored again, moves the title on the
// list, by what the vault itself tells.
func TestListFollowsVault(t *testing.T) {
	w := newReadyWorld(t)
	nameTables(t, w.db)
	ctx := t.Context()
	w.s.IndexList(func() ListAccounts { return ListAccounts{Configured: w.configured()} })
	w.account("p", "cred", "a")
	m := w.mirror()
	lib := must(vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: w.db, HealthChanged: func(k vault.Key) { m.MarkVault(string(k)) }}))
	torrent := vault.PutRequest{Torrent: &vault.Torrent{InfoHash: hashOf(1), Files: []vault.TorrentFile{{Path: "movie", Size: 1024}}}}
	key := must(lib.Put(ctx, torrent))
	k := must(w.s.Add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner))
	h := must(w.s.PutHold(ctx, Hold{ReleaseID: "rel1", Protocol: core.ProtocolTorrent, ContentKey: hashOf(1), VaultKey: string(key)}))
	check(t, w.s.PutRoute(ctx, Route{HoldID: h.ID, ProviderID: "p", AccountFP: "a", ItemID: "item1", Origin: OriginMatched, Status: RoutePresent, Selection: Selection{All: true}, SeenAt: testEpoch}))
	w.bind(k, h, true)
	w.rebuild(m)
	ready := func(when string, want int) {
		t.Helper()
		w.exact(when)
		if l := w.query("", "ready", "", "", 1, 1); l.Total != want {
			t.Errorf("%s: %d ready, want %d", when, l.Total, want)
		}
	}
	ready("stored", 1)
	check(t, lib.Purge(ctx, key))
	w.follow(m)
	ready("purged", 0)
	must(lib.Put(ctx, torrent))
	w.follow(m)
	ready("stored again", 1)
	// Storing it once more changes nothing: Play has it all the time.
	must(lib.Put(ctx, torrent))
	if _, ok := m.Lookup(k.TitleKey, AutoSlot); !ok || m.hasWork() || m.hinted.Load() {
		t.Error("an ordinary store of a kept release hides it from Play")
	}
}

// Rows written from accounts that changed before the commit are read again
// after it: the full read the change itself asked for can have passed them.
func TestListAccountsChangeDuringWrite(t *testing.T) {
	w, m := newListWorld(t)
	film, _ := w.readyFilm(1, "p", "a")
	defer m.Attach(w.s, nil, nil)()
	w.rebuild(m)
	w.creds["p"] = "rotated"
	accounts := w.s.changes.accounts
	reads := 0
	w.s.IndexList(func() ListAccounts {
		a := accounts()
		if reads++; reads == 1 {
			a.Configured["p"] = "cred" // read before the change
		}
		return a
	})
	check(t, w.s.RefreshList(t.Context(), []int64{film.ID}))
	if !m.list.full {
		t.Fatal("no full read follows")
	}
	check(t, m.list.read(t.Context(), w.s))
	w.exact("after the change")
	check(t, w.s.RefreshList(t.Context(), []int64{film.ID}))
	if m.list.full {
		t.Fatal("a full read for accounts that did not change")
	}
}

// A write too large to index itself says so in its own transaction: the
// next read of any server is a full one, though nobody remembers the write.
// One that commits while a full read runs needs another.
func TestListLargeWrite(t *testing.T) {
	w, _ := newListWorld(t)
	ctx := t.Context()
	var ids []int64
	for n := range listInline + 1 {
		ids = append(ids, must(w.s.Add(ctx, Keep{TitleKey: core.MovieKey(int64(n + 1))}, owner)).ID)
	}
	large := func() {
		must(w.db.ExecContext(ctx, `UPDATE keep_list SET size=1`))
		check(t, w.s.tx(ctx, func(tx *sql.Tx) error {
			for _, id := range ids {
				w.s.WithTx(tx).touchKeep(id)
			}
			return nil
		}))
	}
	due := func() bool {
		asked, done, err := w.s.listReads(ctx)
		check(t, err)
		return asked > done
	}
	large()
	l, writes := newListWorker(), 0
	l.hear(false, ids[0])
	refresh := l.write
	l.write = func(ctx context.Context, s *Store, ids []int64) error {
		if writes++; writes == 2 {
			large() // the first page is read and written already
		}
		return refresh(ctx, s, ids)
	}
	if !due() {
		t.Fatal("the write asks for no full read")
	}
	check(t, l.read(ctx, w.s))
	if writes < 3 || due() {
		t.Fatalf("a write during the full read is forgotten: %d writes, due %v", writes, due())
	}
	w.exact("read")
}

// The first keep of a server that knows no list is heard on one that had
// nothing to keep.
func TestListFirstKeepElsewhere(t *testing.T) {
	w, m := newListWorld(t)
	ctx := t.Context()
	hub := clusterbus.NewHub()
	bus := hub.Node("this")
	defer m.listen(bus, nil)()
	if !m.noKeeps.Load() {
		t.Fatal("not idle")
	}
	must(w.db.ExecContext(ctx, `INSERT INTO keep_titles(id,title_key,profile,created_at,updated_at) VALUES(900,?,'HD',0,0)`, core.MovieKey(9)))
	must(w.db.ExecContext(ctx, `INSERT INTO keep_bindings(keep_id,title_key) VALUES(900,?)`, core.MovieKey(9)))
	check(t, hub.Node("other").Publish(ctx, MirrorTopic, clusterbus.Tag("other", []byte(EvidenceKeep(900)))))
	w.follow(m)
	w.exact("heard")
	if l := w.query("", "", "", "", 1, 1); l.Total != 1 {
		t.Fatalf("%d titles", l.Total)
	}
}

// Every server hears of a change; one that finds the rows right, or already
// gone, writes nothing.
func TestListWritesOnce(t *testing.T) {
	w, m := newListWorld(t)
	defer m.Attach(w.s, nil, nil)()
	film, _ := w.readyFilm(1, "p", "a")
	gone := must(w.s.Add(t.Context(), Keep{TitleKey: core.MovieKey(2)}, owner))
	must(w.s.RemoveReason(t.Context(), gone.ID, owner))
	m.list.write = func(_ context.Context, _ *Store, ids []int64) error {
		t.Errorf("writes %v again", ids)
		return nil
	}
	w.follow(m)
	m.Mark(EvidenceKeep(film.ID), EvidenceKeep(gone.ID))
	w.follow(m)
	heard := false
	defer w.s.OnListChange(func() { heard = true })()
	check(t, w.s.RefreshList(t.Context(), []int64{film.ID, gone.ID}))
	if heard {
		t.Error("a write that changes no row is told")
	}
	w.exact("end")
}

// The usual order is read from its index, both ways, at any size.
func listKeptPlans(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, dir := range []string{"asc", "desc"} {
		q, args := must(NewListQuery("", "", "", dir, false)).pageSQL(store.DialectOf(db), 3, 50)
		if plan := explain(t, db, q, args); !strings.Contains(plan, "keep_list_kept") || strings.Contains(plan, "TEMP B-TREE") || strings.Contains(plan, "Sort") {
			t.Errorf("%s is sorted:\n%s", dir, plan)
		}
	}
}

// A reading that freezes an account, and the one that frees it, are told
// though no title moves.
func TestListTellsOfFreeze(t *testing.T) {
	ctx := t.Context()
	s, db, clock := newTestStore(t)
	nameTables(t, db)
	s.IndexList(func() ListAccounts { return ListAccounts{Configured: map[string]string{"p": "cred"}} })
	heard := 0
	defer s.OnListChange(func() { heard++ })()
	lost, seen := observed(nil), observed(nil)
	for i := range 4 {
		id := string(rune('1' + i))
		_, h := trackedCopy(t, s, i+1, "p", "a", id)
		seen.Items[id] = ListedCopy{Hash: h.ContentKey, Status: RoutePresent}
		if i == 0 {
			lost.Items[id] = seen.Items[id]
		}
	}
	for i, step := range []struct {
		items Listing
		want  int
	}{{lost, 0}, {lost, 1}, {lost, 0}, {seen, 1}} {
		clock.db = clock.db.Add(accountInterval)
		heard = 0
		check(t, s.CompleteRead(ctx, must(s.StartRead(ctx, "p", "a")), step.items))
		if heard != step.want {
			t.Errorf("reading %d: %d changes, want %d", i+1, heard, step.want)
		}
	}
}

// Accounts that change during a full read have it made again, and only that
// one counts.
func TestListAccountsChangeDuringFullRead(t *testing.T) {
	w, m := newListWorld(t)
	ctx := t.Context()
	w.readyFilm(1, "p", "a")
	must(w.db.ExecContext(ctx, `UPDATE keep_list_reads SET asked=asked+1`))
	must(w.db.ExecContext(ctx, `UPDATE keep_list SET size=1`))
	refresh := m.list.write
	m.list.write = func(ctx context.Context, s *Store, ids []int64) error {
		err := refresh(ctx, s, ids)
		w.creds["p"] = "rotated"
		return err
	}
	check(t, m.list.read(ctx, w.s))
	w.exact("after the change")
	if asked, done, err := w.s.listReads(ctx); err != nil || asked != done {
		t.Errorf("asked %d, done %d, %v", asked, done, err)
	}
}

// A change of everything asks for a full read in its own transaction, so a
// server that stops right after it loses nothing.
func TestListChangeOfEverything(t *testing.T) {
	w, _ := newListWorld(t)
	ctx := t.Context()
	check(t, w.s.RememberAccount(ctx, "p", "cred", "another-user", func() bool { return true }))
	if asked, done, err := w.s.listReads(ctx); err != nil || asked <= done {
		t.Errorf("changed user: asked %d, done %d, %v", asked, done, err)
	}
	check(t, newListWorker().read(ctx, w.s))
	must(w.db.ExecContext(ctx, `INSERT INTO keep_account_freezes(account_fp,frozen_at) VALUES('b',?)`, ms(testEpoch)))
	check(t, Service{Store: w.s}.ConfirmAccountLoss(ctx, Principal{Owner: true}, "b", testEpoch))
	if asked, done, err := w.s.listReads(ctx); err != nil || asked <= done {
		t.Errorf("confirmed loss: asked %d, done %d, %v", asked, done, err)
	}
}

// A title is taken off the list while another writer has its first row not
// committed: the row does not outlive the keep.
func TestListKeepEndsDuringFirstRow(t *testing.T) {
	if os.Getenv(store.TestPostgresEnv) == "" {
		t.Skip("SQLite runs one writer at a time")
	}
	w, _ := newListWorld(t)
	ctx := t.Context()
	k := must(w.s.Add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner))
	must(w.db.ExecContext(ctx, `DELETE FROM keep_list`))
	written, commit := make(chan struct{}), make(chan struct{})
	remove := w.s.OnEvidenceTx(func(context.Context, *sql.Tx, []string) error {
		close(written) // the row is written, the transaction still open
		<-commit
		return nil
	})
	first := make(chan error, 1)
	go func() {
		first <- w.s.tx(ctx, func(tx *sql.Tx) error { return w.s.WithTx(tx).evidence(ctx, tx, EvidenceKeep(k.ID)) })
	}()
	<-written
	remove()
	ended := make(chan error, 1)
	go func() { _, err := w.s.RemoveReason(ctx, k.ID, owner); ended <- err }()
	for waiting := false; !waiting && len(ended) == 0; time.Sleep(time.Millisecond) {
		check(t, w.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock')`).Scan(&waiting))
	}
	close(commit)
	check(t, <-first)
	check(t, <-ended)
	w.exact("ended")
	if l := w.query("", "", "", "", 1, 1); l.Total != 0 {
		t.Errorf("%d titles", l.Total)
	}
}
