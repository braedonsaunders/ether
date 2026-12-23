package runner_test

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/match"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// repairWorld keeps episodes 1 and 2 of shows 1 to n, each show one torrent on an
// account, with everything between the runner and the provider's API as it is.
type repairWorld struct {
	*testing.T
	a        *countedAccount
	db       *sql.DB
	st       *keep.Store
	r        runner.Runner
	turn     func(context.Context) error // of the term
	start    func()
	known    bool
	key      string   // of the account in the settings
	others   []string // the other releases that every search finds, after the first
	searches int
}

func newRepairWorld(t *testing.T, kind string, shows int) *repairWorld {
	w := &repairWorld{T: t, known: true, key: "test-key-123", a: &countedAccount{kind: kind, pack: true, seen: map[string]int{}, sent: map[string]int{}, at: time.UnixMilli(1_900_000_000_000)}}
	ctx := t.Context()
	if w.db = store.OpenTest(t); store.DialectOf(w.db) != store.SQLite {
		t.Skip("what is sent does not depend on the database")
	}
	_, err := w.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS resolver_pins(rating_key BIGINT PRIMARY KEY, release_id TEXT NOT NULL, release_json TEXT NOT NULL, pinned_at BIGINT NOT NULL, last_status TEXT NOT NULL DEFAULT '', fallback INTEGER NOT NULL DEFAULT 0)`)
	check(t, err)
	_, err = w.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS catalog_titles(key BIGINT PRIMARY KEY, type TEXT NOT NULL DEFAULT 'movie', title TEXT NOT NULL DEFAULT '', year INTEGER NOT NULL DEFAULT 0,
 show_title TEXT NOT NULL DEFAULT '', season INTEGER NOT NULL DEFAULT 0, episode INTEGER NOT NULL DEFAULT 0)`)
	check(t, err)
	w.st = keep.NewStore(w.db, w.a.now)
	w.st.SetDatabaseClock(func(context.Context) (time.Time, error) { return w.a.now(), nil })
	v, err := vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: w.db})
	check(t, err)
	for i := range 40 { // other people's items
		w.a.add(fmt.Sprintf("%040x", 1<<30+i))
	}
	for show := 1; show <= shows; show++ {
		for ep := 1; ep <= 2; ep++ {
			k, err := w.st.Add(ctx, keep.Keep{TitleKey: core.EpisodeKey(int64(show), 1, ep), Profile: "HD"}, keep.Reason{Reason: "owner", Source: "1"})
			check(t, err)
			_, err = w.st.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd})
			check(t, err)
		}
	}
	const install = "0123456789abcdef0123456789abcdef"
	w.start = func() {
		svc := debrid.NewService(config.Debrid{Providers: []config.DebridProvider{{ID: "one", Kind: kind, Enabled: true, APIKey: w.key}}},
			debrid.Options{DB: w.db, InstallID: install, Now: w.a.now, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
				ProviderOptions: debrid.ProviderOptions{BaseURL: "https://provider.invalid", HTTPClient: &http.Client{Transport: w.a}, ReadyPolls: 1, PollInterval: time.Millisecond}})
		t.Cleanup(svc.Close)
		check(t, svc.SetKeepAdds(true, kind))
		w.st.SetRepairs(keep.RepairEnv{TakesAdds: svc.KeepTakesAdds, Takers: svc.KeepTakers, Proves: svc.KeepProvesAbsence})
		w.st.IndexList(func() keep.ListAccounts { return keep.ListAccounts{Configured: svc.KeepCredentials()} })
		yes := func() bool { return true }
		w.r = runner.Runner{Store: w.st, Enabled: yes, AddsOn: yes,
			Repairs: &runner.Repairs{Known: func(context.Context) (bool, error) { return w.known, nil }},
			NewPass: match.Sources{Store: w.st, Vault: v, InstallID: install, Download: yes,
				Title: func(_ context.Context, k core.RatingKey) (*core.Title, error) {
					return &core.Title{Key: k, Type: core.TypeEpisode, Title: "Show", Season: 1, Episode: k.Episode()}, nil
				},
				Search: func(_ context.Context, title *core.Title, _ string) ([]core.Release, error) {
					w.searches++
					found := []core.Release{{ID: "r", IndexerID: "idx", Name: "Show.S01.1080p", Size: 4_000_000_000, Protocol: core.ProtocolTorrent, InfoHash: showHash(title.Key)}}
					for i, hash := range w.others {
						found = append(found, core.Release{ID: fmt.Sprint("o", i), IndexerID: "idx", Name: "Show.S01.1080p.OTHER", Size: 4_000_000_000, Protocol: core.ProtocolTorrent, InfoHash: hash})
					}
					return found, nil
				},
				Inventories: svc.KeepInventories, Add: svc.AcquireForKeep, ResumeSelection: svc.ResumeKeepSelection,
				Claim: svc.ReadKeepClaim, RemovalStarted: svc.KeepAdoptionRemovalStarted,
			}.LeaderPass,
			Reconcile: &runner.Reconcile{Credentials: svc.KeepCredentials, Observe: svc.ObserveKeepAccount, RemovalStarted: svc.KeepAdoptionRemovalStarted,
				Evidence: match.ReconcileSources{Configured: svc.KeepAccountConfigured, Observe: svc.ObserveKeepAccount, Last: svc.LastKeepReading, Lookup: svc.LookupKeepItem, Claim: svc.ReadKeepClaim, Clock: w.st.DatabaseTime, Download: yes, Content: match.Content(v, nil)}.Pass}}
		w.turn = runner.Term(w.r, "node")
	}
	w.start()
	w.turns(time.Hour)
	if w.count(`SELECT COUNT(*) FROM keep_jobs WHERE status='done'`) != 2*shows || w.a.seen["add"] != shows {
		t.Fatalf("not kept: %v", w.a.seen)
	}
	w.searches = 0
	clear(w.a.sent)
	clear(w.a.seen)
	return w
}

// showHash is the torrent of an episode's show.
func showHash(k core.RatingKey) string { return fmt.Sprintf("%040x", k.TMDB()) }

func (w *repairWorld) count(q string) (n int) {
	w.Helper()
	check(w.T, w.db.QueryRowContext(w.Context(), q).Scan(&n))
	return n
}

// left says what became of the losses and of their jobs.
func (w *repairWorld) left() (out string) {
	w.Helper()
	check(w.T, w.db.QueryRowContext(w.Context(), `SELECT COALESCE((SELECT group_concat(cause||' '||why||' '||COALESCE(due,'work')) FROM keep_losses),'')||'; '||COALESCE((SELECT group_concat(status||' '||outcome||' '||reason||' '||attempts) FROM keep_jobs WHERE kind='put-back'),'')`).Scan(&out))
	return out
}

// turns has the leader take a turn every five minutes for a time, all in one term
// until the server starts again.
func (w *repairWorld) turns(d time.Duration) {
	w.Helper()
	for end := w.a.now().Add(d); w.a.now().Before(end); w.a.advance(5 * time.Minute) {
		if err := w.turn(w.Context()); err != nil && !w.a.broken {
			w.Fatal(err)
		}
	}
}

// A torrent that is deleted at the provider is back without anybody asking: one
// add, no search, both of its episodes. Neither a restart nor another leader
// makes a second add.
func TestLostCopyComesBack(t *testing.T) {
	for _, kind := range []string{config.DebridRealDebrid, config.DebridAllDebrid, config.DebridTorBox} {
		t.Run(kind, func(t *testing.T) {
			w := newRepairWorld(t, kind, 6)
			hash := showHash(core.EpisodeKey(3, 1, 1))
			w.a.remove(hash)
			for range 5 { // it is gone after two readings, six hours apart
				w.turns(9 * time.Hour)
				w.start()
			}
			if w.searches != 0 || w.a.seen["add"] != 1 || w.a.sent[hash] != 1 {
				t.Errorf("%d searches, sent %v; %s", w.searches, w.a.sent, w.left())
			}
			if n := w.count(`SELECT COUNT(*) FROM keep_losses WHERE ended IS NOT NULL AND why='back'`); n != 2 || w.count(`SELECT COUNT(*) FROM keep_losses`) != 2 {
				t.Errorf("%d of 2 losses ended", n)
			}
			if n := w.count(`SELECT COUNT(*) FROM keep_bindings b WHERE EXISTS(SELECT 1 FROM keep_routes r WHERE r.hold_id=b.hold_id AND r.status='present')`); n != 12 {
				t.Errorf("%d of 12 titles have a copy", n)
			}
		})
	}
}

// The torrent that was deleted is refused when it is put back: its episodes get
// another release, with one add, and the dead one is not sent again, over restarts
// and days. Without another release nothing is sent, and they are searched for at
// their ordinary times.
func TestLostCopyGetsAnother(t *testing.T) {
	for _, found := range []bool{true, false} {
		t.Run(fmt.Sprintf("found %t", found), func(t *testing.T) {
			w := newRepairWorld(t, config.DebridRealDebrid, 6)
			hash, other := showHash(core.EpisodeKey(3, 1, 1)), fmt.Sprintf("%040x", 1<<20)
			w.a.remove(hash)
			if w.a.dead = map[string]bool{hash: true}; found {
				w.others = []string{other}
			}
			for range 8 {
				w.turns(9 * time.Hour)
				w.start()
			}
			back, sent, most := 0, 0, 2*3*4 // two titles, a search every six hours for three days
			if found {
				back, sent, most = 2, 1, 2
			}
			if w.a.sent[hash] != 1 || w.a.sent[other] != sent || w.a.seen["add"] != 1+sent || w.searches == 0 || w.searches > most {
				t.Errorf("%d searches, sent %v; %s", w.searches, w.a.sent, w.left())
			}
			if n := w.count(`SELECT COUNT(*) FROM keep_losses WHERE ended IS NOT NULL`); n != back {
				t.Errorf("%d of %d losses ended; %s", n, back, w.left())
			}
			if n := w.count(`SELECT COUNT(*) FROM keep_bindings b JOIN keep_holds h ON h.id=b.hold_id WHERE h.content_key='` + other + `'`); n != back {
				t.Errorf("%d titles have the other release", n)
			}
			if n := w.count(`SELECT COUNT(*) FROM keep_history WHERE event='repair-another' AND result='given-up'`); n != 2 {
				t.Errorf("the history tells of %d that went on", n)
			}
		})
	}
}

// The lost torrent is refused, and so are the twelve best releases beside it. A title
// tries ten of them, then the others a week later, each once, and has the thirteenth
// then. The lost one is asked for again after its seven days.
func TestManyRefused(t *testing.T) {
	w := newRepairWorld(t, config.DebridRealDebrid, 6)
	hash := showHash(core.EpisodeKey(3, 1, 1))
	w.a.remove(hash)
	w.a.dead = map[string]bool{hash: true}
	for i := range 13 {
		w.others = append(w.others, fmt.Sprintf("%040x", 1<<20+i))
		w.a.dead[w.others[i]] = i < 12
	}
	adds, searches := 0, 0
	for day := 1; day <= 10; day++ {
		w.turns(24 * time.Hour)
		w.start()
		t.Logf("day %d: %d adds, %d searches", day, w.a.seen["add"]-adds, w.searches-searches)
		adds, searches = w.a.seen["add"], w.searches
	}
	good := w.others[12]
	for hash, n := range w.a.sent {
		if most := map[bool]int{true: 1, false: 2}[hash == good]; n > most {
			t.Errorf("%s was sent %d times", hash, n)
		}
	}
	if n := w.count(`SELECT COUNT(*) FROM keep_bindings b JOIN keep_holds h ON h.id=b.hold_id WHERE h.content_key='` + good + `'`); n != 2 || w.a.sent[good] != 1 {
		t.Errorf("%d of 2 titles have the good one; sent %v; %s", n, w.a.sent, w.left())
	}
	if n := w.count(`SELECT COUNT(*) FROM keep_losses WHERE ended IS NULL`); n != 0 {
		t.Errorf("%d losses are open", n)
	}
}

// What the repair of a lost copy costs in readings of the list, beside those the
// account has anyway.
func TestRepairReadings(t *testing.T) {
	lists := func(lose bool) int {
		w := newRepairWorld(t, config.DebridRealDebrid, 6)
		if lose {
			w.a.remove(showHash(core.EpisodeKey(3, 1, 1)))
		}
		w.turns(36 * time.Hour)
		if w.a.seen["add"] == 1 != lose {
			t.Fatalf("sent %v", w.a.sent)
		}
		return w.a.seen["list"]
	}
	without, with := lists(false), lists(true)
	t.Logf("%d readings without a loss, %d with one", without, with)
	if with > without+2 {
		t.Errorf("%d readings more", with-without)
	}
}

// An account that is emptied, belongs to somebody else or answers nonsense is no
// reason to add anything, and neither is a loss while an older server is there.
func TestNoRepair(t *testing.T) {
	const shows = 12
	for _, tc := range []struct {
		name string
		do   func(w *repairWorld)
		sure string // what shows that it was noticed
	}{
		{"emptied", func(w *repairWorld) {
			for i := range w.a.rows {
				w.a.rows[i] = ""
			}
		}, `SELECT COUNT(*) FROM keep_account_freezes`},
		{"another account", func(w *repairWorld) {
			w.a.user, w.key = "somebody", "test-key-456"
			for i := range w.a.rows {
				w.a.rows[i] = ""
			}
			w.start()
		}, `SELECT COUNT(*) FROM keep_identities WHERE account_fp NOT IN (SELECT account_fp FROM keep_routes)`},
		{"nonsense", func(w *repairWorld) { w.a.broken = true }, `SELECT 1-COUNT(*) FROM keep_account_reads WHERE complete_at>0`},
		{"an older server", func(w *repairWorld) {
			w.known = false
			w.a.remove(showHash(core.EpisodeKey(3, 1, 1)))
		}, `SELECT COUNT(*) FROM keep_losses WHERE ended IS NULL AND cause='gone' AND why='older-server'`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newRepairWorld(t, config.DebridRealDebrid, shows)
			tc.do(w)
			for range 3 {
				w.turns(9 * time.Hour)
				w.start()
			}
			if w.a.seen["add"] != 0 || w.searches != 0 || w.count(`SELECT COUNT(*) FROM keep_jobs WHERE kind='put-back'`) != 0 {
				t.Errorf("sent %v, %d searches", w.a.sent, w.searches)
			}
			if w.a.seen["list"] == 0 || w.count(tc.sure) == 0 {
				t.Errorf("nothing was noticed: %v %s", w.a.seen, w.left())
			}
		})
	}
}

// What was sent and is still on its way is waited for, over restarts too, and is
// bound when it is there: nothing is sent beside it.
func TestLostCopyDownloads(t *testing.T) {
	w := newRepairWorld(t, config.DebridRealDebrid, 6)
	w.a.remove(showHash(core.EpisodeKey(3, 1, 1)))
	w.a.slow = 1000 + len(w.a.rows)
	for range 2 {
		w.turns(9 * time.Hour)
		w.start()
	}
	if w.a.seen["add"] != 1 || w.count(`SELECT COUNT(*) FROM keep_losses WHERE ended IS NULL AND due IS NULL`) != 2 || w.count(`SELECT COUNT(*) FROM keep_jobs WHERE kind='put-back'`) != 1 {
		t.Fatalf("on its way: sent %v; %s", w.a.sent, w.left())
	}
	w.a.slow = 0
	w.turns(12 * time.Hour)
	if w.a.seen["add"] != 1 || w.count(`SELECT COUNT(*) FROM keep_losses WHERE why='back'`) != 2 {
		t.Errorf("there: sent %v; %s", w.a.sent, w.left())
	}
}

// An account that says nothing definite about the lost item gets no add, and the
// job does not wait for it for ever. Where nothing proves that an item is gone,
// nothing is lost.
func TestRepairWithoutAnAnswer(t *testing.T) {
	w := newRepairWorld(t, config.DebridRealDebrid, 6)
	w.a.remove(showHash(core.EpisodeKey(3, 1, 1)))
	w.a.vague = true
	w.turns(18 * time.Hour)
	// The title that leads waits for the answer; the other one says that it waits
	// for that title, and when that asks again. When it does is chance, so turns
	// are taken until that lies ahead.
	var asks int64
	for n := 0; asks <= w.a.now().UnixMilli(); n++ {
		if n == 50 {
			t.Fatalf("it does not wait: %s", w.left())
		}
		w.turns(5 * time.Minute)
		check(t, w.db.QueryRowContext(w.Context(), `SELECT COALESCE(MAX(due_at),0) FROM keep_jobs WHERE kind='put-back' AND status='waiting'`).Scan(&asks))
	}
	waits := map[string]int{}
	page, err := w.st.Page(w.Context(), 0, 50, keep.Evidence{})
	check(t, err)
	for _, k := range page.Keeps {
		for _, row := range k.Rows {
			if l := row.Loss; l != nil {
				waits[fmt.Sprintf("%s %t", l.Waits, l.Next.UnixMilli() == asks)]++
			}
		}
	}
	if fmt.Sprint(waits) != "map[ false:1 with-pack true:1]" {
		t.Errorf("they wait for %v; %s", waits, w.left())
	}
	w.turns(30 * time.Hour)
	if w.a.seen["add"] != 0 || w.count(`SELECT COUNT(*) FROM keep_jobs WHERE kind='put-back' AND status='failed'`) == 0 {
		t.Errorf("sent %v; %s", w.a.sent, w.left())
	}
	w.a.vague = false
	w.turns(48 * time.Hour)
	if w.a.seen["add"] != 1 || w.count(`SELECT COUNT(*) FROM keep_losses WHERE why='back'`) != 2 {
		t.Errorf("then: sent %v; %s", w.a.sent, w.left())
	}
	w = newRepairWorld(t, config.DebridOffcloud, 6)
	w.a.remove(showHash(core.EpisodeKey(3, 1, 1)))
	w.turns(36 * time.Hour)
	if w.a.seen["add"] != 0 || w.count(`SELECT COUNT(*) FROM keep_losses`) != 0 {
		t.Errorf("Offcloud: sent %v; %s", w.a.sent, w.left())
	}
}
