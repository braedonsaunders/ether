package keep

import (
	"database/sql"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// seedLibrary keeps n films with every kind of state, straight into the
// tables. Of ten titles: six are Ready, two have a waiting job, one is lost
// and one has a failed job. Each has ten finished jobs behind it, and the
// catalogue holds ten titles for each kept one.
func seedLibrary(t *testing.T, db *sql.DB, n int) *Store {
	t.Helper()
	ctx := t.Context()
	nameTables(t, db)
	must(vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: db}))
	s := NewStore(db, nil)
	check(t, s.RememberAccount(ctx, "p", "cred", "acct", func() bool { return true }))
	s.IndexList(func() ListAccounts {
		return ListAccounts{Configured: map[string]string{"p": "cred"}, Services: []ListService{{"p", "Alpha"}}}
	})
	series := func(n int) string {
		return fmt.Sprintf("WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<%d) ", n)
	}
	hash := `'0123456789abcdef0123456789abcdef'||CAST(10000000+i AS TEXT)`
	film := fmt.Sprintf("%d+i", int64(core.MovieKey(0)))
	word := func(d int) string {
		return fmt.Sprintf(`CASE i/%d%%8 WHEN 0 THEN 'Harbour' WHEN 1 THEN 'Lantern' WHEN 2 THEN 'Meadow' WHEN 3 THEN 'Copper' WHEN 4 THEN 'Winter' WHEN 5 THEN 'Signal' WHEN 6 THEN 'Orchard' ELSE 'Granite' END`, d)
	}
	for _, q := range []string{
		"INSERT INTO keep_titles(id,title_key,profile,created_at,updated_at) SELECT i," + film + ",'HD',i%977,0 FROM n",
		"INSERT INTO keep_reasons(keep_id,reason,source,created_at) SELECT i,'owner','1',0 FROM n",
		"INSERT INTO keep_holds(id,release_id,size,selections,protocol,content_key,vault_key,name,created_at) SELECT i,'rel',4000000000+i*7919%100003,'[{\"paths\":[\"film.mkv\"]}]','torrent'," + hash + ",'bt:'||" + hash + ",'Film.'||CAST(i AS TEXT)||CASE i%3 WHEN 0 THEN '.2020.1080p.WEB-DL.H264-GRP' WHEN 1 THEN '.2020.2160p.BluRay.HDR10.H265-GRP' ELSE '.2020.720p.HDTV.H264-GRP' END,0 FROM n",
		"INSERT INTO vault_releases(key,kind,name,title_key,tmdb,year,season,episode,size,segments,pack,off,len,crc,holders,source,added,last_used,private,profile_fp,info) SELECT 'bt:'||" + hash + ",'torrent','n','t',0,0,0,0,0,0,'',0,0,7,'','',0,0,0,'','{}' FROM n",
		"INSERT INTO keep_bindings(keep_id,title_key,hold_id,file_path,file_size,bound_by,release_id,payload_crc) SELECT i," + film + ",i,'film.mkv',4000000000,'match','rel',7 FROM n",
		"INSERT INTO keep_routes(hold_id,provider_id,account_fp,selection,item_id,origin,status,updated_at) SELECT i,'p','acct','{\"paths\":[\"film.mkv\"]}','item'||CAST(i AS TEXT),'added',CASE WHEN i%10 IN (6,7,8,9) THEN 'gone' ELSE 'present' END,0 FROM n",
		"INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,batch,kind,status,created_at,updated_at) SELECT i," + film + ",1,1,'old','add','done',0,0 FROM n,(SELECT 1 AS j UNION ALL SELECT 2 UNION ALL SELECT 3 UNION ALL SELECT 4 UNION ALL SELECT 5 UNION ALL SELECT 6 UNION ALL SELECT 7 UNION ALL SELECT 8 UNION ALL SELECT 9 UNION ALL SELECT 10) old",
		"INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,batch,kind,status,outcome,created_at,updated_at) SELECT i," + film + ",1,1,'now','add','waiting','waiting',0,0 FROM n WHERE i%10 IN (6,7)",
		"INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,batch,kind,status,outcome,created_at,updated_at) SELECT i," + film + ",1,1,'now','add','failed','exhausted',0,0 FROM n WHERE i%10=8",
	} {
		must(db.ExecContext(ctx, series(n)+q))
	}
	must(db.ExecContext(ctx, series(10*n)+"INSERT INTO catalog_titles(key,title,year) SELECT "+film+",'The '||"+word(1)+"||' '||"+word(8)+"||' '||CAST(i AS TEXT),2020 FROM n"))
	libraryAnalyzed(t, db)
	return s
}

func libraryAnalyzed(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, table := range []string{"keep_titles", "keep_reasons", "keep_holds", "keep_bindings", "keep_routes", "keep_jobs", "keep_list", "keep_list_reads", "vault_releases", "catalog_titles"} {
		must(db.ExecContext(t.Context(), "ANALYZE "+table))
	}
}

func libraryMirror() *Mirror {
	return &Mirror{Configured: func() map[string]string { return map[string]string{"p": "cred"} }}
}

// TestListScale measures the list on a large library: each kind of page,
// what one step of a job costs with the list and without it, and the full
// read. It asserts nothing about time. Run it with ETHER_KEEP_LIST_SCALE set
// to the number of kept titles (e.g. 20000).
func TestListScale(t *testing.T) {
	n, _ := strconv.Atoi(os.Getenv("ETHER_KEEP_LIST_SCALE"))
	if n <= 0 {
		t.Skip("set ETHER_KEEP_LIST_SCALE to the number of kept titles")
	}
	ctx := t.Context()
	var db *sql.DB
	if os.Getenv(store.TestPostgresEnv) != "" {
		db = store.OpenTest(t)
	} else {
		db = must(store.Open(ctx, t.TempDir()))
		t.Cleanup(func() { db.Close() })
	}
	start := time.Now()
	s := seedLibrary(t, db, n)
	t.Logf("%v: %d kept titles, seeded in %v", store.DialectOf(db), n, time.Since(start).Round(time.Millisecond))
	measure := func(name string, times int, fn func(i int)) {
		t.Helper()
		var d []time.Duration
		for i := range times {
			at := time.Now()
			fn(i)
			d = append(d, time.Since(at))
		}
		slices.Sort(d)
		t.Logf("%-44s p50 %v, max %v", name, d[len(d)/2].Round(time.Microsecond), d[len(d)-1].Round(time.Microsecond))
	}
	m, e := libraryMirror(), Evidence{Configured: map[string]string{"p": "cred"}}
	accounts := s.changes.accounts
	measure("full read of the record", 5, func(int) { m.needFull.Store(true); reloadOnce(t, m, s) })
	full := func(int) { m.list.hear(true); check(t, m.list.read(ctx, s)) }
	measure("first full read of the list", 1, full)
	libraryAnalyzed(t, db)
	measure("full read of the list, all right", 5, full)

	svc, me := Service{Store: s}, Principal{Owner: true, ID: 1}
	measure("older list, one page", 20, func(int) { must(svc.List(ctx, me, 0, 50, e)) })
	measure("one title", 20, func(int) { must(s.Get(ctx, 1)) })
	for _, q := range []struct {
		name, text, status, sort, dir string
		warning                       bool
		page                          int
	}{
		{name: "plain"}, {name: "newest first", dir: "desc"}, {name: "title", sort: "title"}, {name: "status", sort: "status"},
		{name: "quality", sort: "quality"}, {name: "size", sort: "size", dir: "desc"}, {name: "account", sort: "account"},
		{name: "search", text: "copper"}, {name: "search, two words, title", text: "copper gran", sort: "title"}, {name: "search, one letter", text: "o"}, {name: "search, nothing", text: "zzz"},
		{name: "ready", status: "ready"}, {name: "problem", status: "problem"}, {name: "warning", warning: true}, {name: "title, last page", sort: "title", page: n / 50},
		{name: "last page", page: n / 50}, {name: "newest first, last page", dir: "desc", page: n / 50}, {name: "beyond the end", page: n},
	} {
		query := must(NewListQuery(q.text, q.status, q.sort, q.dir, q.warning))
		total := 0
		measure(q.name, 20, func(int) { total = must(svc.Query(ctx, me, query, max(q.page, 1), 50, e)).Total })
		t.Logf("%44s %d titles", "", total)
	}
	query, args := (ListQuery{}).countsSQL()
	measure("counts alone", 20, func(int) {
		check(t, s.each(ctx, query, func(rows *sql.Rows) error {
			var a, b, c int
			return rows.Scan(&a, &b, &c)
		}, args...))
	})

	step := func(name string, from int64) {
		j := make([]Job, 200)
		for i := range j {
			j[i] = must(s.AddJob(ctx, Job{KeepID: from + int64(i)*10, Kind: JobAdd}))
		}
		measure("one step of a job, "+name, len(j), func(i int) {
			j[i].Outcome = JobNoRelease
			must(s.UpdateJob(ctx, j[i]))
		})
	}
	step("with the list", 1)
	s.changes.accounts = nil
	step("without it", 3001)
	s.changes.accounts = accounts
	var ids []int64
	for i := range int64(listInline) {
		ids = append(ids, 1+i*10)
	}
	measure(fmt.Sprintf("writing %d rows again", listInline), 5, func(int) {
		must(db.ExecContext(ctx, `UPDATE keep_list SET size=1`))
		check(t, s.RefreshList(ctx, slices.Clone(ids)))
	})
	t.Logf("counts: %s", strings.TrimSpace(explain(t, db, query, args)))
	for _, status := range []string{"present", "gone"} {
		must(db.ExecContext(ctx, `UPDATE keep_routes SET status=?`, status))
		m.needFull.Store(true)
		reloadOnce(t, m, s)
		full(0)
		libraryAnalyzed(t, db)
		held := fmt.Sprintf("%d of %d Ready", m.Len(), n)
		measure("one title in the record, "+held, 40, func(i int) {
			m.Mark(EvidenceKeep(int64(i*(n/50) + 1)))
			reloadOnce(t, m, s)
		})
		check(t, m.list.read(ctx, s))
		measure("one title in the list, "+held, 40, func(i int) {
			m.list.hear(false, int64(i*(n/50)+1))
			check(t, m.list.read(ctx, s))
		})
	}
}
