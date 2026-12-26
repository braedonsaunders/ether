-- What 0.4.2-beta.11 runs, word for word.
CREATE TABLE catalog_person_title_rank (
	person_tmdb INTEGER NOT NULL,
	key INTEGER NOT NULL,
	type TEXT NOT NULL,
	popularity REAL NOT NULL,
	PRIMARY KEY (key, person_tmdb)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS schema_migration_progress (
	component TEXT NOT NULL, version BIGINT NOT NULL, cursor TEXT NOT NULL,
	PRIMARY KEY(component,version)
);
INSERT INTO schema_migration_progress(component,version,cursor) VALUES('catalog_person_title_rank_backfill',1,'pending')
 ON CONFLICT(component,version) DO NOTHING;
CREATE INDEX catalog_person_title_rank_top ON catalog_person_title_rank(person_tmdb,popularity DESC,key,type);

CREATE TRIGGER catalog_person_title_rank_credit_insert AFTER INSERT ON catalog_credits
WHEN new.person_tmdb>0 BEGIN
	INSERT INTO catalog_person_title_rank (person_tmdb,key,type,popularity)
		SELECT new.person_tmdb,key,type,popularity FROM catalog_titles WHERE key=new.key AND adult=0
		ON CONFLICT(key,person_tmdb) DO NOTHING;
END;
CREATE TRIGGER catalog_person_title_rank_credit_delete AFTER DELETE ON catalog_credits
WHEN old.person_tmdb>0 BEGIN
	DELETE FROM catalog_person_title_rank WHERE key=old.key AND person_tmdb=old.person_tmdb
		AND NOT EXISTS (SELECT 1 FROM catalog_credits WHERE key=old.key AND person_tmdb=old.person_tmdb);
END;
CREATE TRIGGER catalog_person_title_rank_credit_update AFTER UPDATE OF key,person_tmdb ON catalog_credits
WHEN old.key<>new.key OR old.person_tmdb<>new.person_tmdb BEGIN
	DELETE FROM catalog_person_title_rank WHERE key=old.key AND person_tmdb=old.person_tmdb
		AND NOT EXISTS (SELECT 1 FROM catalog_credits WHERE key=old.key AND person_tmdb=old.person_tmdb);
	INSERT INTO catalog_person_title_rank (person_tmdb,key,type,popularity)
		SELECT new.person_tmdb,key,type,popularity FROM catalog_titles WHERE key=new.key AND adult=0 AND new.person_tmdb>0
		ON CONFLICT(key,person_tmdb) DO NOTHING;
END;
CREATE TRIGGER catalog_person_title_rank_title_insert AFTER INSERT ON catalog_titles
WHEN new.adult=0 BEGIN
	INSERT INTO catalog_person_title_rank (person_tmdb,key,type,popularity)
		SELECT person_tmdb,new.key,new.type,new.popularity FROM catalog_credits WHERE key=new.key AND person_tmdb>0
		ON CONFLICT(key,person_tmdb) DO UPDATE SET type=excluded.type,popularity=excluded.popularity;
END;
CREATE TRIGGER catalog_person_title_rank_title_delete AFTER DELETE ON catalog_titles BEGIN
	DELETE FROM catalog_person_title_rank WHERE key=old.key;
END;
CREATE TRIGGER catalog_person_title_rank_title_update AFTER UPDATE OF key,type,popularity,adult ON catalog_titles
WHEN old.key<>new.key OR old.type<>new.type OR old.popularity<>new.popularity OR old.adult<>new.adult BEGIN
	DELETE FROM catalog_person_title_rank WHERE key=old.key;
	INSERT INTO catalog_person_title_rank (person_tmdb,key,type,popularity)
		SELECT person_tmdb,new.key,new.type,new.popularity FROM catalog_credits WHERE key=new.key AND person_tmdb>0 AND new.adult=0
		ON CONFLICT(key,person_tmdb) DO NOTHING;
END;

CREATE INDEX catalog_person_title_rank_order ON catalog_person_title_rank(person_tmdb,type,popularity DESC,key);
DROP INDEX catalog_person_title_rank_top;
CREATE VIEW catalog_search_titles AS
	SELECT t.*, t.key AS canonical_key FROM catalog_titles t;
CREATE VIEW catalog_search_credits AS
	SELECT r.person_tmdb,r.type,r.popularity,r.key AS canonical_key FROM catalog_person_title_rank r;
