-- What beta 11 of 0.4.2 has for its search, from a database it made.
CREATE TABLE IF NOT EXISTS catalog_search_franchise_members (
 key BIGINT PRIMARY KEY,
 collection_id BIGINT NOT NULL
);
CREATE TABLE IF NOT EXISTS catalog_search_frequency (
 gram TEXT PRIMARY KEY,
 documents BIGINT NOT NULL,
 movies BIGINT NOT NULL DEFAULT 0,
 shows BIGINT NOT NULL DEFAULT 0,
 seasons BIGINT NOT NULL DEFAULT 0,
 episodes BIGINT NOT NULL DEFAULT 0,
 undated_movies BIGINT NOT NULL DEFAULT 0,
 undated_shows BIGINT NOT NULL DEFAULT 0
) WITHOUT ROWID;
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
CREATE TABLE IF NOT EXISTS catalog_search_pending (
	kind TEXT NOT NULL,
	key INTEGER NOT NULL,
	PRIMARY KEY(kind,key)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS catalog_search_postings (
 gram TEXT NOT NULL,
 tier INTEGER NOT NULL,
 impact INTEGER NOT NULL,
 key BIGINT NOT NULL,
 kind TEXT NOT NULL,
 year INTEGER NOT NULL,
 undated INTEGER NOT NULL,
 band INTEGER NOT NULL,
 PRIMARY KEY(gram,tier,impact DESC,key)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS catalog_search_spellings (
 signature TEXT NOT NULL,
 word TEXT NOT NULL,
 PRIMARY KEY(signature,word)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS catalog_lexeme_key_words ON catalog_search_lexemes(key,field,words);
CREATE INDEX IF NOT EXISTS catalog_search_franchise_members_lookup ON catalog_search_franchise_members(collection_id,key);
CREATE UNIQUE INDEX IF NOT EXISTS catalog_search_postings_entry ON catalog_search_postings(key,gram);
CREATE TRIGGER IF NOT EXISTS catalog_search_alias_delete AFTER DELETE ON catalog_identity_alias BEGIN
 INSERT INTO catalog_search_pending(kind,key) SELECT 'title',OLD.old_key WHERE 1 ON CONFLICT(kind,key) DO UPDATE SET key=excluded.key;

END;
CREATE TRIGGER IF NOT EXISTS catalog_search_alias_insert AFTER INSERT ON catalog_identity_alias BEGIN
 DELETE FROM catalog_search_postings WHERE key=NEW.old_key AND substr(gram,1,2)<>'f:';
END;
CREATE TRIGGER IF NOT EXISTS catalog_search_alias_update AFTER UPDATE OF old_key ON catalog_identity_alias
 WHEN OLD.old_key<>NEW.old_key BEGIN
 DELETE FROM catalog_search_postings WHERE key=NEW.old_key AND substr(gram,1,2)<>'f:';
 INSERT INTO catalog_search_pending(kind,key) SELECT 'title',OLD.old_key WHERE 1 ON CONFLICT(kind,key) DO UPDATE SET key=excluded.key;

END;
CREATE TRIGGER IF NOT EXISTS catalog_search_franchise_member_delete AFTER DELETE ON catalog_titles
 WHEN OLD.collection_id>0 BEGIN
 DELETE FROM catalog_search_franchise_members WHERE key=OLD.key;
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
CREATE TRIGGER IF NOT EXISTS catalog_search_posting_title_impact
 AFTER UPDATE OF popularity,vote_count,year,released_ts,release_epoch,manual_type ON catalog_titles
 WHEN OLD.popularity IS NOT NEW.popularity OR OLD.vote_count IS NOT NEW.vote_count OR OLD.year<>NEW.year OR
      CASE WHEN OLD.released_ts=0 AND OLD.release_epoch<>1 AND OLD.manual_type='' THEN 1 ELSE 0 END<>CASE WHEN NEW.released_ts=0 AND NEW.release_epoch<>1 AND NEW.manual_type='' THEN 1 ELSE 0 END
 BEGIN
 INSERT INTO catalog_search_pending(kind,key) SELECT 'impact',NEW.key WHERE 1 ON CONFLICT(kind,key) DO UPDATE SET key=excluded.key;

END;
CREATE TRIGGER IF NOT EXISTS catalog_search_postings_change_kind AFTER UPDATE OF kind,undated ON catalog_search_postings
 WHEN OLD.kind<>NEW.kind OR OLD.undated<>NEW.undated BEGIN
 UPDATE catalog_search_frequency SET
  movies=movies+CASE WHEN NEW.kind='movie' THEN 1 ELSE 0 END-CASE WHEN OLD.kind='movie' THEN 1 ELSE 0 END,
  shows=shows+CASE WHEN NEW.kind='show' THEN 1 ELSE 0 END-CASE WHEN OLD.kind='show' THEN 1 ELSE 0 END,
  seasons=seasons+CASE WHEN NEW.kind='season' THEN 1 ELSE 0 END-CASE WHEN OLD.kind='season' THEN 1 ELSE 0 END,
  episodes=episodes+CASE WHEN NEW.kind='episode' THEN 1 ELSE 0 END-CASE WHEN OLD.kind='episode' THEN 1 ELSE 0 END,
  undated_movies=undated_movies+CASE WHEN NEW.kind='movie' THEN NEW.undated ELSE 0 END-CASE WHEN OLD.kind='movie' THEN OLD.undated ELSE 0 END,
  undated_shows=undated_shows+CASE WHEN NEW.kind='show' THEN NEW.undated ELSE 0 END-CASE WHEN OLD.kind='show' THEN OLD.undated ELSE 0 END
 WHERE gram=NEW.gram;
END;
CREATE TRIGGER IF NOT EXISTS catalog_search_postings_delete AFTER DELETE ON catalog_search_postings BEGIN
 UPDATE catalog_search_frequency SET documents=documents-1,
  movies=movies-CASE WHEN OLD.kind='movie' THEN 1 ELSE 0 END,
  shows=shows-CASE WHEN OLD.kind='show' THEN 1 ELSE 0 END,
  seasons=seasons-CASE WHEN OLD.kind='season' THEN 1 ELSE 0 END,
  episodes=episodes-CASE WHEN OLD.kind='episode' THEN 1 ELSE 0 END,
  undated_movies=undated_movies-CASE WHEN OLD.kind='movie' THEN OLD.undated ELSE 0 END,
  undated_shows=undated_shows-CASE WHEN OLD.kind='show' THEN OLD.undated ELSE 0 END
 WHERE gram=OLD.gram;
 DELETE FROM catalog_search_frequency WHERE gram=OLD.gram AND documents=0;
END;
CREATE TRIGGER IF NOT EXISTS catalog_search_postings_insert AFTER INSERT ON catalog_search_postings BEGIN
 INSERT INTO catalog_search_frequency(gram,documents,movies,shows,seasons,episodes,undated_movies,undated_shows)
 VALUES(NEW.gram,1,CASE WHEN NEW.kind='movie' THEN 1 ELSE 0 END,CASE WHEN NEW.kind='show' THEN 1 ELSE 0 END,
  CASE WHEN NEW.kind='season' THEN 1 ELSE 0 END,CASE WHEN NEW.kind='episode' THEN 1 ELSE 0 END,
  CASE WHEN NEW.kind='movie' THEN NEW.undated ELSE 0 END,CASE WHEN NEW.kind='show' THEN NEW.undated ELSE 0 END)
 ON CONFLICT(gram) DO UPDATE SET documents=catalog_search_frequency.documents+1,
  movies=catalog_search_frequency.movies+excluded.movies,shows=catalog_search_frequency.shows+excluded.shows,
  seasons=catalog_search_frequency.seasons+excluded.seasons,episodes=catalog_search_frequency.episodes+excluded.episodes,
  undated_movies=catalog_search_frequency.undated_movies+excluded.undated_movies,
  undated_shows=catalog_search_frequency.undated_shows+excluded.undated_shows;
END;
CREATE TRIGGER IF NOT EXISTS catalog_stored_lexicon_alt_delete AFTER DELETE ON catalog_alt_titles BEGIN
 DELETE FROM catalog_search_lexemes WHERE key=OLD.key AND field=3 AND name=OLD.title;
 INSERT INTO catalog_search_pending(kind,key) SELECT 'title',OLD.key WHERE 1 ON CONFLICT(kind,key) DO UPDATE SET key=excluded.key;

END;
CREATE TRIGGER IF NOT EXISTS catalog_stored_lexicon_alt_insert AFTER INSERT ON catalog_alt_titles BEGIN
 INSERT INTO catalog_search_pending(kind,key) SELECT 'title',NEW.key WHERE 1 ON CONFLICT(kind,key) DO UPDATE SET key=excluded.key;

END;
CREATE TRIGGER IF NOT EXISTS catalog_stored_lexicon_alt_update AFTER UPDATE OF key,title ON catalog_alt_titles
 WHEN OLD.key IS NOT NEW.key OR OLD.title IS NOT NEW.title BEGIN
 DELETE FROM catalog_search_lexemes WHERE key=OLD.key AND field=3 AND name=OLD.title;
 INSERT INTO catalog_search_pending(kind,key) SELECT 'title',OLD.key WHERE OLD.key<>NEW.key ON CONFLICT(kind,key) DO UPDATE SET key=excluded.key;
INSERT INTO catalog_search_pending(kind,key) SELECT 'title',NEW.key WHERE 1 ON CONFLICT(kind,key) DO UPDATE SET key=excluded.key;

END;
CREATE TRIGGER IF NOT EXISTS catalog_stored_lexicon_franchise_delete AFTER DELETE ON catalog_franchises BEGIN
 DELETE FROM catalog_search_lexemes WHERE key=OLD.collection_id AND field=5;
 DELETE FROM catalog_search_postings WHERE key=OLD.collection_id AND substr(gram,1,2)='f:';
 DELETE FROM catalog_search_pending WHERE key=OLD.collection_id AND kind='franchise';
END;
CREATE TRIGGER IF NOT EXISTS catalog_stored_lexicon_franchise_insert AFTER INSERT ON catalog_franchises BEGIN
 INSERT INTO catalog_search_pending(kind,key) SELECT 'franchise',NEW.collection_id WHERE NEW.member_count>=2 ON CONFLICT(kind,key) DO UPDATE SET key=excluded.key;

END;
CREATE TRIGGER IF NOT EXISTS catalog_stored_lexicon_franchise_update AFTER UPDATE OF collection_id,name,member_count ON catalog_franchises
 WHEN OLD.collection_id IS NOT NEW.collection_id OR OLD.name IS NOT NEW.name OR (OLD.member_count>=2)<>(NEW.member_count>=2)
 BEGIN
 DELETE FROM catalog_search_lexemes WHERE key=OLD.collection_id AND field=5;
 INSERT INTO catalog_search_pending(kind,key) SELECT 'franchise',OLD.collection_id WHERE OLD.collection_id<>NEW.collection_id ON CONFLICT(kind,key) DO UPDATE SET key=excluded.key;
INSERT INTO catalog_search_pending(kind,key) SELECT 'franchise',NEW.collection_id WHERE 1 ON CONFLICT(kind,key) DO UPDATE SET key=excluded.key;

END;
CREATE TRIGGER IF NOT EXISTS catalog_stored_lexicon_title_delete AFTER DELETE ON catalog_titles BEGIN
 DELETE FROM catalog_search_lexemes WHERE key=OLD.key AND field<>5;
 DELETE FROM catalog_search_postings WHERE key=OLD.key AND substr(gram,1,2)<>'f:';
 DELETE FROM catalog_search_pending WHERE key=OLD.key AND kind IN ('title','impact');
END;
CREATE TRIGGER IF NOT EXISTS catalog_stored_lexicon_title_insert AFTER INSERT ON catalog_titles BEGIN
 INSERT INTO catalog_search_pending(kind,key) SELECT 'title',NEW.key WHERE 1 ON CONFLICT(kind,key) DO UPDATE SET key=excluded.key;

END;
CREATE TRIGGER IF NOT EXISTS catalog_stored_lexicon_title_update
 AFTER UPDATE OF key,type,adult,title,original_title,english_title,collection_name ON catalog_titles
 WHEN OLD.key IS NOT NEW.key OR OLD.type IS NOT NEW.type OR OLD.adult IS NOT NEW.adult OR
      OLD.title IS NOT NEW.title OR OLD.original_title IS NOT NEW.original_title OR
      OLD.english_title IS NOT NEW.english_title OR OLD.collection_name IS NOT NEW.collection_name
 BEGIN
 DELETE FROM catalog_search_lexemes WHERE key=OLD.key AND field<>5;
 INSERT INTO catalog_search_pending(kind,key) SELECT 'title',OLD.key WHERE OLD.key<>NEW.key ON CONFLICT(kind,key) DO UPDATE SET key=excluded.key;
INSERT INTO catalog_search_pending(kind,key) SELECT 'title',NEW.key WHERE 1 ON CONFLICT(kind,key) DO UPDATE SET key=excluded.key;

END;
