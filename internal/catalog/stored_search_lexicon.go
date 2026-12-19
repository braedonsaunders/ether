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

// Pending queues hold the keys a writer without the per-connection
// TEMP sync triggers changed (see sqliteLexiconPersistentTriggers).
// The done tables are the within-statement handshake between the TEMP
// triggers and the persisted invalidation triggers; they are empty
// between statements.
const storedLexiconPendingSchema = `
CREATE TABLE IF NOT EXISTS catalog_search_lexicon_pending (
	key BIGINT PRIMARY KEY
);
CREATE TABLE IF NOT EXISTS catalog_search_franchise_pending (
	collection_id BIGINT PRIMARY KEY
);
CREATE TABLE IF NOT EXISTS catalog_search_lexicon_done (
	key BIGINT PRIMARY KEY
);
CREATE TABLE IF NOT EXISTS catalog_search_franchise_done (
	collection_id BIGINT PRIMARY KEY
);
`

var storedLexiconPendingTables = []string{
	"catalog_search_lexicon_pending",
	"catalog_search_franchise_pending",
	"catalog_search_lexicon_done",
	"catalog_search_franchise_done",
}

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
	// Version 2 makes the SQLite schema rollback-safe: the version-1
	// persisted triggers called app-registered functions, so a
	// rolled-back binary or the stock sqlite3 CLI could no longer write
	// catalogue rows. PostgreSQL keeps its functions inside the
	// database and needs no change.
	store.Register(storedLexiconComponent, 2, "")
	store.RegisterSQLiteChunks(storedLexiconComponent, 2, installSQLiteStoredLexiconRollbackChunk)
	store.RegisterSQLiteSessionSetup(installSQLiteStoredLexiconSession)
	for _, table := range storedLexiconRestoreTables {
		store.RegisterLocalTable(table)
	}
	for _, table := range storedLexiconPendingTables {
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
				DELETE FROM catalog_search_lexicon_pending;
				DELETE FROM catalog_search_franchise_pending;
				DELETE FROM catalog_search_lexicon_done;
				DELETE FROM catalog_search_franchise_done;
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
		_, err := tx.ExecContext(ctx, storedLexiconSchema+storedLexiconPendingSchema+storedSearchPostingSchema+storedSearchPostingIndexes+sqliteStoredPostingTriggers+sqliteLexiconPersistentTriggers())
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

// installSQLiteStoredLexiconRollbackChunk (version 2) replaces the
// version-1 persisted triggers, whose bodies called app-registered
// functions, with pure-SQL invalidation triggers and pending queues.
// Synchronous maintenance moves to per-connection TEMP triggers.
func installSQLiteStoredLexiconRollbackChunk(ctx context.Context, tx *sql.Tx, _ string) (string, bool, error) {
	_, err := tx.ExecContext(ctx, sqliteLexiconLegacyTriggerDrops+storedLexiconPendingSchema+sqliteStoredPostingTriggers+sqliteLexiconPersistentTriggers())
	return "", err == nil, err
}

// installSQLiteStoredLexiconSession installs this connection's TEMP
// sync triggers. It reports not-ready
// until the lexicon tables exist, so connections opened before the
// migration (or to other SQLite databases) stay untouched.
func installSQLiteStoredLexiconSession(ctx context.Context, session store.SQLiteSession) (bool, error) {
	ready, err := session.QueryBoolContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='catalog_search_lexicon_pending')
		AND EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='catalog_search_lexemes')
		AND EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='catalog_titles')`)
	if err != nil || !ready {
		return ready, err
	}
	err = session.ExecContext(ctx, sqliteLexiconTempTriggers()+sqliteTempSpellingTrigger)
	return err == nil, err
}

func int64KeyArgs(keys []int64) []any {
	args := make([]any, len(keys))
	for i, key := range keys {
		args[i] = key
	}
	return args
}

func repeatInt64KeyArgs(keys []int64, times int) []any {
	args := make([]any, 0, len(keys)*times)
	for range times {
		for _, key := range keys {
			args = append(args, key)
		}
	}
	return args
}

// drainSQLiteStoredLexiconPending rebuilds the stored rows for keys a
// writer without the TEMP sync triggers queued (a rolled-back binary,
// the stock sqlite3 CLI, or a connection opened outside store). Each
// batch of pending keys commits its lexemes, postings and queue
// deletions together, so a restart resumes from the queue.
func drainSQLiteStoredLexiconPending(ctx context.Context, db *sql.DB) error {
	if store.DialectOf(db) != store.SQLite {
		return nil
	}
	var exists bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='catalog_search_lexicon_pending')`).Scan(&exists); err != nil || !exists {
		return err
	}
	// A done row surviving to startup means its handshake never
	// completed; rebuild those keys rather than trust them.
	if _, err := db.ExecContext(ctx, `INSERT OR IGNORE INTO catalog_search_lexicon_pending(key) SELECT key FROM catalog_search_lexicon_done;
		DELETE FROM catalog_search_lexicon_done;
		INSERT OR IGNORE INTO catalog_search_franchise_pending(collection_id) SELECT collection_id FROM catalog_search_franchise_done;
		DELETE FROM catalog_search_franchise_done`); err != nil {
		return err
	}
	for {
		done, err := drainSQLiteStoredLexiconPendingBatch(ctx, db)
		if err != nil || done {
			return err
		}
		if _, err := store.TruncateWAL(ctx, db, 0); err != nil {
			return err
		}
	}
}

func drainSQLiteStoredLexiconPendingBatch(ctx context.Context, db *sql.DB) (bool, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	readKeys := func(query string) ([]int64, error) {
		rows, err := tx.QueryContext(ctx, query, storedLexiconBatch)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var keys []int64
		for rows.Next() {
			var key int64
			if err := rows.Scan(&key); err != nil {
				return nil, err
			}
			keys = append(keys, key)
		}
		return keys, rows.Err()
	}
	keys, err := readKeys("SELECT key FROM catalog_search_lexicon_pending ORDER BY key LIMIT ?")
	if err != nil {
		return false, err
	}
	franchises, err := readKeys("SELECT collection_id FROM catalog_search_franchise_pending ORDER BY collection_id LIMIT ?")
	if err != nil {
		return false, err
	}
	if len(keys) == 0 && len(franchises) == 0 {
		return true, nil
	}
	franchiseSet := make(map[int64]bool, len(franchises))
	for _, id := range franchises {
		franchiseSet[id] = true
	}
	if len(keys) > 0 {
		ph := placeholders(len(keys))
		if _, err := tx.ExecContext(ctx, "DELETE FROM catalog_search_lexemes WHERE field<>5 AND key IN ("+ph+")", int64KeyArgs(keys)...); err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx, lexemeInsertSQL("t.key IN ("+ph+")", "a.key IN ("+ph+")", ""), repeatInt64KeyArgs(keys, 3)...); err != nil {
			return false, err
		}
		deleteSQL, insertSQL := storedPostingsRebuildSQL(" IN ("+ph+")", false, false)
		if _, err := tx.ExecContext(ctx, deleteSQL, repeatInt64KeyArgs(keys, 2)...); err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx, insertSQL, int64KeyArgs(keys)...); err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_search_spellings(signature,word)
			SELECT signature.value,substr(p.gram,3) FROM catalog_search_postings p
			CROSS JOIN json_each(ether_lexeme_signatures(substr(p.gram,3))) AS signature
			WHERE p.key IN (`+ph+`) AND substr(p.gram,1,2)='v:' AND length(p.gram) BETWEEN 5 AND 22
			ON CONFLICT(signature,word) DO NOTHING`, int64KeyArgs(keys)...); err != nil {
			return false, err
		}
		rows, err := tx.QueryContext(ctx, "SELECT DISTINCT collection_id FROM catalog_titles WHERE key IN ("+ph+") AND collection_id>0", int64KeyArgs(keys)...)
		if err != nil {
			return false, err
		}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return false, err
			}
			if !franchiseSet[id] {
				franchiseSet[id] = true
				franchises = append(franchises, id)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return false, err
		}
		if err := rows.Close(); err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM catalog_search_lexicon_pending WHERE key IN ("+ph+")", int64KeyArgs(keys)...); err != nil {
			return false, err
		}
	}
	if len(franchises) > 0 {
		ph := placeholders(len(franchises))
		queued := franchises[:min(len(franchises), storedLexiconBatch)]
		queuedPH := placeholders(len(queued))
		if _, err := tx.ExecContext(ctx, "DELETE FROM catalog_search_lexemes WHERE field=5 AND key IN ("+queuedPH+")", int64KeyArgs(queued)...); err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx, insertLexemeRows(franchiseLexemeRows("f.collection_id IN ("+queuedPH+")"), ""), int64KeyArgs(queued)...); err != nil {
			return false, err
		}
		deleteSQL, insertSQL := storedPostingsRebuildSQL(" IN ("+ph+")", true, false)
		if _, err := tx.ExecContext(ctx, deleteSQL, repeatInt64KeyArgs(franchises, 2)...); err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx, insertSQL, int64KeyArgs(franchises)...); err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM catalog_search_franchise_pending WHERE collection_id IN ("+queuedPH+")", int64KeyArgs(queued)...); err != nil {
			return false, err
		}
	}
	return false, tx.Commit()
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
