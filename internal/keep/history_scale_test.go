package keep

import (
	"database/sql"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// TestHistoryScale logs what confirming the loss of
// ETHER_KEEP_HISTORY_SCALE titles costs, and what a walk over 100 events of
// each costs when nothing goes.
func TestHistoryScale(t *testing.T) {
	n, _ := strconv.Atoi(os.Getenv("ETHER_KEEP_HISTORY_SCALE"))
	if n == 0 {
		t.Skip("set ETHER_KEEP_HISTORY_SCALE to a number of titles")
	}
	s, db, _ := newTestStore(t)
	ctx := t.Context()
	exec := func(q string, args ...any) {
		t.Helper()
		must(db.ExecContext(ctx, q, args...))
	}
	useAccounts(t, s, db, map[string]string{"p": "fp-a"})
	const num = `WITH RECURSIVE a(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM a WHERE n<?) `
	first := int64(core.MovieKey(1)) - 1
	check(t, s.tx(ctx, func(tx *sql.Tx) error {
		for _, q := range []struct {
			q    string
			args []any
		}{
			{num + `INSERT INTO keep_titles(title_key,scope,slot,profile,monitor,target_providers,revision,created_at,updated_at) SELECT n+CAST(? AS BIGINT),'title','auto','','{}','[]',1,1,1 FROM a`, []any{n, first}},
			{num + `INSERT INTO keep_holds(id,protocol,content_key,name,size,created_at) SELECT n,'torrent','c'||n,'Some.Film.2029.1080p.WEB.H264-GROUP',9,1 FROM a`, []any{n}},
			{`INSERT INTO keep_bindings(keep_id,title_key,hold_id,file_path,file_size) SELECT id,title_key,title_key-CAST(? AS BIGINT),'f.mkv',1 FROM keep_titles`, []any{first}},
			{num + `INSERT INTO keep_routes(hold_id,provider_id,account_fp,item_id,origin,status,misses,updated_at,next_due,first_miss_at,selection) SELECT n,'p','fp-a','i'||n,'matched','present',1,1,1,1,'{"paths":["f.mkv"]}' FROM a`, []any{n}},
			{`INSERT INTO keep_account_freezes(account_fp,frozen_at) VALUES('fp-a',7)`, nil},
			{num + `INSERT INTO keep_history(title_key,event,at,first_at,name) SELECT n+CAST(? AS BIGINT),'searched',b.m,b.m,'Some.Film.2029.1080p.WEB.H264-GROUP' FROM a,(SELECT 1 AS m UNION ALL SELECT 2 UNION ALL SELECT 3 UNION ALL SELECT 4 UNION ALL SELECT 5) b`, []any{n, first}},
		} {
			if _, err := tx.ExecContext(ctx, q.q, q.args...); err != nil {
				t.Fatal(q.q, err)
			}
		}
		return nil
	}))
	exec(`ANALYZE`)
	set := setOf(t, s, "fp-a")
	at := time.Now()
	check(t, Service{Store: s}.ConfirmAccountLoss(ctx, Principal{ID: 3, Owner: true}, "fp-a", set))
	took := time.Since(at)
	var lost int
	check(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_history WHERE event='lost'`).Scan(&lost))
	if lost != n {
		t.Fatalf("%d of %d told", lost, n)
	}
	t.Logf("%s: confirming the loss of %d titles %v", store.DialectOf(db), n, took)

	insertHistory(t, db, n, historyRows-7)
	historyPlans(t, db)
	var rows, steps int
	check(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_history`).Scan(&rows))
	var total, longest time.Duration
	for after, more := core.RatingKey(-1), true; more; steps++ {
		at := time.Now()
		var err error
		after, more, err = s.PruneHistory(ctx, after)
		check(t, err)
		total, longest = total+time.Since(at), max(longest, time.Since(at))
	}
	t.Logf("%s: walk over %d events %v in %d steps, the longest %v", store.DialectOf(db), rows, total, steps, longest)
}
