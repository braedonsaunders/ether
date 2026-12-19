package catalog

import (
	"strings"
	"unicode"
)

func titleLexemeRows(where string) string {
	return `SELECT t.key,n.field,CASE n.field WHEN 0 THEN t.title WHEN 1 THEN t.original_title
		WHEN 2 THEN t.english_title ELSE t.collection_name END AS name
		FROM catalog_titles t CROSS JOIN (
			SELECT 0 AS field UNION ALL SELECT 1 UNION ALL SELECT 2 UNION ALL SELECT 4
		) n WHERE t.adult=0 AND t.type IN ('movie','show','season','episode') AND (` + where + `)`
}

func alternateLexemeRows(where string) string {
	return `SELECT a.key,3 AS field,a.title AS name FROM catalog_alt_titles a
		JOIN catalog_titles t ON t.key=a.key WHERE t.adult=0
		AND t.type IN ('movie','show','season','episode') AND (` + where + `)`
}

func insertLexemeRows(rows, collation string) string {
	return `INSERT INTO catalog_search_lexemes(key,field,name,words)
		SELECT key,field,name,ether_lexeme_words(name) FROM (` + rows + `) AS names
		WHERE name` + collation + `<>'' ON CONFLICT(key,field,name) DO NOTHING;`
}

func franchiseLexemeRows(where string) string {
	return "SELECT f.collection_id AS key,5 AS field,f.name FROM catalog_franchises f WHERE f.member_count>=2 AND (" + where + ")"
}

func lexemeInsertSQL(titles, alternatives, collation string) string {
	franchises := franchiseLexemeRows("f.collection_id IN (SELECT t.collection_id FROM catalog_titles t WHERE (" + titles + ") AND t.collection_id>0)")
	return insertLexemeRows(titleLexemeRows(titles)+" UNION ALL "+alternateLexemeRows(alternatives)+" UNION ALL "+franchises, collation)
}

func postingSortFactsChanged() string {
	return "OLD.year<>NEW.year OR " + searchPostingUndated("OLD") + "<>" + searchPostingUndated("NEW") +
		" OR " + searchImpactBand("OLD") + "<>" + searchImpactBand("NEW")
}

func sqliteLexiconTriggers() string {
	return `
CREATE TRIGGER IF NOT EXISTS catalog_stored_lexicon_title_insert AFTER INSERT ON catalog_titles BEGIN
 ` + lexemeInsertSQL("t.key=NEW.key", "a.key=NEW.key", "") + rebuildStoredPostings("=NEW.key", false, false) + `
 INSERT OR REPLACE INTO catalog_search_lexicon_done(key) VALUES(NEW.key);
END;
CREATE TRIGGER IF NOT EXISTS catalog_stored_lexicon_title_update
 AFTER UPDATE OF key,type,adult,title,original_title,english_title,collection_name ON catalog_titles
 WHEN OLD.key IS NOT NEW.key OR OLD.type IS NOT NEW.type OR OLD.adult IS NOT NEW.adult OR
      OLD.title IS NOT NEW.title OR OLD.original_title IS NOT NEW.original_title OR
      OLD.english_title IS NOT NEW.english_title OR OLD.collection_name IS NOT NEW.collection_name
 BEGIN
 DELETE FROM catalog_search_lexemes WHERE key=OLD.key AND field<>5;
 DELETE FROM catalog_search_postings WHERE key=OLD.key AND OLD.key<>NEW.key AND substr(gram,1,2)<>'f:';
 ` + lexemeInsertSQL("t.key=NEW.key", "a.key=NEW.key", "") + rebuildStoredPostings("=NEW.key", false, false) + `
 INSERT OR REPLACE INTO catalog_search_lexicon_done(key) VALUES(NEW.key);
END;
CREATE TRIGGER IF NOT EXISTS catalog_stored_lexicon_title_delete AFTER DELETE ON catalog_titles BEGIN
 DELETE FROM catalog_search_lexemes WHERE key=OLD.key AND field<>5;
 DELETE FROM catalog_search_postings WHERE key=OLD.key AND substr(gram,1,2)<>'f:';
 INSERT OR REPLACE INTO catalog_search_lexicon_done(key) VALUES(OLD.key);
END;
CREATE TRIGGER IF NOT EXISTS catalog_stored_lexicon_alt_insert AFTER INSERT ON catalog_alt_titles BEGIN
 ` + insertLexemeRows(alternateLexemeRows("a.key=NEW.key AND a.title=NEW.title"), "") + rebuildStoredPostings("=NEW.key", false, false) + `
 INSERT OR REPLACE INTO catalog_search_lexicon_done(key) VALUES(NEW.key);
END;
CREATE TRIGGER IF NOT EXISTS catalog_stored_lexicon_alt_delete AFTER DELETE ON catalog_alt_titles BEGIN
 DELETE FROM catalog_search_lexemes WHERE key=OLD.key AND field=3 AND name=OLD.title;
 ` + rebuildStoredPostings("=OLD.key", false, false) + `
 INSERT OR REPLACE INTO catalog_search_lexicon_done(key) VALUES(OLD.key);
END;
CREATE TRIGGER IF NOT EXISTS catalog_stored_lexicon_alt_update AFTER UPDATE OF key,title ON catalog_alt_titles
 WHEN OLD.key IS NOT NEW.key OR OLD.title IS NOT NEW.title BEGIN
 DELETE FROM catalog_search_lexemes WHERE key=OLD.key AND field=3 AND name=OLD.title;
 ` + rebuildStoredPostings("=OLD.key AND OLD.key<>NEW.key", false, false) + insertLexemeRows(alternateLexemeRows("a.key=NEW.key AND a.title=NEW.title"), "") + rebuildStoredPostings("=NEW.key", false, false) + `
 INSERT OR REPLACE INTO catalog_search_lexicon_done(key) VALUES(OLD.key);
 INSERT OR REPLACE INTO catalog_search_lexicon_done(key) VALUES(NEW.key);
END;
CREATE TRIGGER IF NOT EXISTS catalog_stored_lexicon_franchise_insert AFTER INSERT ON catalog_franchises BEGIN
 ` + insertLexemeRows(franchiseLexemeRows("f.collection_id=NEW.collection_id"), "") + rebuildStoredPostings("=NEW.collection_id", true, false) + `
 INSERT OR REPLACE INTO catalog_search_franchise_done(collection_id) VALUES(NEW.collection_id);
END;
CREATE TRIGGER IF NOT EXISTS catalog_stored_lexicon_franchise_delete AFTER DELETE ON catalog_franchises BEGIN
 DELETE FROM catalog_search_lexemes WHERE key=OLD.collection_id AND field=5;
 DELETE FROM catalog_search_postings WHERE key=OLD.collection_id AND substr(gram,1,2)='f:';
 INSERT OR REPLACE INTO catalog_search_franchise_done(collection_id) VALUES(OLD.collection_id);
END;
CREATE TRIGGER IF NOT EXISTS catalog_stored_lexicon_franchise_update AFTER UPDATE OF collection_id,name,member_count ON catalog_franchises
 WHEN OLD.collection_id IS NOT NEW.collection_id OR OLD.name IS NOT NEW.name OR (OLD.member_count>=2)<>(NEW.member_count>=2)
 BEGIN
 DELETE FROM catalog_search_lexemes WHERE key=OLD.collection_id AND field=5;
 DELETE FROM catalog_search_postings WHERE key=OLD.collection_id AND OLD.collection_id<>NEW.collection_id AND substr(gram,1,2)='f:';
 ` + insertLexemeRows(franchiseLexemeRows("f.collection_id=NEW.collection_id"), "") + rebuildStoredPostings("=NEW.collection_id", true, false) + `
 INSERT OR REPLACE INTO catalog_search_franchise_done(collection_id) VALUES(NEW.collection_id);
END;
CREATE TRIGGER IF NOT EXISTS catalog_search_franchise_member_insert AFTER INSERT ON catalog_titles
 WHEN NEW.type='movie' AND NEW.adult=0 AND NEW.collection_id>0 BEGIN
 INSERT INTO catalog_search_franchise_members(key,collection_id) VALUES(NEW.key,NEW.collection_id)
 ON CONFLICT(key) DO UPDATE SET collection_id=excluded.collection_id;
END;
CREATE TRIGGER IF NOT EXISTS catalog_search_franchise_member_update AFTER UPDATE OF key,type,adult,collection_id ON catalog_titles
 WHEN (OLD.collection_id>0 OR NEW.collection_id>0) AND
  (OLD.key IS NOT NEW.key OR OLD.type IS NOT NEW.type OR OLD.adult IS NOT NEW.adult OR OLD.collection_id IS NOT NEW.collection_id)
 BEGIN
 DELETE FROM catalog_search_franchise_members WHERE key=OLD.key;
 INSERT INTO catalog_search_franchise_members(key,collection_id) SELECT NEW.key,NEW.collection_id
 WHERE NEW.type='movie' AND NEW.adult=0 AND NEW.collection_id>0
 ON CONFLICT(key) DO UPDATE SET collection_id=excluded.collection_id;
END;
CREATE TRIGGER IF NOT EXISTS catalog_search_franchise_member_delete AFTER DELETE ON catalog_titles
 WHEN OLD.collection_id>0 BEGIN
 DELETE FROM catalog_search_franchise_members WHERE key=OLD.key;
END;
CREATE TRIGGER IF NOT EXISTS catalog_search_posting_title_impact
 AFTER UPDATE OF popularity,vote_count,year,released_ts,release_epoch,manual_type ON catalog_titles
 WHEN OLD.popularity IS NOT NEW.popularity OR OLD.vote_count IS NOT NEW.vote_count OR OLD.year<>NEW.year OR
      ` + searchPostingUndated("OLD") + "<>" + searchPostingUndated("NEW") + `
 BEGIN
 UPDATE catalog_search_postings SET band=` + searchImpactBand("NEW") + `,
 year=NEW.year,undated=` + searchPostingUndated("NEW") + ` WHERE key=NEW.key AND substr(gram,1,2)<>'f:'
 AND (band<>` + searchImpactBand("NEW") + ` OR year<>NEW.year OR undated<>` + searchPostingUndated("NEW") + `);
 INSERT OR REPLACE INTO catalog_search_lexicon_done(key) VALUES(NEW.key);
END;
CREATE TRIGGER IF NOT EXISTS catalog_search_alias_insert AFTER INSERT ON catalog_identity_alias BEGIN
 DELETE FROM catalog_search_postings WHERE key=NEW.old_key AND substr(gram,1,2)<>'f:';
 INSERT OR REPLACE INTO catalog_search_lexicon_done(key) VALUES(NEW.old_key);
END;
CREATE TRIGGER IF NOT EXISTS catalog_search_alias_delete AFTER DELETE ON catalog_identity_alias BEGIN
 ` + rebuildStoredPostings("=OLD.old_key", false, false) + `
 INSERT OR REPLACE INTO catalog_search_lexicon_done(key) VALUES(OLD.old_key);
END;
CREATE TRIGGER IF NOT EXISTS catalog_search_alias_update AFTER UPDATE OF old_key ON catalog_identity_alias
 WHEN OLD.old_key<>NEW.old_key BEGIN
 DELETE FROM catalog_search_postings WHERE key=NEW.old_key AND substr(gram,1,2)<>'f:';
 ` + rebuildStoredPostings("=OLD.old_key", false, false) + `
 INSERT OR REPLACE INTO catalog_search_lexicon_done(key) VALUES(OLD.old_key);
 INSERT OR REPLACE INTO catalog_search_lexicon_done(key) VALUES(NEW.old_key);
END;
`
}

// sqliteLexiconTempTriggers is the full synchronous lexeme/postings
// maintenance above, installed per connection. Its bodies call
// ether_lexeme_words, ether_lexeme_terms and ether_search_band, which
// only this process registers, so the triggers must never be persisted:
// a rolled-back binary or the stock sqlite3 CLI has to keep writing
// catalogue rows on a database this build upgraded.
func sqliteLexiconTempTriggers() string {
	return strings.ReplaceAll(sqliteLexiconTriggers(), "CREATE TRIGGER IF NOT EXISTS", "CREATE TEMP TRIGGER IF NOT EXISTS")
}

// The TEMP sync triggers cannot be seen from a persisted trigger body
// (a main-schema trigger resolves table names in the main schema, so a
// TEMP marker table is invisible to it). Instead each TEMP trigger
// records the keys it maintained in the real catalog_search_lexicon_done
// (franchises: catalog_search_franchise_done) tables, and the persisted
// invalidation trigger for the same change checks and clears that
// record: present means this process already maintained the key
// synchronously, absent means the writer had no TEMP triggers (a
// rolled-back binary or the stock sqlite3 CLI) and the key must be
// invalidated and queued. TEMP triggers fire before main-schema
// triggers for the same event; a done row that somehow survives to
// startup is treated as pending by the drain, so a missed handshake
// rebuilds instead of going stale.
func lexiconNotDone(expr string) string {
	return "NOT EXISTS (SELECT 1 FROM catalog_search_lexicon_done WHERE key=" + expr + ")"
}

func franchiseNotDone(expr string) string {
	return "NOT EXISTS (SELECT 1 FROM catalog_search_franchise_done WHERE collection_id=" + expr + ")"
}

// sqliteLexiconPersistentTriggers only use built-ins so any SQLite
// writer can run them. They keep no lexemes themselves: a change the
// TEMP sync triggers did not maintain clears the title's stored rows
// and queues its key in catalog_search_lexicon_pending (franchises in
// catalog_search_franchise_pending) instead of leaving stale matches.
func sqliteLexiconPersistentTriggers() string {
	return `
CREATE TRIGGER IF NOT EXISTS catalog_stored_lexicon_title_insert AFTER INSERT ON catalog_titles BEGIN
 INSERT OR IGNORE INTO catalog_search_lexicon_pending(key) SELECT NEW.key WHERE ` + lexiconNotDone("NEW.key") + `;
 DELETE FROM catalog_search_lexicon_done WHERE key=NEW.key;
END;
CREATE TRIGGER IF NOT EXISTS catalog_stored_lexicon_title_update
 AFTER UPDATE OF key,type,adult,title,original_title,english_title,collection_name ON catalog_titles
 WHEN OLD.key IS NOT NEW.key OR OLD.type IS NOT NEW.type OR OLD.adult IS NOT NEW.adult OR
      OLD.title IS NOT NEW.title OR OLD.original_title IS NOT NEW.original_title OR
      OLD.english_title IS NOT NEW.english_title OR OLD.collection_name IS NOT NEW.collection_name
 BEGIN
 DELETE FROM catalog_search_lexemes WHERE key=OLD.key AND field<>5 AND ` + lexiconNotDone("NEW.key") + `;
 DELETE FROM catalog_search_postings WHERE key=OLD.key AND substr(gram,1,2)<>'f:' AND ` + lexiconNotDone("NEW.key") + `;
 DELETE FROM catalog_search_lexicon_pending WHERE key=OLD.key AND OLD.key<>NEW.key;
 INSERT OR IGNORE INTO catalog_search_lexicon_pending(key) SELECT NEW.key WHERE ` + lexiconNotDone("NEW.key") + `;
 DELETE FROM catalog_search_lexicon_done WHERE key=NEW.key;
END;
CREATE TRIGGER IF NOT EXISTS catalog_stored_lexicon_title_delete AFTER DELETE ON catalog_titles BEGIN
 DELETE FROM catalog_search_lexemes WHERE key=OLD.key AND field<>5 AND ` + lexiconNotDone("OLD.key") + `;
 DELETE FROM catalog_search_postings WHERE key=OLD.key AND substr(gram,1,2)<>'f:' AND ` + lexiconNotDone("OLD.key") + `;
 DELETE FROM catalog_search_lexicon_pending WHERE key=OLD.key;
 DELETE FROM catalog_search_lexicon_done WHERE key=OLD.key;
END;
CREATE TRIGGER IF NOT EXISTS catalog_stored_lexicon_alt_insert AFTER INSERT ON catalog_alt_titles BEGIN
 DELETE FROM catalog_search_postings WHERE key=NEW.key AND substr(gram,1,2)<>'f:' AND ` + lexiconNotDone("NEW.key") + `;
 INSERT OR IGNORE INTO catalog_search_lexicon_pending(key) SELECT NEW.key WHERE ` + lexiconNotDone("NEW.key") + `;
 DELETE FROM catalog_search_lexicon_done WHERE key=NEW.key;
END;
CREATE TRIGGER IF NOT EXISTS catalog_stored_lexicon_alt_delete AFTER DELETE ON catalog_alt_titles BEGIN
 DELETE FROM catalog_search_lexemes WHERE key=OLD.key AND field=3 AND name=OLD.title AND ` + lexiconNotDone("OLD.key") + `;
 DELETE FROM catalog_search_postings WHERE key=OLD.key AND substr(gram,1,2)<>'f:' AND ` + lexiconNotDone("OLD.key") + `;
 INSERT OR IGNORE INTO catalog_search_lexicon_pending(key) SELECT OLD.key WHERE ` + lexiconNotDone("OLD.key") + `;
 DELETE FROM catalog_search_lexicon_done WHERE key=OLD.key;
END;
CREATE TRIGGER IF NOT EXISTS catalog_stored_lexicon_alt_update AFTER UPDATE OF key,title ON catalog_alt_titles
 WHEN OLD.key IS NOT NEW.key OR OLD.title IS NOT NEW.title BEGIN
 DELETE FROM catalog_search_lexemes WHERE key=OLD.key AND field=3 AND name=OLD.title AND ` + lexiconNotDone("OLD.key") + `;
 DELETE FROM catalog_search_postings WHERE key=OLD.key AND substr(gram,1,2)<>'f:' AND ` + lexiconNotDone("OLD.key") + `;
 DELETE FROM catalog_search_postings WHERE key=NEW.key AND substr(gram,1,2)<>'f:' AND ` + lexiconNotDone("NEW.key") + `;
 INSERT OR IGNORE INTO catalog_search_lexicon_pending(key) SELECT OLD.key WHERE ` + lexiconNotDone("OLD.key") + `;
 INSERT OR IGNORE INTO catalog_search_lexicon_pending(key) SELECT NEW.key WHERE ` + lexiconNotDone("NEW.key") + `;
 DELETE FROM catalog_search_lexicon_done WHERE key IN (OLD.key,NEW.key);
END;
CREATE TRIGGER IF NOT EXISTS catalog_stored_lexicon_franchise_insert AFTER INSERT ON catalog_franchises BEGIN
 INSERT OR IGNORE INTO catalog_search_franchise_pending(collection_id) SELECT NEW.collection_id WHERE ` + franchiseNotDone("NEW.collection_id") + `;
 DELETE FROM catalog_search_franchise_done WHERE collection_id=NEW.collection_id;
END;
CREATE TRIGGER IF NOT EXISTS catalog_stored_lexicon_franchise_delete AFTER DELETE ON catalog_franchises BEGIN
 DELETE FROM catalog_search_lexemes WHERE key=OLD.collection_id AND field=5 AND ` + franchiseNotDone("OLD.collection_id") + `;
 DELETE FROM catalog_search_postings WHERE key=OLD.collection_id AND substr(gram,1,2)='f:' AND ` + franchiseNotDone("OLD.collection_id") + `;
 DELETE FROM catalog_search_franchise_pending WHERE collection_id=OLD.collection_id;
 DELETE FROM catalog_search_franchise_done WHERE collection_id=OLD.collection_id;
END;
CREATE TRIGGER IF NOT EXISTS catalog_stored_lexicon_franchise_update AFTER UPDATE OF collection_id,name,member_count ON catalog_franchises
 WHEN OLD.collection_id IS NOT NEW.collection_id OR OLD.name IS NOT NEW.name OR (OLD.member_count>=2)<>(NEW.member_count>=2)
 BEGIN
 DELETE FROM catalog_search_lexemes WHERE key=OLD.collection_id AND field=5 AND ` + franchiseNotDone("NEW.collection_id") + `;
 DELETE FROM catalog_search_postings WHERE key=OLD.collection_id AND substr(gram,1,2)='f:' AND ` + franchiseNotDone("NEW.collection_id") + `;
 DELETE FROM catalog_search_franchise_pending WHERE collection_id=OLD.collection_id AND OLD.collection_id<>NEW.collection_id;
 INSERT OR IGNORE INTO catalog_search_franchise_pending(collection_id) SELECT NEW.collection_id WHERE ` + franchiseNotDone("NEW.collection_id") + `;
 DELETE FROM catalog_search_franchise_done WHERE collection_id=NEW.collection_id;
END;
CREATE TRIGGER IF NOT EXISTS catalog_search_franchise_member_insert AFTER INSERT ON catalog_titles
 WHEN NEW.type='movie' AND NEW.adult=0 AND NEW.collection_id>0 BEGIN
 INSERT INTO catalog_search_franchise_members(key,collection_id) VALUES(NEW.key,NEW.collection_id)
 ON CONFLICT(key) DO UPDATE SET collection_id=excluded.collection_id;
END;
CREATE TRIGGER IF NOT EXISTS catalog_search_franchise_member_update AFTER UPDATE OF key,type,adult,collection_id ON catalog_titles
 WHEN (OLD.collection_id>0 OR NEW.collection_id>0) AND
  (OLD.key IS NOT NEW.key OR OLD.type IS NOT NEW.type OR OLD.adult IS NOT NEW.adult OR OLD.collection_id IS NOT NEW.collection_id)
 BEGIN
 DELETE FROM catalog_search_franchise_members WHERE key=OLD.key;
 INSERT INTO catalog_search_franchise_members(key,collection_id) SELECT NEW.key,NEW.collection_id
 WHERE NEW.type='movie' AND NEW.adult=0 AND NEW.collection_id>0
 ON CONFLICT(key) DO UPDATE SET collection_id=excluded.collection_id;
END;
CREATE TRIGGER IF NOT EXISTS catalog_search_franchise_member_delete AFTER DELETE ON catalog_titles
 WHEN OLD.collection_id>0 BEGIN
 DELETE FROM catalog_search_franchise_members WHERE key=OLD.key;
END;
CREATE TRIGGER IF NOT EXISTS catalog_search_posting_title_impact
 AFTER UPDATE OF popularity,vote_count,year,released_ts,release_epoch,manual_type ON catalog_titles
 WHEN OLD.popularity IS NOT NEW.popularity OR OLD.vote_count IS NOT NEW.vote_count OR OLD.year<>NEW.year OR
      ` + searchPostingUndated("OLD") + "<>" + searchPostingUndated("NEW") + `
 BEGIN
 INSERT OR IGNORE INTO catalog_search_lexicon_pending(key) SELECT NEW.key WHERE ` + lexiconNotDone("NEW.key") + `;
 DELETE FROM catalog_search_lexicon_done WHERE key=NEW.key;
END;
CREATE TRIGGER IF NOT EXISTS catalog_search_alias_insert AFTER INSERT ON catalog_identity_alias BEGIN
 DELETE FROM catalog_search_postings WHERE key=NEW.old_key AND substr(gram,1,2)<>'f:' AND ` + lexiconNotDone("NEW.old_key") + `;
 DELETE FROM catalog_search_lexicon_done WHERE key=NEW.old_key;
END;
CREATE TRIGGER IF NOT EXISTS catalog_search_alias_delete AFTER DELETE ON catalog_identity_alias BEGIN
 INSERT OR IGNORE INTO catalog_search_lexicon_pending(key) SELECT OLD.old_key WHERE ` + lexiconNotDone("OLD.old_key") + `;
 DELETE FROM catalog_search_lexicon_done WHERE key=OLD.old_key;
END;
CREATE TRIGGER IF NOT EXISTS catalog_search_alias_update AFTER UPDATE OF old_key ON catalog_identity_alias
 WHEN OLD.old_key<>NEW.old_key BEGIN
 DELETE FROM catalog_search_postings WHERE key=NEW.old_key AND substr(gram,1,2)<>'f:' AND ` + lexiconNotDone("NEW.old_key") + `;
 INSERT OR IGNORE INTO catalog_search_lexicon_pending(key) SELECT OLD.old_key WHERE ` + lexiconNotDone("OLD.old_key") + `;
 DELETE FROM catalog_search_lexicon_done WHERE key IN (OLD.old_key,NEW.old_key);
END;
`
}

// sqliteLexiconLegacyTriggerDrops removes the version-1 persisted
// triggers whose bodies called app-registered functions, plus the
// postings insert trigger that carried the spelling maintenance.
const sqliteLexiconLegacyTriggerDrops = `
DROP TRIGGER IF EXISTS catalog_stored_lexicon_title_insert;
DROP TRIGGER IF EXISTS catalog_stored_lexicon_title_update;
DROP TRIGGER IF EXISTS catalog_stored_lexicon_title_delete;
DROP TRIGGER IF EXISTS catalog_stored_lexicon_alt_insert;
DROP TRIGGER IF EXISTS catalog_stored_lexicon_alt_delete;
DROP TRIGGER IF EXISTS catalog_stored_lexicon_alt_update;
DROP TRIGGER IF EXISTS catalog_stored_lexicon_franchise_insert;
DROP TRIGGER IF EXISTS catalog_stored_lexicon_franchise_delete;
DROP TRIGGER IF EXISTS catalog_stored_lexicon_franchise_update;
DROP TRIGGER IF EXISTS catalog_search_posting_title_impact;
DROP TRIGGER IF EXISTS catalog_search_alias_insert;
DROP TRIGGER IF EXISTS catalog_search_alias_delete;
DROP TRIGGER IF EXISTS catalog_search_alias_update;
DROP TRIGGER IF EXISTS catalog_search_postings_insert;
`

func postgresLexiconFunctions() string {
	letters := postgresLexemeAlphabet(unicode.L) + postgresLexemeAlphabet(unicode.Nd)
	marks := postgresLexemeAlphabet(unicode.Mn)
	return `
CREATE OR REPLACE FUNCTION ether_lexeme_words(name TEXT) RETURNS TEXT LANGUAGE SQL IMMUTABLE STRICT AS $$
 SELECT btrim(regexp_replace(
   ether_search_lower(translate(normalize(name,NFD), '` + marks + `-''’‘.‐‑','')) COLLATE "C",
   '[^` + letters + `]+',' ','g'))
$$;

`
}

const postgresLexemeCollation = ` COLLATE "C"`

func postgresLexiconTriggers() string {
	return `
CREATE OR REPLACE FUNCTION ether_sync_stored_title_lexemes() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='UPDATE' THEN
  IF (OLD.key,OLD.type COLLATE "C",OLD.adult,OLD.title COLLATE "C",OLD.original_title COLLATE "C",
      OLD.english_title COLLATE "C",OLD.collection_name COLLATE "C") IS NOT DISTINCT FROM
     (NEW.key,NEW.type COLLATE "C",NEW.adult,NEW.title COLLATE "C",NEW.original_title COLLATE "C",
      NEW.english_title COLLATE "C",NEW.collection_name COLLATE "C") THEN
   RETURN NULL;
  END IF;
 END IF;
 IF TG_OP<>'INSERT' THEN
  DELETE FROM catalog_search_lexemes WHERE key=OLD.key AND field<>5;
  IF TG_OP='DELETE' OR OLD.key<>NEW.key THEN
   DELETE FROM catalog_search_postings WHERE key=OLD.key AND substr(gram,1,2)<>'f:';
  END IF;
 END IF;
 IF TG_OP<>'DELETE' THEN
  ` + lexemeInsertSQL("t.key=NEW.key", "a.key=NEW.key", postgresLexemeCollation) + rebuildStoredPostings("=NEW.key", false, true) + `
 END IF;
 RETURN NULL;
END $$;
CREATE OR REPLACE TRIGGER catalog_stored_lexicon_title
 AFTER INSERT OR DELETE OR UPDATE OF key,type,adult,title,original_title,english_title,collection_name ON catalog_titles
 FOR EACH ROW EXECUTE FUNCTION ether_sync_stored_title_lexemes();

CREATE OR REPLACE FUNCTION ether_sync_stored_alternate_lexeme() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='UPDATE' THEN
  IF (OLD.key,OLD.title COLLATE "C") IS NOT DISTINCT FROM (NEW.key,NEW.title COLLATE "C") THEN
   RETURN NULL;
  END IF;
  PERFORM key FROM catalog_titles WHERE key IN (OLD.key,NEW.key) ORDER BY key FOR NO KEY UPDATE;
 ELSIF TG_OP='INSERT' THEN
  PERFORM key FROM catalog_titles WHERE key=NEW.key FOR NO KEY UPDATE;
 ELSE
  PERFORM key FROM catalog_titles WHERE key=OLD.key FOR NO KEY UPDATE;
 END IF;
 IF TG_OP<>'INSERT' THEN
  DELETE FROM catalog_search_lexemes WHERE key=OLD.key AND field=3 AND name=OLD.title COLLATE "C";
  IF TG_OP='DELETE' OR OLD.key<>NEW.key THEN
   ` + rebuildStoredPostings("=OLD.key", false, true) + `
  END IF;
 END IF;
 IF TG_OP<>'DELETE' THEN
  ` + insertLexemeRows(alternateLexemeRows(`a.key=NEW.key AND a.title=NEW.title COLLATE "C"`), postgresLexemeCollation) + rebuildStoredPostings("=NEW.key", false, true) + `
 END IF;
 RETURN NULL;
END $$;
CREATE OR REPLACE TRIGGER catalog_stored_lexicon_alternate AFTER INSERT OR DELETE OR UPDATE OF key,title ON catalog_alt_titles
 FOR EACH ROW EXECUTE FUNCTION ether_sync_stored_alternate_lexeme();

CREATE OR REPLACE FUNCTION ether_sync_stored_franchise_lexeme() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='UPDATE' THEN
  IF (OLD.collection_id,OLD.name COLLATE "C",OLD.member_count>=2) IS NOT DISTINCT FROM
     (NEW.collection_id,NEW.name COLLATE "C",NEW.member_count>=2) THEN RETURN NULL; END IF;
 END IF;
 IF TG_OP<>'INSERT' THEN
  DELETE FROM catalog_search_lexemes WHERE key=OLD.collection_id AND field=5;
  IF TG_OP='DELETE' OR OLD.collection_id<>NEW.collection_id THEN
   DELETE FROM catalog_search_postings WHERE key=OLD.collection_id AND substr(gram,1,2)='f:';
  END IF;
 END IF;
 IF TG_OP<>'DELETE' THEN
  ` + insertLexemeRows(franchiseLexemeRows("f.collection_id=NEW.collection_id"), postgresLexemeCollation) + rebuildStoredPostings("=NEW.collection_id", true, true) + `
 END IF;
 RETURN NULL;
END $$;
CREATE OR REPLACE TRIGGER catalog_stored_lexicon_franchise AFTER INSERT OR DELETE OR UPDATE OF collection_id,name,member_count ON catalog_franchises
 FOR EACH ROW EXECUTE FUNCTION ether_sync_stored_franchise_lexeme();

CREATE OR REPLACE FUNCTION ether_refresh_search_impact() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 UPDATE catalog_search_postings SET band=` + searchImpactBand("NEW") + `,
 year=NEW.year,undated=` + searchPostingUndated("NEW") + ` WHERE key=NEW.key AND substr(gram,1,2)<>'f:';
 RETURN NULL;
END $$;
CREATE OR REPLACE TRIGGER catalog_search_posting_title_impact AFTER UPDATE OF popularity,vote_count,year,released_ts,release_epoch,manual_type ON catalog_titles
 FOR EACH ROW WHEN (` + postingSortFactsChanged() + `)
 EXECUTE FUNCTION ether_refresh_search_impact();

CREATE OR REPLACE FUNCTION ether_sync_search_franchise_member() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='UPDATE' THEN
  IF (OLD.key,OLD.type COLLATE "C",OLD.adult,OLD.collection_id) IS NOT DISTINCT FROM
     (NEW.key,NEW.type COLLATE "C",NEW.adult,NEW.collection_id) THEN RETURN NULL; END IF;
 END IF;
 IF TG_OP<>'INSERT' THEN
  IF OLD.collection_id>0 THEN DELETE FROM catalog_search_franchise_members WHERE key=OLD.key; END IF;
 END IF;
 IF TG_OP<>'DELETE' THEN
  IF NEW.type COLLATE "C"='movie' AND NEW.adult=0 AND NEW.collection_id>0 THEN
   INSERT INTO catalog_search_franchise_members(key,collection_id) VALUES(NEW.key,NEW.collection_id)
   ON CONFLICT(key) DO UPDATE SET collection_id=excluded.collection_id;
  END IF;
 END IF;
 RETURN NULL;
END $$;
CREATE OR REPLACE TRIGGER catalog_search_franchise_member AFTER INSERT OR DELETE OR UPDATE OF key,type,adult,collection_id ON catalog_titles
 FOR EACH ROW EXECUTE FUNCTION ether_sync_search_franchise_member();

CREATE OR REPLACE FUNCTION ether_sync_search_alias() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='UPDATE' AND OLD.old_key=NEW.old_key THEN RETURN NULL; END IF;
 IF TG_OP<>'DELETE' THEN
  DELETE FROM catalog_search_postings WHERE key=NEW.old_key AND substr(gram,1,2)<>'f:';
 END IF;
 IF TG_OP<>'INSERT' THEN
  ` + rebuildStoredPostings("=OLD.old_key", false, true) + `
 END IF;
 RETURN NULL;
END $$;
CREATE OR REPLACE TRIGGER catalog_search_alias AFTER INSERT OR DELETE OR UPDATE OF old_key ON catalog_identity_alias
 FOR EACH ROW EXECUTE FUNCTION ether_sync_search_alias();
`
}
