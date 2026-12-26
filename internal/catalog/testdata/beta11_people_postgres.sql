-- What 0.4.2-beta.11 runs, word for word.
CREATE TABLE IF NOT EXISTS catalog_person_title_rank (
	person_tmdb BIGINT NOT NULL,
	key BIGINT NOT NULL,
	type TEXT NOT NULL,
	popularity DOUBLE PRECISION NOT NULL,
	PRIMARY KEY (key, person_tmdb)
);

CREATE INDEX IF NOT EXISTS catalog_person_title_rank_order ON catalog_person_title_rank(person_tmdb,type,popularity DESC,key);
CREATE TABLE IF NOT EXISTS catalog_person_title_rank_progress (
	id BIGINT PRIMARY KEY CHECK (id=1),
	last_key BIGINT NOT NULL DEFAULT 0,
	ready BOOLEAN NOT NULL DEFAULT FALSE
);
INSERT INTO catalog_person_title_rank_progress (id) VALUES (1) ON CONFLICT (id) DO NOTHING;

CREATE OR REPLACE FUNCTION catalog_project_person_credit(title_key BIGINT, person_id BIGINT) RETURNS VOID
LANGUAGE plpgsql AS $$
DECLARE
	title_type TEXT;
	title_popularity DOUBLE PRECISION;
	title_adult BOOLEAN;
BEGIN
	IF person_id <= 0 THEN RETURN; END IF;
	-- Serialize credit changes with each other and with the title's projection.
	SELECT type,popularity,adult<>0 INTO title_type,title_popularity,title_adult
	FROM catalog_titles WHERE key=title_key FOR NO KEY UPDATE;
	IF FOUND AND NOT title_adult AND EXISTS (
		SELECT 1 FROM catalog_credits WHERE key=title_key AND person_tmdb=person_id
	) THEN
		INSERT INTO catalog_person_title_rank VALUES (person_id,title_key,title_type,title_popularity)
		ON CONFLICT (key,person_tmdb) DO UPDATE SET type=excluded.type,popularity=excluded.popularity;
	ELSE
		DELETE FROM catalog_person_title_rank WHERE key=title_key AND person_tmdb=person_id;
	END IF;
END;
$$;

CREATE OR REPLACE FUNCTION catalog_person_title_rank_credit() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	IF TG_OP = 'UPDATE' THEN
		IF (OLD.key,OLD.person_tmdb) = (NEW.key,NEW.person_tmdb) THEN RETURN NULL; END IF;
	END IF;
	IF TG_OP <> 'INSERT' THEN PERFORM catalog_project_person_credit(OLD.key,OLD.person_tmdb); END IF;
	IF TG_OP <> 'DELETE' THEN PERFORM catalog_project_person_credit(NEW.key,NEW.person_tmdb); END IF;
	RETURN NULL;
END;
$$;

CREATE OR REPLACE FUNCTION catalog_person_title_rank_title() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	IF TG_OP = 'UPDATE' THEN
		IF (OLD.key,OLD.type,OLD.popularity,OLD.adult) = (NEW.key,NEW.type,NEW.popularity,NEW.adult) THEN
			RETURN NULL;
		END IF;
	END IF;
	IF TG_OP <> 'INSERT' THEN DELETE FROM catalog_person_title_rank WHERE key=OLD.key; END IF;
	IF TG_OP <> 'DELETE' THEN
		IF NEW.adult=0 THEN
			INSERT INTO catalog_person_title_rank (person_tmdb,key,type,popularity)
			SELECT DISTINCT person_tmdb,NEW.key,NEW.type,NEW.popularity
			FROM catalog_credits WHERE key=NEW.key AND person_tmdb>0
			ON CONFLICT (key,person_tmdb) DO UPDATE SET type=excluded.type,popularity=excluded.popularity;
		END IF;
	END IF;
	RETURN NULL;
END;
$$;
CREATE OR REPLACE TRIGGER catalog_person_title_rank_title
AFTER INSERT OR DELETE OR UPDATE OF key,type,popularity,adult ON catalog_titles
FOR EACH ROW EXECUTE FUNCTION catalog_person_title_rank_title();
CREATE OR REPLACE TRIGGER catalog_person_title_rank_credit
AFTER INSERT OR DELETE OR UPDATE OF key,person_tmdb ON catalog_credits
FOR EACH ROW EXECUTE FUNCTION catalog_person_title_rank_credit();
CREATE VIEW catalog_search_titles AS
	SELECT t.*, t.key AS canonical_key FROM catalog_titles t;
CREATE VIEW catalog_search_credits AS
	SELECT r.person_tmdb,r.type,r.popularity,r.key AS canonical_key FROM catalog_person_title_rank r;
