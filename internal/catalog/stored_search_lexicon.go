package catalog

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"strings"
	"time"
	"unicode"

	"modernc.org/sqlite"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const storedLexiconComponent = "catalog_stored_search_lexicon"
const storedLexiconBatch = 256

const storedLexiconSchema = `
CREATE TABLE IF NOT EXISTS catalog_search_lexemes (
	id INTEGER PRIMARY KEY,
	key BIGINT NOT NULL,
	field INTEGER NOT NULL,
	name TEXT NOT NULL,
	words TEXT NOT NULL,
	UNIQUE(key,field,name)
);
CREATE TABLE IF NOT EXISTS catalog_search_lexicon_progress (
	id INTEGER PRIMARY KEY CHECK (id=1),
	last_key BIGINT NOT NULL,
	pending INTEGER NOT NULL
);
INSERT INTO catalog_search_lexicon_progress(id,last_key,pending) VALUES(1,0,1) ON CONFLICT(id) DO NOTHING;
`

const storedLexiconCovering = `
CREATE INDEX IF NOT EXISTS catalog_lexeme_key_fields ON catalog_search_lexemes(key,field,id);
CREATE INDEX IF NOT EXISTS catalog_lexeme_key_words ON catalog_search_lexemes(key,field,words);
`

var storedLexiconRestoreTables = []string{
	"catalog_search_lexemes",
	"catalog_search_postings",
	"catalog_search_frequency",
	"catalog_search_spellings",
	"catalog_search_franchise_members",
	"catalog_search_lexicon_progress",
}

func init() {
	sqlite.MustRegisterDeterministicScalarFunction("ether_lexeme_words", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		name, _ := args[0].(string)
		return strings.Join(searchWords(name), " "), nil
	})
	store.RegisterAfter(storedLexiconComponent, "catalog", "search_unicode")
	store.Register(storedLexiconComponent, 1, "")
	store.RegisterSQLiteChunks(storedLexiconComponent, 1, installSQLiteStoredLexiconChunk)
	store.RegisterPostgresApply(storedLexiconComponent, 1, installPostgresStoredLexicon)
	for _, table := range storedLexiconRestoreTables {
		store.RegisterLocalTable(table)
	}
	store.RegisterRestore(storedLexiconComponent, func(ctx context.Context, _ *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		if store.RestoreDialect(ctx) == store.Postgres {
			return rebuildPostgresStoredLexiconRestore, nil
		}
		return func(ctx context.Context, tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `DELETE FROM catalog_search_postings;
				DELETE FROM catalog_search_spellings;
				DELETE FROM catalog_search_franchise_members;
				DELETE FROM catalog_search_frequency;
				DELETE FROM catalog_search_lexemes;
				INSERT INTO catalog_search_lexicon_progress(id,last_key,pending) VALUES(1,0,1)
				ON CONFLICT(id) DO UPDATE SET last_key=excluded.last_key,pending=excluded.pending`); err != nil {
				return err
			}
			return finishStoredLexicon(ctx, tx, store.SQLite)
		}, nil
	}, storedLexiconRestoreTables...)
}

func rebuildPostgresStoredLexiconRestore(ctx context.Context, tx *sql.Tx) error {
	clearSQL := `DELETE FROM catalog_search_postings;
		DELETE FROM catalog_search_spellings;
		DELETE FROM catalog_search_franchise_members;
		DELETE FROM catalog_search_frequency;
		DELETE FROM catalog_search_lexemes`
	membersSQL := `INSERT INTO catalog_search_franchise_members(key,collection_id)
		SELECT t.key,t.collection_id FROM catalog_titles t
		WHERE t.type COLLATE "C"='movie' AND t.adult=0 AND t.collection_id>0
		ON CONFLICT(key) DO UPDATE SET collection_id=excluded.collection_id`
	titlePostingsSQL := "INSERT INTO catalog_search_postings(gram,key,tier,kind,year,undated,band) " +
		storedPostingsProjectedSQL("", false, true) + " ON CONFLICT(gram,key) DO NOTHING"
	franchisePostingsSQL := "INSERT INTO catalog_search_postings(gram,key,tier,kind,year,undated,band) " +
		storedPostingsProjectedSQL("", true, true) + " ON CONFLICT(gram,key) DO NOTHING"
	frequencySQL := `INSERT INTO catalog_search_frequency(gram,documents,movies,shows,seasons,episodes,undated_movies,undated_shows)
		SELECT gram,COUNT(*),
		 COALESCE(SUM(CASE WHEN kind COLLATE "C"='movie' THEN 1 ELSE 0 END),0),
		 COALESCE(SUM(CASE WHEN kind COLLATE "C"='show' THEN 1 ELSE 0 END),0),
		 COALESCE(SUM(CASE WHEN kind COLLATE "C"='season' THEN 1 ELSE 0 END),0),
		 COALESCE(SUM(CASE WHEN kind COLLATE "C"='episode' THEN 1 ELSE 0 END),0),
		 COALESCE(SUM(CASE WHEN kind COLLATE "C"='movie' THEN undated ELSE 0 END),0),
		 COALESCE(SUM(CASE WHEN kind COLLATE "C"='show' THEN undated ELSE 0 END),0)
		FROM catalog_search_postings GROUP BY gram`
	spellingsSQL := `INSERT INTO catalog_search_spellings(signature,word)
		SELECT DISTINCT signatures.term,substr(f.gram,3)
		FROM catalog_search_frequency f
		CROSS JOIN LATERAL ether_lexeme_signatures(substr(f.gram,3)) AS signatures(term)
		WHERE f.documents>0 AND substr(f.gram,1,2) COLLATE "C"='v:' AND length(f.gram) BETWEEN 5 AND 22
		ON CONFLICT(signature,word) DO NOTHING`
	progressSQL := `INSERT INTO catalog_search_lexicon_progress(id,last_key,pending) VALUES(1,0,0)
		ON CONFLICT(id) DO UPDATE SET last_key=0,pending=0`
	if err := store.RebuildPostgresRestoreTables(ctx, tx, storedLexiconRestoreTables,
		clearSQL,
		lexemeInsertSQL("1=1", "1=1", postgresLexemeCollation),
		membersSQL,
		titlePostingsSQL,
		franchisePostingsSQL,
		frequencySQL,
		spellingsSQL,
		progressSQL,
	); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, storedLexiconCovering+storedSearchScopeIndex+
		"CREATE INDEX IF NOT EXISTS catalog_search_title_admission ON "+postgresStoredSearchAdmissionIndexDef+";")
	return err
}

func installSQLiteStoredLexiconChunk(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
	if cursor == "" {
		_, err := tx.ExecContext(ctx, storedLexiconSchema+storedSearchPostingSchema+storedSearchPostingIndexes+sqliteStoredPostingTriggers+sqliteLexiconTriggers())
		return "ready", false, err
	}
	done, err := fillStoredLexiconBatch(ctx, tx, store.SQLite)
	if err != nil || done {
		return "", done, err
	}
	var last string
	err = tx.QueryRowContext(ctx, "SELECT last_key FROM catalog_search_lexicon_progress WHERE id=1").Scan(&last)
	return last, false, err
}

func installPostgresStoredLexicon(ctx context.Context, tx *sql.Tx) error {
	schema := strings.NewReplacer(
		"id INTEGER PRIMARY KEY,\n\tkey", "id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,\n\tkey",
		"gram TEXT", `gram TEXT COLLATE "C"`,
		"signature TEXT", `signature TEXT COLLATE "C"`,
		"word TEXT", `word TEXT COLLATE "C"`,
		"words TEXT", `words TEXT COLLATE "C"`,
		"name TEXT", `name TEXT COLLATE "C"`,
	).Replace(storedLexiconSchema + storedSearchPostingSchema)
	_, err := tx.ExecContext(ctx, schema+storedSearchPostingIndexes+storedSearchPostingImpact+postgresLexiconFunctions()+postgresStoredSearchScorer()+postgresStoredPostingFunctions()+postgresLexiconTriggers())
	return err
}

func finishStoredLexicon(ctx context.Context, tx *sql.Tx, dialect store.Dialect) error {
	for {
		done, err := fillStoredLexiconBatch(ctx, tx, dialect)
		if err != nil || done {
			return err
		}
	}
}

// BackfillSQLiteStoredSearch indexes titles inserted by a bulk loader
// that temporarily disabled the catalogue triggers. Replaying existing
// titles is safe: postings retain their counters unless membership changes.
func BackfillSQLiteStoredSearch(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx, "UPDATE catalog_search_lexicon_progress SET last_key=0,pending=1 WHERE id=1"); err != nil {
		return err
	}
	for {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		done, err := fillStoredLexiconBatch(ctx, tx, store.SQLite)
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		if done {
			return nil
		}
		if _, err := store.TruncateWAL(ctx, db, 0); err != nil {
			return err
		}
	}
}

// fillStoredLexiconBatch advances the progress row in the same transaction
// as the lexical rows it published. The PostgreSQL worker commits between
// calls, keeping a restart from discarding earlier work.
func fillStoredLexiconBatch(ctx context.Context, tx *sql.Tx, dialect store.Dialect) (bool, error) {
	var last core.RatingKey
	var pending int
	if err := tx.QueryRowContext(ctx, "SELECT last_key,pending FROM catalog_search_lexicon_progress WHERE id=1").Scan(&last, &pending); err != nil {
		return false, err
	}
	if pending != 1 {
		return true, nil
	}
	var high core.RatingKey
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(key),0) FROM (
		SELECT t.key FROM catalog_titles t WHERE t.key>? ORDER BY t.key LIMIT ?
	) AS next_keys`, last, storedLexiconBatch).Scan(&high)
	if err != nil {
		return false, err
	}
	if high == 0 {
		if dialect == store.Postgres {
			_, err := tx.ExecContext(ctx, "UPDATE catalog_search_lexicon_progress SET pending=2 WHERE id=1")
			return err == nil, err
		}
		if _, err := tx.ExecContext(ctx, storedSearchPostingImpact+storedLexiconCovering+storedSearchScopeIndex); err != nil {
			return false, err
		}
		_, err := tx.ExecContext(ctx, "UPDATE catalog_search_lexicon_progress SET pending=0 WHERE id=1")
		return err == nil, err
	}
	locked, collation := "", ""
	if dialect == store.Postgres {
		locked, collation = " FOR NO KEY UPDATE", postgresLexemeCollation
	}
	batch := "WITH wanted AS MATERIALIZED (SELECT t.key FROM catalog_titles t WHERE t.key>? AND t.key<=? ORDER BY t.key" + locked + ") "
	if _, err := tx.ExecContext(ctx, batch+lexemeInsertSQL("t.key IN (SELECT key FROM wanted)", "a.key IN (SELECT key FROM wanted)", collation), last, high); err != nil {
		return false, err
	}
	// The same rows are locked until this transaction publishes their
	// lexemes, postings, and progress together.
	const bound = "t.key>? AND t.key<=?"
	const titleKeys = " IN (SELECT t.key FROM catalog_titles t WHERE " + bound + ")"
	const franchiseKeys = " IN (SELECT t.collection_id FROM catalog_titles t WHERE " + bound + " AND t.collection_id>0)"
	const members = "INSERT INTO catalog_search_franchise_members(key,collection_id) SELECT t.key,t.collection_id FROM catalog_titles t WHERE " +
		bound + " AND t.type='movie' AND t.adult=0 AND t.collection_id>0 ON CONFLICT(key) DO UPDATE SET collection_id=excluded.collection_id"
	if _, err := tx.ExecContext(ctx, members, last, high); err != nil {
		return false, err
	}
	pg := dialect == store.Postgres
	deleteTitles, insertTitles := storedPostingsRebuildSQL(titleKeys, false, pg)
	if _, err := tx.ExecContext(ctx, deleteTitles, last, high, last, high); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, insertTitles, last, high); err != nil {
		return false, err
	}
	deleteFranchises, insertFranchises := storedPostingsRebuildSQL(franchiseKeys, true, pg)
	if _, err := tx.ExecContext(ctx, deleteFranchises, last, high, last, high); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, insertFranchises, last, high); err != nil {
		return false, err
	}
	_, err = tx.ExecContext(ctx, "UPDATE catalog_search_lexicon_progress SET last_key=? WHERE id=1", high)
	return false, err
}

func (c *Catalog) RunPostgresStoredLexicon(ctx context.Context) {
	if store.DialectOf(c.db) != store.Postgres {
		return
	}
	for ctx.Err() == nil {
		filled, err := c.fillPostgresStoredLexicon(ctx)
		if filled && err == nil {
			var ready bool
			ready, err = c.finishPostgresStoredLexicon(ctx)
			if ready {
				return
			}
		}
		delay := 25 * time.Millisecond
		if err != nil && ctx.Err() == nil {
			c.log.Warn("catalog: retry stored search lexicon backfill", "err", err)
			delay = 15 * time.Second
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (c *Catalog) fillPostgresStoredLexicon(ctx context.Context) (bool, error) {
	db := store.BackgroundDB(c.db)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if err := store.LockKey(ctx, store.Postgres, tx, storedLexiconComponent); err != nil {
		return false, err
	}
	done, err := fillStoredLexiconBatch(ctx, tx, store.Postgres)
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return done, nil
}

func (c *Catalog) finishPostgresStoredLexicon(ctx context.Context) (bool, error) {
	db := store.BackgroundDB(c.db)
	var pending int
	if err := db.QueryRowContext(ctx, "SELECT pending FROM catalog_search_lexicon_progress WHERE id=1").Scan(&pending); err != nil || pending == 0 {
		return pending == 0 && err == nil, err
	}
	return store.TryPostgresIndexBuild(ctx, db, func(conn *sql.Conn) error {
		if err := store.BuildPostgresIndex(ctx, conn, "catalog_lexeme_key_fields", "catalog_search_lexemes(key,field,id)"); err != nil {
			return err
		}
		if err := store.BuildPostgresIndex(ctx, conn, "catalog_lexeme_key_words", "catalog_search_lexemes(key,field,words)"); err != nil {
			return err
		}
		if err := store.BuildPostgresIndex(ctx, conn, "catalog_search_root_release_scope", "catalog_titles(type,adult,release_known,released_ts,key)"); err != nil {
			return err
		}
		if err := store.BuildPostgresIndex(ctx, conn, "catalog_search_title_admission", postgresStoredSearchAdmissionIndexDef); err != nil {
			return err
		}
		_, err := conn.ExecContext(ctx, "UPDATE catalog_search_lexicon_progress SET pending=0 WHERE id=1 AND pending=2")
		return err
	})
}

// postgresLexemeAlphabet spells out Unicode classes because PostgreSQL's
// character classes depend on the database collation.
func postgresLexemeAlphabet(class *unicode.RangeTable) string {
	var out strings.Builder
	add := func(lo, hi, step uint32) {
		if step == 1 && lo != hi && class != unicode.Mn {
			out.WriteRune(rune(lo))
			out.WriteByte('-')
			out.WriteRune(rune(hi))
			return
		}
		for point := lo; point <= hi; point += step {
			out.WriteRune(rune(point))
		}
	}
	for _, span := range class.R16 {
		add(uint32(span.Lo), uint32(span.Hi), uint32(span.Stride))
	}
	for _, span := range class.R32 {
		add(span.Lo, span.Hi, span.Stride)
	}
	return out.String()
}
