package keep

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A card reads its title's active job, else its newest, and only while that
// job still has the binding's revision. Progress is that job alone.
func TestLatestJobPage(t *testing.T) {
	s, db, _ := newTestStore(t)
	ctx := t.Context()
	k := must(s.add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner, "press"))
	j := must(s.Jobs(ctx, k.ID))[0]
	read := func() (TitleRow, Page) {
		t.Helper()
		p := must(s.Page(ctx, 0, 10, Evidence{}))
		if len(p.Keeps) != 1 || len(p.Keeps[0].Rows) != 1 {
			t.Fatalf("page %+v", p)
		}
		return p.Keeps[0].Rows[0], p
	}
	// A newer finished row, as an older version could leave behind.
	must(db.ExecContext(ctx, `INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,batch,kind,status,outcome,adds,created_at,updated_at)
 VALUES(?,?,1,1,'later','add','failed','exhausted',2,0,0)`, k.ID, k.TitleKey))
	row, p := read()
	if row.Active == nil || row.Active.ID != j.ID || row.State.Kind == NeedsYou || len(p.Batches) != 1 || p.Batches["press"] != (Progress{Total: 1}) {
		t.Fatalf("active job: %+v %+v", row, p.Batches)
	}
	// It ends with no outcome: the newer failed job is the title's job now.
	j.Status = JobDone
	must(s.UpdateJob(ctx, j))
	row, p = read()
	if row.Active != nil || row.State.Need != NeedNothingAdded || len(p.Batches) != 1 || p.Batches["later"] != (Progress{Total: 1, Finished: 1, Adds: 2}) {
		t.Fatalf("newest job: %+v %+v", row, p.Batches)
	}
	// A new binding revision leaves that job without a say.
	h := must(s.PutHold(ctx, Hold{Protocol: "usenet", ContentKey: "pre:one"}))
	check(t, s.Bind(ctx, Binding{KeepID: k.ID, KeepRevision: k.Revision, TitleKey: k.TitleKey, Revision: 1, HoldID: h.ID, BoundBy: BoundByMatch, FilePath: "f"}))
	check(t, s.Unbind(ctx, must(s.Bindings(ctx, k.ID))[0]))
	if row, _ = read(); row.State.Kind == NeedsYou {
		t.Fatalf("stale job still speaks: %+v", row.State)
	}
	// A replacement starts its own batch.
	next := must(s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobRetry, Batch: "retry"}))
	if repl := must(s.SupersedeJob(ctx, next, JobRetry)); repl.Batch == "" || repl.Batch == next.Batch {
		t.Fatalf("replacement batch %q", repl.Batch)
	}
	// The page lists films and episodes only, also around a show.
	must(s.Add(ctx, Keep{TitleKey: core.ShowKey(2), Scope: ScopeShow}, owner))
	film := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(3)}, owner))
	if p := must(s.Page(ctx, 0, 10, Evidence{})); len(p.Keeps) != 2 || p.Keeps[1].ID != film.ID || len(p.Keeps[1].Rows) != 1 {
		t.Fatalf("page lists %d keeps", len(p.Keeps))
	}
}

// Until the job index is built the page refuses instead of walking history.
func TestLatestJobPending(t *testing.T) {
	s, db, _ := newTestStore(t)
	ctx := t.Context()
	must(s.Add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner))
	must(db.ExecContext(ctx, `UPDATE schema_migrations SET component='pending' WHERE component='keep' AND version=18`))
	if _, err := s.Page(ctx, 0, 1, Evidence{}); !errors.Is(err, ErrPending) {
		t.Fatalf("page before keep/18: %v", err)
	}
	must(db.ExecContext(ctx, `UPDATE schema_migrations SET component='keep' WHERE component='pending' AND version=18`))
	if p := must(s.Page(ctx, 0, 1, Evidence{})); len(p.Keeps) != 1 {
		t.Fatal(p)
	}
}

func TestLatestJobIndex(t *testing.T) {
	checkIndexAfterListening(t, 18, "keep_jobs_latest", "keep_jobs_keep", "keep_jobs_batch")
}

// deepHistory is 10,000 finished jobs on one binding and 10,000 other
// film keeps with a waiting job each, analysed.
func deepHistory(t *testing.T, s *Store) Keep {
	t.Helper()
	ctx := t.Context()
	k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(7)}, owner))
	const series = "WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<10000) "
	for _, q := range []string{
		"INSERT INTO keep_titles(title_key,created_at,updated_at) SELECT i,0,0 FROM n",
		"INSERT INTO keep_reasons(keep_id,reason,source,created_at) SELECT i+1,'owner','1',0 FROM n",
		"INSERT INTO keep_reasons(keep_id,reason,created_at) SELECT i+1,'owner',0 FROM n",
		"INSERT INTO keep_bindings(keep_id,title_key) SELECT i+1,i FROM n",
		"INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,batch,kind,status,created_at,updated_at) SELECT i+1,i,1,1,CAST(i AS TEXT),'add','waiting',0,0 FROM n",
	} {
		must(s.db.ExecContext(ctx, series+q))
	}
	must(s.db.ExecContext(ctx, series+"INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,batch,kind,status,created_at,updated_at) SELECT ?,?,1,1,'deep','add','done',0,0 FROM n", k.ID, k.TitleKey))
	for _, table := range []string{"keep_jobs", "keep_bindings", "keep_titles", "keep_reasons"} {
		must(s.db.ExecContext(ctx, "ANALYZE "+table))
	}
	return k
}

// checkPlans fails a plan, generic ones included, that misses its index or
// scans a Keep table. A read named "... in order" may not sort either;
// others may sort what their page-sized subquery returned.
func checkPlans(t *testing.T, s *Store, rows []planRow) {
	t.Helper()
	db := s.pool
	for _, q := range rows {
		plans := []string{explain(t, db, q.query, q.args)}
		if store.DialectOf(db) == store.Postgres {
			plans = append(plans, genericPlan(t, db, q.query))
		}
		for _, plan := range plans {
			t.Log(q.name, plan)
			for _, index := range strings.Split(q.index, "&") {
				if !slices.ContainsFunc(strings.Split(index, "|"), func(name string) bool { return strings.Contains(plan, name) }) {
					t.Errorf("%s does not read %s:\n%s", q.name, index, plan)
				}
			}
			// Walking the partial index of the warnings, or of the reasons of
			// shows, stops at its first entry.
			walk := plan
			for _, scan := range []string{"SCAN keep_bindings USING INDEX keep_bindings_attention", "SCAN keep_bindings USING COVERING INDEX keep_bindings_attention", "SCAN keep_reasons USING COVERING INDEX keep_reasons_show"} {
				walk = strings.ReplaceAll(walk, scan, "")
			}
			if strings.Contains(walk, "Seq Scan on keep_") || strings.Contains(walk, "SCAN keep_") || strings.HasSuffix(q.name, " in order") && (strings.Contains(plan, "TEMP B-TREE") || strings.Contains(plan, "Sort")) {
				t.Errorf("%s scans or sorts:\n%s", q.name, plan)
			}
		}
	}
}

func TestLatestJobPlans(t *testing.T) {
	s, _, _ := newTestStore(t)
	k := deepHistory(t, s)
	d := store.DialectOf(s.pool)
	checkPlans(t, s, []planRow{
		{"one binding", "keep_jobs_active&keep_jobs_latest", latestJobsSQL(d, jobColumns, oneBinding), []any{k.ID, k.TitleKey}},
		{"page", "keep_jobs_active&keep_jobs_latest", latestJobsSQL(d, jobColumns, ` WHERE b.keep_id`+strings.Replace(pageRange, "keep_id", "b.keep_id", 1)), []any{k.ID, k.ID + 99, k.ID, k.ID + 99}},
		{"page reasons", "keep_reasons_pkey|sqlite_autoindex_keep_reasons_1", `SELECT keep_id,reason,source FROM keep_reasons WHERE keep_id` + pageRange + ` ORDER BY keep_id,reason,source`, []any{k.ID, k.ID + 99, k.ID, k.ID + 99}},
	})
}
