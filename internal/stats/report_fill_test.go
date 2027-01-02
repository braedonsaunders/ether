package stats

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// reportFixture is a database of plays over hours, midnights and still running, and what
// its report says.
type reportFixture struct {
	t   *testing.T
	db  *sql.DB
	svc *Service
	day time.Time
}

func newReportFixture(t *testing.T, plays int) *reportFixture {
	t.Helper()
	f := &reportFixture{t: t, db: store.OpenTest(t), day: time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)}
	f.svc = New(f.db, Options{Now: func() time.Time { return f.day.AddDate(0, 0, 70) }})
	t.Cleanup(func() { _ = f.svc.Close(context.Background()) })
	tx, err := f.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for n := range plays {
		f.insert(tx, fmt.Sprintf("play-%05d", n*2), n)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *reportFixture) insert(to interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, id string, n int) {
	f.t.Helper()
	started := f.day.Add(time.Duration(n) * 17 * time.Minute).Unix()
	ended := started + int64(n%200)*60
	if n%97 == 0 {
		ended = 0
	}
	channel, title, key := "", fmt.Sprint("Title ", n%40), n%40
	if n%11 == 0 {
		channel, title, key = fmt.Sprint("channel-", n%3), fmt.Sprint("Show ", n), 0
	}
	if n%13 == 0 {
		title = fmt.Sprint("Renamed ", n%40, " ", n%2)
	}
	if _, err := to.ExecContext(f.t.Context(), `INSERT INTO stats_plays(id,user_id,rating_key,username,title,platform,device,decision,started,updated,ended,watched_ms,bytes,completed,pictured,played,origin,uhd,hdr,remote,channel_id,channel_name)
		VALUES(?,?,?,?,?,?,'Device','directplay',?,?,?,?,?,?,?,1,?,?,?,?,?,?)`, id, 1+n%4, key, fmt.Sprint("viewer ", n%4, n%2000/1999), title, fmt.Sprint("platform ", n%3),
		started, started, ended, n%7*60000, n%5*1000000, n%2, min(n%9, 1), fmt.Sprint("source ", n%3), n%2, n%3%2, n%5%2, channel, channel); err != nil {
		f.t.Fatal(err)
	}
}

func (f *reportFixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.db.ExecContext(f.t.Context(), query, args...); err != nil {
		f.t.Fatalf("%.80s: %v", query, err)
	}
}

// unfilled is the database as v0.4.1 leaves it, right before the fill.
func (f *reportFixture) unfilled() {
	f.t.Helper()
	for _, r := range reportRollups {
		f.exec(`DELETE FROM ` + r.name)
	}
	f.exec(`UPDATE stats_report_fill SET last=NULL,done=0`)
	f.exec(`DELETE FROM schema_migrations WHERE component=?`, reportBackfill)
}

func (f *reportFixture) report() string {
	f.t.Helper()
	end := f.day.AddDate(0, 0, 70)
	var all []Summary
	for _, window := range [][2]time.Time{
		{f.day.Add(-time.Hour), end}, {f.day.Add(26*time.Hour + 13*time.Minute), f.day.Add(75 * time.Hour)}, {f.day.AddDate(0, 0, 20), f.day.AddDate(0, 0, 21)},
	} {
		for _, user := range []int64{0, 2} {
			sum, err := f.svc.Summary(f.t.Context(), window[0], window[1], user, 120)
			if err != nil {
				f.t.Fatal(err)
			}
			all = append(all, sum)
		}
	}
	raw, _ := json.MarshalIndent(all, "", " ")
	return string(raw)
}

// totalsEqualPlays compares the report from the totals with the one from the plays. The
// fill must not have been asked for before: that it is ready is remembered.
func (f *reportFixture) totalsEqualPlays() (report string) {
	f.t.Helper()
	f.exec(`DELETE FROM schema_migrations WHERE component=?`, reportBackfill)
	plays := f.report()
	f.exec(`INSERT INTO schema_migrations(component,version) VALUES(?,1)`, reportBackfill)
	if ready, err := f.svc.reportReady(f.t.Context()); err != nil || !ready {
		f.t.Fatal("the totals are not ready", err)
	}
	if totals := f.report(); totals != plays {
		f.t.Errorf("from the totals\n%s\nfrom the plays\n%s", totals, plays)
	}
	return plays
}

// The totals of the report are filled after the server listens, while plays come in,
// change and go. The report says the same before, during and after, also when a chunk
// ends halfway.
func TestReportSaysTheSameWhileItsTotalsAreFilled(t *testing.T) {
	ctx := t.Context()
	f := newReportFixture(t, 5000)
	f.unfilled()
	before := f.report()
	chunk := reportFillChunk(store.DialectOf(f.db) == store.Postgres)
	step := func(cursor string, ends bool) (next string, done bool) {
		t.Helper()
		tx, err := f.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if next, done, err = chunk(ctx, tx, cursor); err != nil {
			t.Fatal(err)
		}
		if ends {
			return cursor, false // the server ends here
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		return next, done
	}
	cursor, done, chunks := "", false, 0
	for ; !done; chunks++ {
		step(cursor, true)
		cursor, done = step(cursor, false)
		if chunks == 0 && f.report() != before {
			t.Error("the report changed after the first chunk")
		}
		// On both sides of where it stands.
		id := func(n int) string { return fmt.Sprintf("play-%05d", n+chunks*2) }
		f.insert(f.db, id(1), 6000+chunks)
		f.insert(f.db, id(9001), 7000+chunks)
		f.exec(`UPDATE stats_plays SET watched_ms=watched_ms+60000,ended=started+7200,title='Again',completed=1 WHERE id IN (?,?)`, id(100), id(9100))
		f.exec(`DELETE FROM stats_plays WHERE id IN (?,?)`, id(200), id(9200))
		f.exec(`UPDATE stats_plays SET pictured=0,bytes=0,watched_ms=0,completed=0 WHERE id IN (?,?)`, id(300), id(9300))
	}
	if chunks < 3 {
		t.Fatalf("filled in %d chunks", chunks)
	}
	if f.totalsEqualPlays() == before {
		t.Error("the plays of meanwhile change nothing")
	}
	f.exec(`DELETE FROM stats_plays`)
	for _, r := range reportRollups {
		var left int
		if err := f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+r.name).Scan(&left); err != nil || left != 0 {
			t.Errorf("%s has %d rows without a play, %v", r.name, left, err)
		}
	}
}

// betaInsertTrigger is the trigger of r for new plays as the betas made it: it counts
// every play.
func (f *reportFixture) betaInsertTrigger(r reportRollup) string {
	f.t.Helper()
	name := r.name + "_insert"
	query, covered := `SELECT sql FROM sqlite_schema WHERE name=?`, " WHEN "+reportCovered("NEW.id")
	if store.DialectOf(f.db) == store.Postgres {
		query, covered = `SELECT pg_get_functiondef(CAST(? AS regproc))||';CREATE TRIGGER `+name+` AFTER INSERT ON stats_plays REFERENCING NEW TABLE AS added FOR EACH STATEMENT EXECUTE FUNCTION `+name+`();'`, " WHERE "+reportCovered("added.id")
	}
	var trigger string
	if err := f.db.QueryRowContext(f.t.Context(), query, name).Scan(&trigger); err != nil {
		f.t.Fatal(err)
	}
	if !strings.Contains(trigger, covered) {
		f.t.Fatalf("%s doesn't keep to the line: %s", name, trigger)
	}
	return strings.Replace(trigger, covered, "", 1)
}

// A start that ends between the tables and their triggers begins the fill only when the
// next one has made them. The betas' triggers, which know nothing of the fill, go.
func TestReportFillWaitsForItsTriggers(t *testing.T) {
	ctx := t.Context()
	for name, beta := range map[string]bool{"no triggers yet": false, "the betas' triggers": true} {
		t.Run(name, func(t *testing.T) {
			f := newReportFixture(t, 300)
			old := ""
			if beta {
				old = f.betaInsertTrigger(reportViewers)
			}
			for _, r := range reportRollups {
				for _, op := range []string{"insert", "update", "delete"} {
					drop := `DROP TRIGGER ` + r.name + `_` + op
					if store.DialectOf(f.db) == store.Postgres {
						drop += ` ON stats_plays`
					}
					f.exec(drop)
				}
			}
			f.exec(`DELETE FROM schema_migrations WHERE component='stats_report_rollup' AND version=2`)
			if beta {
				// Their tables are full, and there is no line.
				f.exec(`DROP TABLE stats_report_fill`)
				f.exec(old)
			} else {
				f.unfilled()
				f.exec(`INSERT INTO schema_migration_progress(component,version,cursor) VALUES(?,1,'pending')`, reportBackfill)
			}
			if err := store.Migrate(ctx, f.db); err != nil {
				t.Fatal(err)
			}
			f.betaInsertTrigger(reportViewers) // fails if the one that is there now is still theirs
			f.insert(f.db, "play-00001", 400)
			f.exec(`UPDATE stats_plays SET watched_ms=watched_ms+60000,ended=started+7200 WHERE id='play-00100'`)
			f.exec(`DELETE FROM stats_plays WHERE id='play-00200'`)
			f.totalsEqualPlays()
		})
	}
	var after bool
	for _, m := range store.MigrationScripts(map[string]int{}) {
		if m.Component == "stats_report_rollup" && m.Version == 2 {
			after = true
		}
		if m.Component == reportBackfill && !after {
			t.Error("the fill stands before its triggers")
		}
	}
}
