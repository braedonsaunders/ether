package catalog

import (
	"context"
	"database/sql"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

// RegisterCollectionReleaseProjection installs the release projection when
// the collections component is available. A plain collection enters the
// directory when its first non-adult member releases. The projection stores
// that instant and cumulative counts for each owner and media type. Reads
// seek the last count at or before the catalogue clock.
func RegisterCollectionReleaseProjection() {
	const component = "collections_release_counts"
	store.RegisterAfter(component, "collections_member_lookup", "catalog")
	store.RegisterLocalTable("collections_release_projection")
	store.RegisterLocalTable("collections_release_totals")
	store.RegisterLocalTable("collections_release_lock")
	store.RegisterRestore(component, func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return rebuildCollectionReleaseProjection, nil
	}, "collections_release_projection", "collections_release_totals")
	const schema = `
CREATE TABLE collections_release_projection(id BIGINT PRIMARY KEY,owner_user_id BIGINT NOT NULL,browse_type TEXT NOT NULL,release_at BIGINT);
CREATE TABLE collections_release_totals(owner_user_id BIGINT NOT NULL,browse_type TEXT NOT NULL,release_at BIGINT NOT NULL,total BIGINT NOT NULL,
 PRIMARY KEY(owner_user_id,browse_type,release_at));
CREATE TABLE collections_release_lock(id BIGINT PRIMARY KEY);
INSERT INTO collections_release_lock VALUES(1);
CREATE VIEW collections_release_source AS
 SELECT s.id,s.owner_user_id,s.browse_type,
 CASE WHEN s.browse_mode=1 AND s.build_hash<>'' AND s.last_built_at<>0 THEN (
  SELECT MIN(CASE WHEN t.release_known<>1 THEN h.earliest_ts
   WHEN h.earliest_ts IS NULL OR t.released_ts<=h.earliest_ts THEN t.released_ts ELSE h.earliest_ts END)
  FROM collections_members cm JOIN catalog_titles t ON t.key=cm.key
  LEFT JOIN catalog_home_release h ON t.type='movie' AND h.key=t.key AND h.checked<>0 AND h.earliest_ts<>0
  WHERE cm.spec_id=s.id AND t.adult=0
 ) END AS release_at FROM collections_specs s;
`
	refresh := func(predicate string) string {
		return `INSERT INTO collections_release_projection
 SELECT id,owner_user_id,browse_type,release_at FROM collections_release_source WHERE ` + predicate + `
 ON CONFLICT(id) DO UPDATE SET owner_user_id=excluded.owner_user_id,browse_type=excluded.browse_type,release_at=excluded.release_at
 WHERE collections_release_projection.owner_user_id IS DISTINCT FROM excluded.owner_user_id
 OR collections_release_projection.browse_type IS DISTINCT FROM excluded.browse_type
 OR collections_release_projection.release_at IS DISTINCT FROM excluded.release_at;`
	}
	// Create the break at the affected timestamp, then shift the suffix.
	// Keep only breakpoints that still have a collection entering there.
	delta := func(record, operation string) string {
		media := record + ".browse_type"
		owner := record + ".owner_user_id"
		at := record + ".release_at"
		var sql strings.Builder
		for _, typ := range []string{media, "'*'"} {
			key := "owner_user_id=" + owner + " AND browse_type=" + typ
			if operation == "+1" {
				sql.WriteString(`INSERT INTO collections_release_totals
 SELECT ` + owner + "," + typ + "," + at + `,COALESCE((SELECT total FROM collections_release_totals WHERE ` +
					key + " AND release_at<" + at + " ORDER BY release_at DESC LIMIT 1),0) WHERE " + at + ` IS NOT NULL
 ON CONFLICT(owner_user_id,browse_type,release_at) DO NOTHING;
`)
			}
			sql.WriteString("UPDATE collections_release_totals SET total=total" + operation + " WHERE " + key + " AND release_at>=" + at + ";\n")
			if operation == "-1" {
				sql.WriteString("DELETE FROM collections_release_totals WHERE " + key + " AND release_at=" + at +
					" AND NOT EXISTS(SELECT 1 FROM collections_release_projection p WHERE p.owner_user_id=" + owner +
					" AND p.release_at=" + at + " AND (" + typ + "='*' OR p.browse_type=" + typ + "));\n")
			}
		}
		return sql.String()
	}
	add, remove := delta("new", "+1"), delta("old", "-1")
	const removeSpec = "DELETE FROM collections_release_projection WHERE id=old.id;"
	const specColumns = "owner_user_id,browse_type,browse_mode,last_built_at,build_hash"
	memberRefresh := func(key string) string {
		return "id IN (SELECT spec_id FROM collections_members WHERE key=" + key + ")"
	}
	const removeProjectionIndex = `
CREATE INDEX collections_release_projection_at ON collections_release_projection(owner_user_id,release_at,browse_type);
`
	sqlite := schema + removeProjectionIndex + `
CREATE TRIGGER collections_release_add AFTER INSERT ON collections_release_projection BEGIN ` + add + ` END;
CREATE TRIGGER collections_release_remove AFTER DELETE ON collections_release_projection BEGIN ` + remove + ` END;
CREATE TRIGGER collections_release_change AFTER UPDATE ON collections_release_projection BEGIN ` + remove + add + ` END;
CREATE TRIGGER collections_release_spec_add AFTER INSERT ON collections_specs BEGIN ` + refresh("id=new.id") + ` END;
CREATE TRIGGER collections_release_spec_change AFTER UPDATE OF ` + specColumns + ` ON collections_specs BEGIN ` + refresh("id=new.id") + ` END;
CREATE TRIGGER collections_release_spec_remove AFTER DELETE ON collections_specs BEGIN ` + removeSpec + ` END;
CREATE TRIGGER collections_release_member_add AFTER INSERT ON collections_members BEGIN ` + refresh("id=new.spec_id") + ` END;
CREATE TRIGGER collections_release_member_remove AFTER DELETE ON collections_members BEGIN ` + refresh("id=old.spec_id") + ` END;
CREATE TRIGGER collections_release_member_change AFTER UPDATE OF spec_id,key ON collections_members BEGIN ` + refresh("id IN (old.spec_id,new.spec_id)") + ` END;
`
	for _, row := range []struct{ table, update, change string }{
		{"catalog_titles", "type,adult,released_ts", "old.type IS DISTINCT FROM new.type OR old.adult IS DISTINCT FROM new.adult OR old.released_ts IS DISTINCT FROM new.released_ts"},
		{"catalog_home_release", "checked,earliest_ts", "(old.checked=0) IS DISTINCT FROM (new.checked=0) OR old.earliest_ts IS DISTINCT FROM new.earliest_ts"},
	} {
		prefix := "collections_release_" + row.table
		sqlite += "CREATE TRIGGER " + prefix + "_add AFTER INSERT ON " + row.table + " BEGIN " + refresh(memberRefresh("new.key")) + " END;\n"
		sqlite += "CREATE TRIGGER " + prefix + "_remove AFTER DELETE ON " + row.table + " BEGIN " + refresh(memberRefresh("old.key")) + " END;\n"
		sqlite += "CREATE TRIGGER " + prefix + "_change AFTER UPDATE OF " + row.update + " ON " + row.table + " WHEN " + row.change + " BEGIN " + refresh(memberRefresh("new.key")) + " END;\n"
	}
	store.Register(component, 1, sqlite+refresh("true"))
	const lock = "SELECT id INTO locked FROM collections_release_lock WHERE id=1 FOR UPDATE;"
	pg := `
LOCK TABLE catalog_titles, catalog_home_release, collections_specs, collections_members IN SHARE ROW EXCLUSIVE MODE;
` + schema + removeProjectionIndex + `
CREATE FUNCTION collections_release_delta() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP<>'INSERT' THEN ` + remove + ` END IF;
 IF TG_OP<>'DELETE' THEN ` + add + ` END IF;
 RETURN NULL;
END $$;
CREATE TRIGGER collections_release_delta AFTER INSERT OR UPDATE OR DELETE ON collections_release_projection
 FOR EACH ROW EXECUTE FUNCTION collections_release_delta();
CREATE FUNCTION collections_release_spec_refresh() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE locked BIGINT;
BEGIN
 ` + lock + `
 IF TG_OP='DELETE' THEN ` + removeSpec + ` ELSE ` + refresh("id=new.id") + ` END IF;
 RETURN NULL;
END $$;
CREATE TRIGGER collections_release_spec_refresh AFTER INSERT OR DELETE OR UPDATE OF ` + specColumns + ` ON collections_specs
 FOR EACH ROW EXECUTE FUNCTION collections_release_spec_refresh();
CREATE FUNCTION collections_release_member_refresh() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE locked BIGINT;
BEGIN
 ` + lock + `
 IF TG_OP='DELETE' THEN ` + refresh("id=old.spec_id") + `
 ELSIF TG_OP='INSERT' THEN ` + refresh("id=new.spec_id") + `
 ELSE ` + refresh("id IN (old.spec_id,new.spec_id)") + ` END IF;
 RETURN NULL;
END $$;
CREATE TRIGGER collections_release_member_refresh AFTER INSERT OR DELETE OR UPDATE OF spec_id,key ON collections_members
 FOR EACH ROW EXECUTE FUNCTION collections_release_member_refresh();
CREATE FUNCTION collections_release_catalog_refresh() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE changed_key BIGINT; locked BIGINT;
BEGIN
 IF TG_OP='DELETE' THEN changed_key:=old.key; ELSE changed_key:=new.key; END IF;
 ` + lock + `
 IF EXISTS(SELECT 1 FROM collections_members WHERE key=changed_key) THEN
  ` + refresh(memberRefresh("changed_key")) + `
 END IF;
 RETURN NULL;
END $$;
CREATE TRIGGER collections_release_catalog_title AFTER INSERT OR DELETE OR UPDATE OF type,adult,released_ts ON catalog_titles
 FOR EACH ROW EXECUTE FUNCTION collections_release_catalog_refresh();
CREATE TRIGGER collections_release_catalog_home AFTER INSERT OR DELETE OR UPDATE OF checked,earliest_ts ON catalog_home_release
 FOR EACH ROW EXECUTE FUNCTION collections_release_catalog_refresh();
`
	store.RegisterDialect(component, 1, store.Postgres, pg+refresh("true"))
}

// rebuildCollectionReleaseProjection is shared with logical restore and the
// SQLite tier swap, which replaces the catalogue without row-level deletes.
func rebuildCollectionReleaseProjection(ctx context.Context, tx *sql.Tx) error {
	for _, q := range []string{
		"DELETE FROM collections_release_projection",
		"INSERT INTO collections_release_projection SELECT id,owner_user_id,browse_type,release_at FROM collections_release_source",
	} {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	return nil
}

func rebuildCollectionReleaseAfterTierSwap(ctx context.Context, tx *sql.Tx) error {
	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='collections_release_projection')").Scan(&exists); err != nil || !exists {
		return err
	}
	return rebuildCollectionReleaseProjection(ctx, tx)
}
