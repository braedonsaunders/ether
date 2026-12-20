package catalog

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"math/bits"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
	"modernc.org/sqlite"
)

// Spelling candidates in frequency order.
//
// A misspelled query word finds its candidates through deletion
// signatures (catalog_search_spellings): every vocabulary word that shares
// one. How many words share a signature grows with the vocabulary, so the
// read did too. catalog_search_spelling_bands holds the same pairs ordered
// by frequency band, a power of two of the word's documents, most frequent
// first. A query reads at most storedSpellingCandidates words per signature
// from the front of that order: the same bound a search engine puts on a
// fuzzy term's expansions, deterministic, and independent of library size.
//
//   - Version 1 creates the table and installs its writers. On SQLite they
//     are connection TEMP triggers (installSQLiteSpellingBandsSession), as
//     the spelling triggers are; on PostgreSQL the frequency fold keeps it.
//   - Version 2 fills it from the spellings written before version 1, in
//     chunks after the server listens. Readers keep the unbounded read until
//     version 2 is recorded (storedSpellingBandsReady).
const (
	storedSpellingBandsComponent = "catalog_search_spelling_bands"
	storedSpellingBandsWriters   = 1
	storedSpellingBandsBackfill  = 2
	// storedSpellingCandidates bounds the words read per signature.
	storedSpellingCandidates = 16
	// storedSpellingBandsBatch is how many spellings one backfill chunk copies.
	storedSpellingBandsBatch = 5000
)

// spellingBand is a word's frequency band: 64 less the bit length of its
// document count, so a more frequent word has a smaller band and comes
// first. A band changes only when the count crosses a power of two.
func spellingBand(documents int64) int64 {
	if documents <= 0 {
		return 64
	}
	return int64(64 - bits.Len64(uint64(documents)))
}

const sqliteSpellingBandsTable = `
CREATE TABLE IF NOT EXISTS catalog_search_spelling_bands (
 signature TEXT NOT NULL,
 band INTEGER NOT NULL,
 word TEXT NOT NULL,
 PRIMARY KEY(signature,band,word)
) WITHOUT ROWID;
`

const postgresSpellingBandsTable = `
CREATE TABLE IF NOT EXISTS catalog_search_spelling_bands (
 signature TEXT COLLATE "C" NOT NULL,
 band INTEGER NOT NULL,
 word TEXT COLLATE "C" NOT NULL,
 PRIMARY KEY(signature,band,word)
);
CREATE OR REPLACE FUNCTION ether_spelling_band(documents BIGINT) RETURNS INTEGER
LANGUAGE SQL IMMUTABLE STRICT PARALLEL SAFE AS $$
 SELECT CASE WHEN documents<=0 THEN 64 ELSE 64-length(ltrim(CAST(CAST(documents AS bit(64)) AS TEXT),'0')) END
$$;
`

// The band rows follow the frequency row as the spelling rows do: added
// with a word's first document, moved when its count crosses a power of
// two, and removed with its last. An upsert's update fires the update
// trigger, and a posting delete lowers the count before it deletes the
// emptied row, so the update trigger also removes an emptied word's rows.
const sqliteTempSpellingBandTriggers = `
CREATE TEMP TRIGGER IF NOT EXISTS catalog_search_spelling_bands_insert AFTER INSERT ON main.catalog_search_frequency
WHEN substr(NEW.gram,1,2)='v:' AND length(NEW.gram) BETWEEN 5 AND 22 AND NEW.documents>0 BEGIN
 INSERT INTO catalog_search_spelling_bands(signature,band,word)
 SELECT signature.value,ether_spelling_band(NEW.documents),substr(NEW.gram,3)
 FROM json_each(ether_lexeme_signatures(substr(NEW.gram,3))) AS signature
 WHERE 1 ON CONFLICT DO NOTHING;
END;
CREATE TEMP TRIGGER IF NOT EXISTS catalog_search_spelling_bands_update AFTER UPDATE OF documents ON main.catalog_search_frequency
WHEN substr(NEW.gram,1,2)='v:' AND length(NEW.gram) BETWEEN 5 AND 22
 AND ether_spelling_band(OLD.documents)<>ether_spelling_band(NEW.documents) BEGIN
 DELETE FROM catalog_search_spelling_bands WHERE band=ether_spelling_band(OLD.documents) AND word=substr(OLD.gram,3)
 AND signature IN (SELECT value FROM json_each(ether_lexeme_signatures(substr(OLD.gram,3))));
 INSERT INTO catalog_search_spelling_bands(signature,band,word)
 SELECT signature.value,ether_spelling_band(NEW.documents),substr(NEW.gram,3)
 FROM json_each(ether_lexeme_signatures(substr(NEW.gram,3))) AS signature
 WHERE NEW.documents>0 ON CONFLICT DO NOTHING;
END;
CREATE TEMP TRIGGER IF NOT EXISTS catalog_search_spelling_bands_delete AFTER DELETE ON main.catalog_search_frequency
WHEN substr(OLD.gram,1,2)='v:' AND length(OLD.gram) BETWEEN 5 AND 22 AND OLD.documents>0 BEGIN
 DELETE FROM catalog_search_spelling_bands WHERE band=ether_spelling_band(OLD.documents) AND word=substr(OLD.gram,3)
 AND signature IN (SELECT value FROM json_each(ether_lexeme_signatures(substr(OLD.gram,3))));
END;
`

const sqliteSpellingBandsInstalled = `SELECT EXISTS(
	SELECT 1 FROM main.sqlite_schema WHERE type='table' AND name='catalog_search_spelling_bands')`

func init() {
	sqlite.MustRegisterDeterministicScalarFunction("ether_spelling_band", 1,
		func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
			documents, _ := args[0].(int64)
			return spellingBand(documents), nil
		})
	store.RegisterAfter(storedSpellingBandsComponent, storedLexiconComponent)
	store.Register(storedSpellingBandsComponent, storedSpellingBandsWriters, "")
	store.RegisterSQLiteApply(storedSpellingBandsComponent, storedSpellingBandsWriters, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, sqliteSpellingBandsTable)
		return err
	})
	store.RegisterPostgresApply(storedSpellingBandsComponent, storedSpellingBandsWriters, func(ctx context.Context, tx *sql.Tx) error {
		exists, err := storedPostingTableExists(ctx, tx, store.Postgres)
		if err != nil || !exists {
			// A new stored search installs the table with its writers.
			return err
		}
		_, err = tx.ExecContext(ctx, postgresStoredPostingFunctions())
		return err
	})
	store.Register(storedSpellingBandsComponent, storedSpellingBandsBackfill, "")
	store.RegisterSQLiteChunks(storedSpellingBandsComponent, storedSpellingBandsBackfill, fillSpellingBandsChunks(store.SQLite))
	store.RegisterPostgresChunks(storedSpellingBandsComponent, storedSpellingBandsBackfill, fillSpellingBandsChunks(store.Postgres))
	store.RegisterSQLiteSessionSetup(installSQLiteSpellingBandsSession)
}

// installSQLiteSpellingBandsSession puts the band writers on a connection
// once both the stored search and the band table exist.
func installSQLiteSpellingBandsSession(ctx context.Context, session store.SQLiteSession) (bool, error) {
	for _, query := range []string{sqliteStoredLexiconInstalled, sqliteSpellingBandsInstalled} {
		ready, err := session.QueryBoolContext(ctx, query)
		if err != nil || !ready {
			return ready, err
		}
	}
	return true, session.ExecContext(ctx, sqliteTempSpellingBandTriggers)
}

// fillSpellingBandsChunks copies the spellings written before the band
// writers, in (signature,word) order. A pair the writers already banded is
// kept: they banded it from the same count. On PostgreSQL the chunk holds
// its words' frequency rows until it commits, so a fold cannot move a band
// between the chunk's read and its write. The first chunk, which an online
// upgrade runs before the server listens, does no work.
func fillSpellingBandsChunks(dialect store.Dialect) func(context.Context, *sql.Tx, string) (string, bool, error) {
	return func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
		if cursor == "" {
			return "start", false, nil
		}
		if dialect == store.SQLite {
			var installed bool
			if err := tx.QueryRowContext(ctx, sqliteStoredLexiconInstalled).Scan(&installed); err != nil || !installed {
				return "", err == nil, err
			}
		} else if exists, err := storedPostingTableExists(ctx, tx, dialect); err != nil || !exists {
			return "", err == nil, err
		}
		var signature, word string
		if after, ok := strings.CutPrefix(cursor, "after:"); ok {
			signature, word, _ = strings.Cut(after, "\x00")
		}
		collation := ""
		if dialect == store.Postgres {
			collation = postgresLexemeCollation
		}
		after := `(s.signature` + collation + `>? OR s.signature` + collation + `=? AND s.word` + collation + `>?)`
		var last struct{ signature, word string }
		err := tx.QueryRowContext(ctx, `SELECT signature,word FROM (SELECT s.signature,s.word FROM catalog_search_spellings s
			WHERE `+after+` ORDER BY s.signature`+collation+`,s.word`+collation+` LIMIT ?) AS batch
			ORDER BY signature`+collation+` DESC,word`+collation+` DESC LIMIT 1`,
			signature, signature, word, storedSpellingBandsBatch).Scan(&last.signature, &last.word)
		if errors.Is(err, sql.ErrNoRows) {
			return "", true, nil
		}
		if err != nil {
			return "", false, err
		}
		upTo := `(s.signature` + collation + `<? OR s.signature` + collation + `=? AND s.word` + collation + `<=?)`
		args := []any{signature, signature, word, last.signature, last.signature, last.word}
		if dialect == store.Postgres {
			if _, err := tx.ExecContext(ctx, `SELECT 1 FROM catalog_search_spellings s
				JOIN catalog_search_frequency f ON f.gram=('v:'||s.word)`+collation+`
				WHERE `+after+` AND `+upTo+` FOR SHARE OF f`, args...); err != nil {
				return "", false, err
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_search_spelling_bands(signature,band,word)
			SELECT s.signature,ether_spelling_band(f.documents),s.word FROM catalog_search_spellings s
			JOIN catalog_search_frequency f ON f.gram=('v:'||s.word)`+collation+`
			WHERE `+after+` AND `+upTo+` AND f.documents>0
			ON CONFLICT DO NOTHING`, args...); err != nil {
			return "", false, err
		}
		return "after:" + last.signature + "\x00" + last.word, false, nil
	}
}

const storedSpellingBandsReadyKey = "catalog:stored-spelling-bands-ready"

// storedSpellingBandsReady reports whether every spelling is banded, so a
// spelling read takes each signature's most frequent words. Yes is
// remembered.
func (c *Catalog) storedSpellingBandsReady(ctx context.Context) bool {
	if c.storedSpellingBandsDone.Load() {
		return true
	}
	ready, _ := reqmemo.Do(ctx, storedSpellingBandsReadyKey, func() (bool, error) {
		applied, err := store.Applied(ctx, c.db, storedSpellingBandsComponent, storedSpellingBandsBackfill)
		if err != nil || !applied {
			return false, nil
		}
		c.storedSpellingBandsDone.Store(true)
		return true, nil
	})
	return ready
}

// bandedSpellingMatches reads each signature's storedSpellingCandidates
// most frequent words, then keeps the nearest searchNearPerWord of them by
// edits, documents and word.
func (c *Catalog) bandedSpellingMatches(ctx context.Context, word string, edits int, signatures []string) ([]storedSpelling, error) {
	arms := make([]string, len(signatures))
	args := make([]any, 0, 2*len(signatures)+3)
	for i, signature := range signatures {
		arms[i] = `SELECT word FROM (SELECT b.word FROM catalog_search_spelling_bands b WHERE b.signature=?
			ORDER BY b.band,b.word LIMIT ?) AS s` + strconv.Itoa(i)
		args = append(args, signature, storedSpellingCandidates)
	}
	query := `WITH words(word) AS MATERIALIZED (` + strings.Join(arms, " UNION ALL ") + `)
	SELECT w.word,f.documents,ether_rank_distance(?,w.word,?) FROM words w
	JOIN catalog_search_frequency f ON f.gram='v:'||w.word WHERE w.word<>?`
	args = append(args, word, edits, word)
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type near struct {
		storedSpelling
		edits int
	}
	var found []near
	seen := make(map[string]bool)
	for rows.Next() {
		var match near
		if err := rows.Scan(&match.word, &match.documents, &match.edits); err != nil {
			return nil, err
		}
		if match.edits <= edits && !seen[match.word] {
			seen[match.word] = true
			found = append(found, match)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.SortFunc(found, func(a, b near) int {
		switch {
		case a.edits != b.edits:
			return a.edits - b.edits
		case a.documents != b.documents:
			if a.documents > b.documents {
				return -1
			}
			return 1
		}
		return strings.Compare(a.word, b.word)
	})
	out := make([]storedSpelling, 0, min(len(found), searchNearPerWord))
	for _, match := range found[:min(len(found), searchNearPerWord)] {
		out = append(out, match.storedSpelling)
	}
	return out, nil
}
