package main

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	_ "github.com/braedonsaunders/ether/internal/app"
	"github.com/braedonsaunders/ether/internal/store"
)

func copyFile(src, dst string) error {
	_ = os.Remove(dst)
	_ = os.Remove(dst + "-wal")
	_ = os.Remove(dst + "-shm")
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()
	if _, err := io.Copy(out, in); err != nil {
		return err
	}
	return out.Close()
}

func explain(ctx context.Context, db *sql.DB, label, q string, args ...any) {
	fmt.Printf("\n=== %s ===\n", label)
	rows, err := db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+q, args...)
	if err != nil {
		fmt.Printf("ERR: %v\n", err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var id, parent, notused int
		var detail string
		_ = rows.Scan(&id, &parent, &notused, &detail)
		fmt.Printf("  %4d | %4d | %s\n", id, parent, detail)
	}
}

func main() {
	ctx := context.Background()
	home, err := os.UserHomeDir()
	if err != nil {
		panic(err)
	}
	bakPath := filepath.Join(home, ".scratch", "tmp", "thr_icncdjp2d3", "ether.db.pre-migrate.bak")
	workDir := filepath.Join(home, ".scratch", "tmp", "thr_icncdjp2d3", "perbatch_run")
	_ = os.RemoveAll(workDir)
	if err := os.MkdirAll(workDir, 0700); err != nil {
		panic(err)
	}
	dbFile := filepath.Join(workDir, "ether.db")
	if err := copyFile(bakPath, dbFile); err != nil {
		panic(err)
	}

	// Install chunk 0 schema & triggers via store.Open, then reset to batch 0.
	runCtx, cancel := context.WithTimeout(ctx, 400*time.Millisecond)
	db0, _ := store.Open(runCtx, workDir)
	cancel()
	if db0 != nil {
		_ = db0.Close()
	}
	time.Sleep(200 * time.Millisecond)

	dsn := dbFile + "?_pragma=busy_timeout(10000)&_pragma=cache_size(-8192)&_pragma=foreign_keys(1)&_pragma=journal_size_limit(67108864)&_pragma=mmap_size(713920512)&_pragma=synchronous(NORMAL)&_pragma=temp_store(MEMORY)&_pragma=wal_autocheckpoint(0)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		panic(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)

	for _, q := range []string{
		`DELETE FROM catalog_search_postings`,
		`DELETE FROM catalog_search_spellings`,
		`DELETE FROM catalog_search_franchise_members`,
		`DELETE FROM catalog_search_frequency`,
		`DELETE FROM catalog_search_lexemes`,
		`UPDATE catalog_search_lexicon_progress SET last_key=0, pending=1 WHERE id=1`,
		`PRAGMA wal_checkpoint(TRUNCATE)`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			panic(err)
		}
	}

	franClause := `f.collection_id IN (SELECT t.collection_id FROM catalog_titles t WHERE (t.key IN (SELECT key FROM wanted)) AND t.collection_id>0)`
	if os.Getenv("ETHER_REPRO_FRAN") == "exists" {
		franClause = `EXISTS (SELECT 1 FROM catalog_titles t WHERE t.collection_id=f.collection_id AND (t.key IN (SELECT key FROM wanted)) LIMIT 1 OFFSET 0)`
	}
	lexSQL := `WITH wanted AS MATERIALIZED (SELECT t.key FROM catalog_titles t WHERE t.key>? AND t.key<=? ORDER BY t.key) ` +
		`INSERT INTO catalog_search_lexemes(key,field,name,words)
		SELECT key,field,name,ether_lexeme_words(name) FROM (
		SELECT t.key,n.field,CASE n.field WHEN 0 THEN t.title WHEN 1 THEN t.original_title
		WHEN 2 THEN t.english_title ELSE t.collection_name END AS name
		FROM catalog_titles t CROSS JOIN (
			SELECT 0 AS field UNION ALL SELECT 1 UNION ALL SELECT 2 UNION ALL SELECT 4
		) n WHERE t.adult=0 AND t.type IN ('movie','show','season','episode') AND (t.key IN (SELECT key FROM wanted))
		UNION ALL
		SELECT a.key,3 AS field,a.title AS name FROM catalog_alt_titles a
		JOIN catalog_titles t ON t.key=a.key WHERE t.adult=0
		AND t.type IN ('movie','show','season','episode') AND (a.key IN (SELECT key FROM wanted))
		UNION ALL
		SELECT f.collection_id AS key,5 AS field,f.name FROM catalog_franchises f WHERE f.member_count>=2 AND (` + franClause + `)
		) AS names WHERE name<>'' ON CONFLICT(key,field,name) DO NOTHING`

	explain(ctx, db, "lexemeInsertSQL (AFTER)", lexSQL, int64(0), int64(1000000000000256))

	const bound = "t.key>? AND t.key<=?"
	const titleKeys = " IN (SELECT t.key FROM catalog_titles t WHERE " + bound + ")"
	const franchiseKeys = " IN (SELECT t.collection_id FROM catalog_titles t WHERE " + bound + " AND t.collection_id>0)"
	const members = "INSERT INTO catalog_search_franchise_members(key,collection_id) SELECT t.key,t.collection_id FROM catalog_titles t WHERE " +
		bound + " AND t.type='movie' AND t.adult=0 AND t.collection_id>0 ON CONFLICT(key) DO UPDATE SET collection_id=excluded.collection_id"
	const titleProj = `SELECT term.value->>'Gram' AS gram,n.key AS key,MIN(CAST(term.value->>'Tier' AS INTEGER)) AS tier,t.type AS kind,t.year AS year,CASE WHEN t.released_ts=0 AND t.release_epoch<>1 AND t.manual_type='' THEN 1 ELSE 0 END AS undated,ether_search_band(CAST(t.popularity AS DOUBLE PRECISION),t.vote_count) AS band FROM (SELECT key,words FROM (SELECT key,words,ROW_NUMBER() OVER (PARTITION BY key ORDER BY field,id) AS ordinal FROM (SELECT n.key,n.words,n.field,n.id,ROW_NUMBER() OVER (PARTITION BY n.key,n.words ORDER BY n.field,n.id) AS pick FROM catalog_search_lexemes n WHERE n.key` + titleKeys + ` AND n.field<4 AND NOT EXISTS (SELECT 1 FROM catalog_identity_alias a WHERE a.old_key=n.key)) named WHERE pick=1) distinct_names WHERE ordinal<=8) n JOIN catalog_titles t ON t.key=n.key CROSS JOIN json_each(ether_lexeme_terms(n.words,0)) AS term GROUP BY term.value->>'Gram',n.key,t.type,t.year,t.released_ts,t.release_epoch,t.manual_type,t.popularity,t.vote_count`
	const franProj = `SELECT term.value->>'Gram' AS gram,n.key AS key,MIN(CAST(term.value->>'Tier' AS INTEGER)) AS tier,'' AS kind,0 AS year,0 AS undated,0 AS band FROM (SELECT key,CASE WHEN substr(words,length(words)-10)=' collection' THEN substr(words,1,length(words)-11) ELSE words END AS words FROM catalog_search_lexemes n WHERE n.key` + franchiseKeys + ` AND n.field=5) n CROSS JOIN json_each(ether_lexeme_terms(n.words,1)) AS term GROUP BY term.value->>'Gram',n.key`
	const delTitles = "DELETE FROM catalog_search_postings WHERE key" + titleKeys + " AND substr(gram,1,2)<>'f:' AND (key,gram) NOT IN (SELECT next_postings.key,next_postings.gram FROM (" + titleProj + ") next_postings)"
	const insTitles = "INSERT INTO catalog_search_postings(gram,key,tier,kind,year,undated,band) " + titleProj + " ORDER BY 1,2 ON CONFLICT(gram,key) DO UPDATE SET tier=excluded.tier,kind=excluded.kind,year=excluded.year,undated=excluded.undated,band=excluded.band WHERE (catalog_search_postings.tier,catalog_search_postings.kind,catalog_search_postings.year,catalog_search_postings.undated,catalog_search_postings.band) IS DISTINCT FROM (excluded.tier,excluded.kind,excluded.year,excluded.undated,excluded.band)"
	const delFran = "DELETE FROM catalog_search_postings WHERE key" + franchiseKeys + " AND substr(gram,1,2)='f:' AND (key,gram) NOT IN (SELECT next_postings.key,next_postings.gram FROM (" + franProj + ") next_postings)"
	const insFran = "INSERT INTO catalog_search_postings(gram,key,tier,kind,year,undated,band) " + franProj + " ORDER BY 1,2 ON CONFLICT(gram,key) DO UPDATE SET tier=excluded.tier,kind=excluded.kind,year=excluded.year,undated=excluded.undated,band=excluded.band WHERE (catalog_search_postings.tier,catalog_search_postings.kind,catalog_search_postings.year,catalog_search_postings.undated,catalog_search_postings.band) IS DISTINCT FROM (excluded.tier,excluded.kind,excluded.year,excluded.undated,excluded.band)"

	maxBatches := 405
	if v := os.Getenv("ETHER_REPRO_BATCHES"); v != "" {
		fmt.Sscanf(v, "%d", &maxBatches)
	}
	fmt.Printf("mode fran=%s wal=%s batches=%d\n", os.Getenv("ETHER_REPRO_FRAN"), os.Getenv("ETHER_REPRO_WAL"), maxBatches)
	for b := 1; b <= maxBatches; b++ {
		t0 := time.Now()
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			panic(err)
		}
		var last, high int64
		_ = tx.QueryRowContext(ctx, "SELECT last_key FROM catalog_search_lexicon_progress WHERE id=1").Scan(&last)
		_ = tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(key),0) FROM (SELECT t.key FROM catalog_titles t WHERE t.key>? ORDER BY t.key LIMIT 256) AS next_keys", last).Scan(&high)
		if high == 0 {
			_ = tx.Rollback()
			break
		}
		tLex0 := time.Now()
		if _, err := tx.ExecContext(ctx, lexSQL, last, high); err != nil {
			panic(err)
		}
		dLex := time.Since(tLex0)

		tPost0 := time.Now()
		if _, err := tx.ExecContext(ctx, members, last, high); err != nil {
			panic(err)
		}
		if _, err := tx.ExecContext(ctx, delTitles, last, high, last, high); err != nil {
			panic(err)
		}
		if _, err := tx.ExecContext(ctx, insTitles, last, high); err != nil {
			panic(err)
		}
		if _, err := tx.ExecContext(ctx, delFran, last, high, last, high); err != nil {
			panic(err)
		}
		if _, err := tx.ExecContext(ctx, insFran, last, high); err != nil {
			panic(err)
		}
		dPost := time.Since(tPost0)

		if _, err := tx.ExecContext(ctx, "UPDATE catalog_search_lexicon_progress SET last_key=? WHERE id=1", high); err != nil {
			panic(err)
		}
		if err := tx.Commit(); err != nil {
			panic(err)
		}
		if os.Getenv("ETHER_REPRO_WAL") != "off" {
			if st, err := os.Stat(dbFile + "-wal"); err == nil && st.Size() > 64<<20 {
				_, _ = db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
			}
		}
		dTot := time.Since(t0)
		var walMB float64
		if st, err := os.Stat(dbFile + "-wal"); err == nil {
			walMB = float64(st.Size()) / (1024 * 1024)
		}
		if b <= 3 || b%40 == 0 || b == 100 || b == 200 || b == 300 || b == 400 || b == 404 {
			fmt.Printf("batch %3d (titles=%6d): total=%7.1fms | lex=%6.1fms | post=%6.1fms | wal=%6.1fMB\n", b, b*256, float64(dTot.Microseconds())/1000.0, float64(dLex.Microseconds())/1000.0, float64(dPost.Microseconds())/1000.0, walMB)
		}
	}
	_ = db.Close()
	_ = os.RemoveAll(workDir)
}
