package catalog

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/store"
)

const browsableCountTable = "catalog_browsable_counts"

func browsableCountMember(alias string) string {
	return alias + "type IN ('movie','show') AND " + alias + "browsable=1 AND " + alias + "adult=0"
}

var browsableCountBackfill = `INSERT INTO catalog_browsable_counts(type,shard,n)
 SELECT t.type, (t.key & 63), COUNT(*) FROM catalog_titles t
 WHERE ` + browsableCountMember("t.") + ` GROUP BY t.type, (t.key & 63);`

func init() {
	const component = "catalog_browsable_counts"
	store.RegisterAfter(component, "catalog")
	schema := `CREATE TABLE catalog_browsable_counts (
 type TEXT NOT NULL, shard INTEGER NOT NULL, n BIGINT NOT NULL,
 PRIMARY KEY (type,shard)
);` + browsableCountBackfill
	// Shards spread concurrent PostgreSQL writers across multiple rows while
	// bounding the read to 64 entries per type.
	delta := func(alias, sign string) string {
		return `INSERT INTO catalog_browsable_counts(type,shard,n)
 SELECT ` + alias + `type, (` + alias + `key & 63), ` + sign + ` WHERE ` + browsableCountMember(alias) + `
 ON CONFLICT(type,shard) DO UPDATE SET n=catalog_browsable_counts.n+excluded.n;`
	}
	const columns = "key,type,browsable,adult"
	changed := `((` + browsableCountMember("OLD.") + `) OR (` + browsableCountMember("NEW.") + `))
 AND (OLD.type IS NOT NEW.type OR (OLD.key & 63) IS NOT (NEW.key & 63)
 OR (OLD.browsable=1 AND OLD.adult=0) IS NOT (NEW.browsable=1 AND NEW.adult=0))`
	store.Register(component, 1, schema+`
CREATE TRIGGER catalog_browsable_counts_insert AFTER INSERT ON catalog_titles
 BEGIN `+delta("NEW.", "1")+` END;
CREATE TRIGGER catalog_browsable_counts_delete AFTER DELETE ON catalog_titles
 BEGIN `+delta("OLD.", "-1")+` END;
CREATE TRIGGER catalog_browsable_counts_update AFTER UPDATE OF `+columns+` ON catalog_titles
 WHEN `+changed+` BEGIN `+delta("OLD.", "-1")+delta("NEW.", "1")+` END;`)
	store.RegisterDialect(component, 1, store.Postgres, `LOCK TABLE catalog_titles IN SHARE ROW EXCLUSIVE MODE;`+schema+`
CREATE FUNCTION catalog_browsable_counts_change() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
 IF TG_OP<>'INSERT' THEN `+delta("OLD.", "-1")+` END IF;
 IF TG_OP<>'DELETE' THEN `+delta("NEW.", "1")+` END IF;
 RETURN NULL; END $$;
CREATE TRIGGER catalog_browsable_counts_change AFTER INSERT OR DELETE ON catalog_titles
 FOR EACH ROW EXECUTE FUNCTION catalog_browsable_counts_change();
CREATE TRIGGER catalog_browsable_counts_update AFTER UPDATE OF `+columns+` ON catalog_titles
 FOR EACH ROW WHEN (`+pgDistinct(changed)+`) EXECUTE FUNCTION catalog_browsable_counts_change();`)
	// Concurrent importers each insert hundreds of titles spread over every
	// key shard, so a key-addressed shard made each transaction hold all 64
	// rows until commit, in an order that differs per importer. Each
	// PostgreSQL transaction instead claims one free shard and writes all of
	// its deltas there; readers only ever sum the shards.
	store.Register(component, 2, "SELECT 1;")
	store.RegisterDialect(component, 2, store.Postgres, `
CREATE FUNCTION catalog_browsable_counts_shard() RETURNS integer LANGUAGE plpgsql AS $$
DECLARE
 claimed text := current_setting('ether.browsable_count_shard', true);
 space integer := hashtext('ether:catalog-browsable-counts');
 base integer := pg_backend_pid() & 63;
BEGIN
 IF claimed IS NOT NULL AND claimed<>'' THEN RETURN claimed::integer; END IF;
 FOR i IN 0..63 LOOP
  IF pg_try_advisory_xact_lock(space, (base+i) & 63) THEN
   PERFORM set_config('ether.browsable_count_shard', ((base+i) & 63)::text, true);
   RETURN (base+i) & 63;
  END IF;
 END LOOP;
 -- More concurrent writers than shards: queue for this backend's own shard.
 PERFORM pg_advisory_xact_lock(space, base);
 PERFORM set_config('ether.browsable_count_shard', base::text, true);
 RETURN base;
END $$;
CREATE OR REPLACE FUNCTION catalog_browsable_counts_change() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE claimed integer;
BEGIN
 IF TG_OP<>'INSERT' AND `+browsableCountMember("OLD.")+` THEN
  claimed := catalog_browsable_counts_shard();
  INSERT INTO catalog_browsable_counts(type,shard,n) VALUES (OLD.type,claimed,-1)
  ON CONFLICT(type,shard) DO UPDATE SET n=catalog_browsable_counts.n+excluded.n;
 END IF;
 IF TG_OP<>'DELETE' AND `+browsableCountMember("NEW.")+` THEN
  claimed := catalog_browsable_counts_shard();
  INSERT INTO catalog_browsable_counts(type,shard,n) VALUES (NEW.type,claimed,1)
  ON CONFLICT(type,shard) DO UPDATE SET n=catalog_browsable_counts.n+excluded.n;
 END IF;
 RETURN NULL;
END $$;`)
	store.RegisterLocalTable(browsableCountTable)
	store.RegisterRestore(component, func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return func(ctx context.Context, tx *sql.Tx) error { return rebuildBrowsableCount(ctx, tx) }, nil
	}, browsableCountTable)
}

func rebuildBrowsableCount(ctx context.Context, db execer) error {
	if _, err := db.ExecContext(ctx, `DELETE FROM catalog_browsable_counts`); err != nil {
		return err
	}
	_, err := db.ExecContext(ctx, browsableCountBackfill)
	return err
}
