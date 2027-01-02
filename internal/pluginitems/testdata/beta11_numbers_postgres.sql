-- What 0.4.2-beta.11 runs, word for word.
CREATE TABLE plugin_shelf_number_prefix_count (
		library_id BIGINT NOT NULL, level TEXT NOT NULL, kind TEXT NOT NULL, field TEXT NOT NULL,
		prefix TEXT NOT NULL, cnt BIGINT NOT NULL,
		PRIMARY KEY (library_id,level,kind,field,prefix)
	);CREATE OR REPLACE FUNCTION plugin_facet_number_count_shelf_prefix_add() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN INSERT INTO plugin_shelf_number_prefix_count(library_id,level,kind,field,prefix,cnt) SELECT NEW.library_id,NEW.level,NEW.kind,NEW.field,CAST(sh.n AS TEXT)||':'||CAST(NEW.bucket >> sh.n AS TEXT),NEW.cnt FROM (WITH RECURSIVE shifts(n) AS (SELECT 0 UNION ALL SELECT n+4 FROM shifts WHERE n<60) SELECT n FROM shifts) sh WHERE TRUE ORDER BY sh.n ON CONFLICT(library_id,level,kind,field,prefix) DO UPDATE SET cnt=plugin_shelf_number_prefix_count.cnt+excluded.cnt; RETURN NULL; END; $$;
DROP TRIGGER IF EXISTS plugin_facet_number_count_shelf_prefix_add ON plugin_facet_number_count;
CREATE TRIGGER plugin_facet_number_count_shelf_prefix_add AFTER INSERT ON plugin_facet_number_count FOR EACH ROW WHEN (NEW.cnt<>0 AND NEW.kind IN ('int','float','year','rating')) EXECUTE FUNCTION plugin_facet_number_count_shelf_prefix_add();CREATE OR REPLACE FUNCTION plugin_facet_number_count_shelf_prefix_change() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN INSERT INTO plugin_shelf_number_prefix_count(library_id,level,kind,field,prefix,cnt) SELECT NEW.library_id,NEW.level,NEW.kind,NEW.field,CAST(sh.n AS TEXT)||':'||CAST(NEW.bucket >> sh.n AS TEXT),NEW.cnt-OLD.cnt FROM (WITH RECURSIVE shifts(n) AS (SELECT 0 UNION ALL SELECT n+4 FROM shifts WHERE n<60) SELECT n FROM shifts) sh WHERE TRUE ORDER BY sh.n ON CONFLICT(library_id,level,kind,field,prefix) DO UPDATE SET cnt=plugin_shelf_number_prefix_count.cnt+excluded.cnt;DELETE FROM plugin_shelf_number_prefix_count WHERE library_id=NEW.library_id AND level=NEW.level AND kind=NEW.kind AND field=NEW.field AND cnt=0 AND prefix IN (SELECT CAST(sh.n AS TEXT)||':'||CAST(NEW.bucket >> sh.n AS TEXT) FROM (WITH RECURSIVE shifts(n) AS (SELECT 0 UNION ALL SELECT n+4 FROM shifts WHERE n<60) SELECT n FROM shifts) sh); RETURN NULL; END; $$;
DROP TRIGGER IF EXISTS plugin_facet_number_count_shelf_prefix_change ON plugin_facet_number_count;
CREATE TRIGGER plugin_facet_number_count_shelf_prefix_change AFTER UPDATE OF cnt ON plugin_facet_number_count FOR EACH ROW WHEN (NEW.cnt<>OLD.cnt AND NEW.kind IN ('int','float','year','rating')) EXECUTE FUNCTION plugin_facet_number_count_shelf_prefix_change();CREATE OR REPLACE FUNCTION plugin_facet_number_count_shelf_prefix_remove() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN INSERT INTO plugin_shelf_number_prefix_count(library_id,level,kind,field,prefix,cnt) SELECT OLD.library_id,OLD.level,OLD.kind,OLD.field,CAST(sh.n AS TEXT)||':'||CAST(OLD.bucket >> sh.n AS TEXT),-OLD.cnt FROM (WITH RECURSIVE shifts(n) AS (SELECT 0 UNION ALL SELECT n+4 FROM shifts WHERE n<60) SELECT n FROM shifts) sh WHERE TRUE ORDER BY sh.n ON CONFLICT(library_id,level,kind,field,prefix) DO UPDATE SET cnt=plugin_shelf_number_prefix_count.cnt+excluded.cnt;DELETE FROM plugin_shelf_number_prefix_count WHERE library_id=OLD.library_id AND level=OLD.level AND kind=OLD.kind AND field=OLD.field AND cnt=0 AND prefix IN (SELECT CAST(sh.n AS TEXT)||':'||CAST(OLD.bucket >> sh.n AS TEXT) FROM (WITH RECURSIVE shifts(n) AS (SELECT 0 UNION ALL SELECT n+4 FROM shifts WHERE n<60) SELECT n FROM shifts) sh); RETURN NULL; END; $$;
DROP TRIGGER IF EXISTS plugin_facet_number_count_shelf_prefix_remove ON plugin_facet_number_count;
CREATE TRIGGER plugin_facet_number_count_shelf_prefix_remove AFTER DELETE ON plugin_facet_number_count FOR EACH ROW WHEN (OLD.cnt<>0 AND OLD.kind IN ('int','float','year','rating')) EXECUTE FUNCTION plugin_facet_number_count_shelf_prefix_remove();
DROP TRIGGER IF EXISTS plugin_facet_number_count_shelf_prefix_add ON plugin_facet_number_count;
DROP TRIGGER IF EXISTS plugin_facet_number_count_shelf_prefix_change ON plugin_facet_number_count;
DROP TRIGGER IF EXISTS plugin_facet_number_count_shelf_prefix_remove ON plugin_facet_number_count;
DO $$
BEGIN
	IF EXISTS (SELECT 1 FROM schema_migrations WHERE component='plugin_shelf_projection_backfill' AND version=3) THEN
		ALTER TABLE plugin_facet_number_count ADD COLUMN shelf_prefix_counted BOOLEAN NOT NULL DEFAULT TRUE;
	ELSE
		ALTER TABLE plugin_facet_number_count ADD COLUMN shelf_prefix_counted BOOLEAN NOT NULL DEFAULT FALSE;
		ALTER TABLE plugin_facet_number_count ALTER COLUMN shelf_prefix_counted SET DEFAULT TRUE;
		TRUNCATE plugin_shelf_number_prefix_count;
	END IF;
END $$;
CREATE OR REPLACE FUNCTION plugin_facet_number_count_shelf_prefix_sync() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE weight BIGINT;
BEGIN
	IF TG_OP='DELETE' THEN
		IF OLD.shelf_prefix_counted AND OLD.cnt<>0 AND OLD.kind IN ('int','float','year','rating') THEN
			INSERT INTO plugin_shelf_number_prefix_count(library_id,level,kind,field,prefix,cnt) SELECT OLD.library_id,OLD.level,OLD.kind,OLD.field,CAST(sh.n AS TEXT)||':'||CAST(OLD.bucket >> sh.n AS TEXT),-OLD.cnt FROM (WITH RECURSIVE shifts(n) AS (SELECT 0 UNION ALL SELECT n+4 FROM shifts WHERE n<60) SELECT n FROM shifts) sh WHERE TRUE ORDER BY sh.n ON CONFLICT(library_id,level,kind,field,prefix) DO UPDATE SET cnt=plugin_shelf_number_prefix_count.cnt+excluded.cnt;DELETE FROM plugin_shelf_number_prefix_count WHERE library_id=OLD.library_id AND level=OLD.level AND kind=OLD.kind AND field=OLD.field AND cnt=0 AND prefix IN (SELECT CAST(sh.n AS TEXT)||':'||CAST(OLD.bucket >> sh.n AS TEXT) FROM (WITH RECURSIVE shifts(n) AS (SELECT 0 UNION ALL SELECT n+4 FROM shifts WHERE n<60) SELECT n FROM shifts) sh);
		END IF;
		RETURN NULL;
	END IF;
	IF NEW.kind NOT IN ('int','float','year','rating') THEN
		RETURN NULL;
	END IF;
	weight := NEW.cnt;
	IF TG_OP='UPDATE' AND OLD.shelf_prefix_counted THEN
		weight := weight-OLD.cnt;
	END IF;
	IF weight<>0 THEN
		INSERT INTO plugin_shelf_number_prefix_count(library_id,level,kind,field,prefix,cnt) SELECT NEW.library_id,NEW.level,NEW.kind,NEW.field,CAST(sh.n AS TEXT)||':'||CAST(NEW.bucket >> sh.n AS TEXT),weight FROM (WITH RECURSIVE shifts(n) AS (SELECT 0 UNION ALL SELECT n+4 FROM shifts WHERE n<60) SELECT n FROM shifts) sh WHERE TRUE ORDER BY sh.n ON CONFLICT(library_id,level,kind,field,prefix) DO UPDATE SET cnt=plugin_shelf_number_prefix_count.cnt+excluded.cnt;DELETE FROM plugin_shelf_number_prefix_count WHERE library_id=NEW.library_id AND level=NEW.level AND kind=NEW.kind AND field=NEW.field AND cnt=0 AND prefix IN (SELECT CAST(sh.n AS TEXT)||':'||CAST(NEW.bucket >> sh.n AS TEXT) FROM (WITH RECURSIVE shifts(n) AS (SELECT 0 UNION ALL SELECT n+4 FROM shifts WHERE n<60) SELECT n FROM shifts) sh);
	END IF;
	RETURN NULL;
END $$;
CREATE OR REPLACE FUNCTION plugin_facet_number_count_shelf_prefix_mark() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	NEW.shelf_prefix_counted := TRUE;
	RETURN NEW;
END $$;
DROP TRIGGER IF EXISTS plugin_facet_number_count_shelf_prefix_mark ON plugin_facet_number_count;
CREATE TRIGGER plugin_facet_number_count_shelf_prefix_mark
	BEFORE UPDATE OF cnt,shelf_prefix_counted ON plugin_facet_number_count
	FOR EACH ROW WHEN (NOT OLD.shelf_prefix_counted AND NEW.kind IN ('int','float','year','rating'))
	EXECUTE FUNCTION plugin_facet_number_count_shelf_prefix_mark();
DROP TRIGGER IF EXISTS plugin_facet_number_count_shelf_prefix_sync ON plugin_facet_number_count;
CREATE TRIGGER plugin_facet_number_count_shelf_prefix_sync
	AFTER INSERT OR UPDATE OF cnt,shelf_prefix_counted OR DELETE ON plugin_facet_number_count
	FOR EACH ROW EXECUTE FUNCTION plugin_facet_number_count_shelf_prefix_sync();