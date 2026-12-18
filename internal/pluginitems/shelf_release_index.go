package pluginitems

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	const order = "plugin_shelf_projection_order"
	store.RegisterAfter(order, "pluginitems")
	store.Register(order, 1, "")
	store.Register(order, 3, "")
	store.RegisterDialect(order, 3, store.Postgres, `CREATE INDEX IF NOT EXISTS plugin_shelf_text_release_ref ON plugin_shelf_text_release(item_ref,field,(md5(value)),value_id);`)
	store.RegisterAfter(shelfProjectionBackfill, order)
	store.Register(shelfProjectionBackfill, 1, "")
	store.RegisterPostgresChunks(shelfProjectionBackfill, 1, backfillShelfReleaseChunk)
	const seek = "plugin_shelf_projection_seek"
	store.RegisterAfter(seek, shelfProjectionBackfill)
	store.Register(seek, 1, shelfReleaseOrderDDL(false))
	store.RegisterDialect(seek, 1, store.Postgres, shelfReleaseOrderDDL(true))
	store.Register("pluginitems", 78, shelfReleaseSchema(store.SQLite))
	store.RegisterDialect("pluginitems", 78, store.Postgres, shelfReleaseSchema(store.Postgres))
	store.RegisterLocalTable("plugin_shelf_text_release")
	store.RegisterRestore("pluginitems_shelf_text_release", func(ctx context.Context, tx *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, "DELETE FROM plugin_shelf_text_release;"+shelfReleaseInsert(""))
			return err
		}, nil
	}, "plugin_shelf_text_release")
}

func backfillShelfReleaseChunk(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
	refs, err := shelfProjectionItemPage(ctx, tx, cursor, true)
	if err != nil || len(refs) == 0 {
		return cursor, len(refs) == 0, err
	}
	encoded, err := json.Marshal(refs)
	if err != nil {
		return cursor, false, err
	}
	const wanted = "SELECT value COLLATE \"C\" FROM jsonb_array_elements_text(CAST(? AS JSONB))"
	// Lock existing fields as well as their parent metadata. Use a new
	// snapshot after acquiring the locks, so committed trigger writes are
	// visible. Newly inserted fields already carry their own projection.
	rows, err := tx.QueryContext(ctx, `SELECT 1 FROM (`+wanted+`) wanted(item_ref)
		CROSS JOIN LATERAL (SELECT 1 FROM plugin_item_fields f
			WHERE f.item_ref=wanted.item_ref AND f.v_text<>'' FOR SHARE OF f) fields`, string(encoded))
	if err != nil {
		return cursor, false, err
	}
	for rows.Next() {
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return cursor, false, err
	}
	query := `INSERT INTO plugin_shelf_text_release(item_ref,library_id,level,field,value,value_id,released,rating_level)
		SELECT i.item_ref,i.library_id,i.level,f.field,f.v_text,f.v_int,i.released,i.rating_level
		FROM (` + wanted + `) w(item_ref)
		CROSS JOIN LATERAL (SELECT * FROM plugin_items WHERE item_ref=w.item_ref LIMIT 1) i
		CROSS JOIN LATERAL (SELECT field,v_text,v_int FROM plugin_item_fields WHERE item_ref=w.item_ref AND v_text<>'' OFFSET 0) f
		WHERE NOT EXISTS (SELECT 1 FROM plugin_shelf_text_release r WHERE r.item_ref=w.item_ref AND r.field=f.field
			AND md5(r.value)=md5(f.v_text) AND r.value=f.v_text AND r.value_id=f.v_int OFFSET 0)`
	if _, err := tx.ExecContext(ctx, query, string(encoded)); err != nil {
		return cursor, false, err
	}
	return refs[len(refs)-1], false, nil
}

func shelfReleaseOrderDDL(pg bool) string {
	value := "value"
	if pg {
		value = "(md5(value))"
	}
	return "CREATE INDEX IF NOT EXISTS plugin_shelf_text_release_desc ON plugin_shelf_text_release(library_id,level,field," + value + ",released DESC,item_ref);" +
		"CREATE INDEX IF NOT EXISTS plugin_shelf_text_release_asc ON plugin_shelf_text_release(library_id,level,field," + value + ",released,item_ref);" +
		"CREATE INDEX IF NOT EXISTS plugin_shelf_text_release_rating_desc ON plugin_shelf_text_release(library_id,level,field," + value + ",rating_level,released DESC,item_ref);" +
		"CREATE INDEX IF NOT EXISTS plugin_shelf_text_release_rating_asc ON plugin_shelf_text_release(library_id,level,field," + value + ",rating_level,released,item_ref);"
}

func shelfReleaseInsert(predicate string) string {
	return `INSERT INTO plugin_shelf_text_release(item_ref,library_id,level,field,value,value_id,released,rating_level)
		SELECT i.item_ref,i.library_id,i.level,f.field,f.v_text,f.v_int,i.released,i.rating_level
		FROM plugin_item_fields f JOIN plugin_items i ON i.item_ref=f.item_ref
		WHERE f.v_text<>''` + predicate + ";"
}

func shelfReleaseSchema(d store.Dialect) string {
	refType := "TEXT"
	if d == store.Postgres {
		refType = `TEXT COLLATE "C"`
	}
	ddl := `CREATE TABLE plugin_shelf_text_release (
		item_ref ` + refType + ` NOT NULL,
		library_id BIGINT NOT NULL, level ` + refType + ` NOT NULL, field TEXT NOT NULL,
		value TEXT NOT NULL, value_id BIGINT NOT NULL, released BIGINT NOT NULL, rating_level INTEGER NOT NULL
	);
`
	if d == store.SQLite {
		ddl += shelfReleaseInsert("") + `CREATE UNIQUE INDEX plugin_shelf_text_release_ref
			ON plugin_shelf_text_release(item_ref,field,value,value_id);`
	}
	const remove = `DELETE FROM plugin_shelf_text_release WHERE item_ref=OLD.item_ref AND field=OLD.field AND value=OLD.v_text AND value_id=OLD.v_int;`
	add := shelfReleaseInsert(" AND f.item_ref=NEW.item_ref AND f.field=NEW.field AND f.v_text=NEW.v_text AND f.v_int=NEW.v_int")
	return ddl +
		collectionDerivedTrigger(d, "plugin_item_fields", "INSERT", "shelf_release_add", "NEW.v_text<>''", add) +
		collectionDerivedTrigger(d, "plugin_item_fields", "DELETE", "shelf_release_remove", "OLD.v_text<>''", remove) +
		collectionDerivedTrigger(d, "plugin_item_fields", "UPDATE OF item_ref,field,v_text,v_int", "shelf_release_replace",
			"((OLD.v_text<>'') OR (NEW.v_text<>'')) AND ("+triggerColumnsChanged(d == store.Postgres, "item_ref,field,v_text,v_int")+")",
			"DELETE FROM plugin_shelf_text_release WHERE item_ref=OLD.item_ref AND field=OLD.field AND value=OLD.v_text AND value_id=OLD.v_int;"+
				shelfReleaseInsert(" AND f.item_ref=NEW.item_ref AND f.field=NEW.field AND f.v_text=NEW.v_text AND f.v_int=NEW.v_int")) +
		collectionDerivedTrigger(d, "plugin_items", "UPDATE OF library_id,level,released,rating_level", "shelf_release_move",
			triggerColumnsChanged(d == store.Postgres, "library_id,level,released,rating_level"),
			"UPDATE plugin_shelf_text_release SET library_id=NEW.library_id,level=NEW.level,released=NEW.released,rating_level=NEW.rating_level WHERE item_ref=NEW.item_ref;") +
		collectionDerivedTrigger(d, "plugin_items", "DELETE", "shelf_release_remove", "",
			"DELETE FROM plugin_shelf_text_release WHERE item_ref=OLD.item_ref;")
}

type shelfReleaseScope struct {
	level, field string
	values       []string
}

func shelfGenresAllBlocked(values, blocked []string) bool {
	if len(values) == 0 || len(blocked) == 0 {
		return false
	}
	for _, value := range values {
		found := false
		for _, genre := range blocked {
			if strings.EqualFold(strings.TrimSpace(value), strings.TrimSpace(genre)) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func (p browseQueryPlan) shelfReleasePage(isPG bool, cols, where string, args []any, order string, limit, band int) (string, []any) {
	scope := p.shelfRelease
	if len(scope.values) == 1 {
		return p.shelfReleaseValuePage(isPG, cols, where, args, order, limit, band, scope.values[0])
	}
	// Each value supplies at most one page. Deduplicate after merging the
	// windows, since a multi-value title can belong to several buckets.
	var queries []string
	var params []any
	for _, value := range scope.values {
		query, pageArgs := p.shelfReleaseValuePage(isPG, cols, where, args, order, limit, band, value)
		queries = append(queries, "SELECT * FROM ("+query+") bucket")
		params = append(params, pageArgs...)
	}
	return "SELECT DISTINCT * FROM (" + strings.Join(queries, " UNION ALL ") + ") i ORDER BY " + order + " LIMIT ?", append(params, limit)
}

func (p browseQueryPlan) shelfReleaseValuePage(isPG bool, cols, where string, args []any, order string, limit, band int, bucket string) (string, []any) {
	scope := p.shelfRelease
	source := "plugin_shelf_text_release s"
	lookup := " CROSS JOIN plugin_items i INDEXED BY sqlite_autoindex_plugin_items_1 ON i.item_ref=s.item_ref"
	value := "s.value=?"
	params := []any{p.libraryID, scope.level, scope.field, bucket}
	if isPG {
		lookup = " CROSS JOIN LATERAL (SELECT * FROM plugin_items WHERE item_ref=s.item_ref LIMIT 1) i"
		value = "md5(s.value)=md5(CAST(? AS TEXT)) AND s.value=?"
		params = append(params, bucket)
	} else {
		index := "plugin_shelf_text_release"
		if band > 0 {
			index += "_rating"
		}
		if strings.Contains(order, " DESC") {
			source += " INDEXED BY " + index + "_desc"
		} else {
			source += " INDEXED BY " + index + "_asc"
		}
	}
	if band > 0 {
		value += " AND s.rating_level=?"
		params = append(params, band)
	}
	where = strings.ReplaceAll(where, "i.released", "s.released")
	order = strings.ReplaceAll(order, "i.", "s.")
	query := "SELECT " + cols + " FROM " + source + lookup +
		" WHERE s.library_id=? AND s.level=? AND s.field=? AND " + value +
		" AND (" + where + ") ORDER BY " + order + " LIMIT ?"
	return query, append(append(params, args...), limit)
}

func (s *Service) shelfProjectionReady(ctx context.Context, version int) (bool, error) {
	if store.DialectOf(s.db) != store.Postgres {
		return true, nil
	}
	return reqmemo.Do(ctx, fmt.Sprintf("plugin-shelf-projection-ready:%p:%d", s, version), func() (bool, error) {
		var ready bool
		err := s.catalogueReader(ctx).QueryRowContext(ctx, `SELECT EXISTS(
			SELECT 1 FROM schema_migrations WHERE component='plugin_shelf_projection_backfill' AND version=?)
			AND (CAST(? AS INTEGER)<>1 OR EXISTS(
				SELECT 1 FROM schema_migrations WHERE component='plugin_shelf_projection_seek' AND version=1))`, version, version).Scan(&ready)
		return ready, err
	})
}
