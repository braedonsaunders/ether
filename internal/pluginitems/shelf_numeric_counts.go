package pluginitems

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

const shelfNumberCountsTable = "plugin_shelf_number_prefix_count"
const shelfNumberCountKey = "library_id,level,kind,field,prefix"
const shelfNumberKinds = "('int','float','year','rating')"
const shelfNumberShifts = "(WITH RECURSIVE shifts(n) AS (SELECT 0 UNION ALL SELECT n+4 FROM shifts WHERE n<60) SELECT n FROM shifts) sh"
const shelfNumberCountInsert = "INSERT INTO " + shelfNumberCountsTable + "(" + shelfNumberCountKey + ",cnt) "

const shelfNumberCountBackfill = shelfNumberCountInsert + `
	SELECT library_id,level,kind,field,CAST(sh.n AS TEXT)||':'||CAST(bucket >> sh.n AS TEXT),SUM(cnt)
	FROM plugin_facet_number_count CROSS JOIN ` + shelfNumberShifts + `
	WHERE kind IN ` + shelfNumberKinds + ` AND cnt<>0
	GROUP BY library_id,level,kind,field,sh.n,bucket >> sh.n;`

func init() {
	const version = 82
	store.Register("pluginitems", version, shelfNumberCountSchema(store.SQLite)+shelfNumberCountBackfill)
	store.RegisterDialect("pluginitems", version, store.Postgres, shelfNumberCountSchema(store.Postgres))
	store.Register(shelfProjectionBackfill, 3, "")
	store.RegisterPostgresChunks(shelfProjectionBackfill, 3, backfillShelfNumberCountChunk)
	const chunkedVersion = 86
	store.Register("pluginitems", chunkedVersion, "")
	store.RegisterDialect("pluginitems", chunkedVersion, store.Postgres, shelfNumberChunkSchema())
	store.RegisterLocalTable(shelfNumberCountsTable)
}

// Each tally contributes either its whole current count or only its delta.
// The flag and the aggregate change together while PostgreSQL holds the
// source row lock. An ordinary write can initialize the row before the
// backfill reaches it, and the backfill then has nothing to add.
func shelfNumberChunkSchema() string {
	const source = "plugin_facet_number_count"
	return `
DROP TRIGGER IF EXISTS plugin_facet_number_count_shelf_prefix_add ON ` + source + `;
DROP TRIGGER IF EXISTS plugin_facet_number_count_shelf_prefix_change ON ` + source + `;
DROP TRIGGER IF EXISTS plugin_facet_number_count_shelf_prefix_remove ON ` + source + `;
DO $$
BEGIN
	IF EXISTS (SELECT 1 FROM schema_migrations WHERE component='plugin_shelf_projection_backfill' AND version=3) THEN
		ALTER TABLE ` + source + ` ADD COLUMN shelf_prefix_counted BOOLEAN NOT NULL DEFAULT TRUE;
	ELSE
		ALTER TABLE ` + source + ` ADD COLUMN shelf_prefix_counted BOOLEAN NOT NULL DEFAULT FALSE;
		ALTER TABLE ` + source + ` ALTER COLUMN shelf_prefix_counted SET DEFAULT TRUE;
		TRUNCATE ` + shelfNumberCountsTable + `;
	END IF;
END $$;
CREATE OR REPLACE FUNCTION plugin_facet_number_count_shelf_prefix_sync() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE weight BIGINT;
BEGIN
	IF TG_OP='DELETE' THEN
		IF OLD.shelf_prefix_counted AND OLD.cnt<>0 AND OLD.kind IN ` + shelfNumberKinds + ` THEN
			` + shelfNumberDelta("OLD", "-OLD.cnt", true) + `
		END IF;
		RETURN NULL;
	END IF;
	IF NEW.kind NOT IN ` + shelfNumberKinds + ` THEN
		RETURN NULL;
	END IF;
	weight := NEW.cnt;
	IF TG_OP='UPDATE' AND OLD.shelf_prefix_counted THEN
		weight := weight-OLD.cnt;
	END IF;
	IF weight<>0 THEN
		` + shelfNumberDelta("NEW", "weight", true) + `
	END IF;
	RETURN NULL;
END $$;
CREATE OR REPLACE FUNCTION plugin_facet_number_count_shelf_prefix_mark() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	NEW.shelf_prefix_counted := TRUE;
	RETURN NEW;
END $$;
DROP TRIGGER IF EXISTS plugin_facet_number_count_shelf_prefix_mark ON ` + source + `;
CREATE TRIGGER plugin_facet_number_count_shelf_prefix_mark
	BEFORE UPDATE OF cnt,shelf_prefix_counted ON ` + source + `
	FOR EACH ROW WHEN (NOT OLD.shelf_prefix_counted AND NEW.kind IN ` + shelfNumberKinds + `)
	EXECUTE FUNCTION plugin_facet_number_count_shelf_prefix_mark();
DROP TRIGGER IF EXISTS plugin_facet_number_count_shelf_prefix_sync ON ` + source + `;
CREATE TRIGGER plugin_facet_number_count_shelf_prefix_sync
	AFTER INSERT OR UPDATE OF cnt,shelf_prefix_counted OR DELETE ON ` + source + `
	FOR EACH ROW EXECUTE FUNCTION plugin_facet_number_count_shelf_prefix_sync();`
}

type shelfNumberCursor struct {
	Library int64  `json:"library"`
	Level   string `json:"level"`
	Kind    string `json:"kind"`
	Field   string `json:"field"`
	Bucket  int64  `json:"bucket"`
}

func backfillShelfNumberCountChunk(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
	var after shelfNumberCursor
	if cursor != "" {
		if err := json.Unmarshal([]byte(cursor), &after); err != nil {
			return cursor, false, err
		}
	}
	const key = "library_id,level,kind,field,bucket"
	const chunkSize = 64
	query := "SELECT " + key + " FROM plugin_facet_number_count"
	var args []any
	if cursor != "" {
		query += " WHERE (" + key + ")>(?,?,?,?,?)"
		args = append(args, after.Library, after.Level, after.Kind, after.Field, after.Bucket)
	}
	rows, err := tx.QueryContext(ctx, query+" ORDER BY "+key+" LIMIT ?", append(args, chunkSize)...)
	if err != nil {
		return cursor, false, err
	}
	var keys []shelfNumberCursor
	var libraries []int64
	for rows.Next() {
		var k shelfNumberCursor
		if err := rows.Scan(&k.Library, &k.Level, &k.Kind, &k.Field, &k.Bucket); err != nil {
			rows.Close()
			return cursor, false, err
		}
		keys = append(keys, k)
		libraries = append(libraries, k.Library)
	}
	err = rows.Err()
	rows.Close()
	if err != nil || len(keys) == 0 {
		return cursor, len(keys) == 0, err
	}
	// Follow the live numeric writer's lock order before modifying tally
	// keys and their shared prefix rows. Locks last only for this page.
	for _, library := range slices.Compact(libraries) {
		if _, err := tx.ExecContext(ctx, "SELECT "+numericFacetLockSQL("CAST(? AS BIGINT)"), library); err != nil {
			return cursor, false, err
		}
	}
	encoded, err := json.Marshal(keys)
	if err != nil {
		return cursor, false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE plugin_facet_number_count t SET shelf_prefix_counted=TRUE
		WHERE (t.library_id,t.level,t.kind,t.field,t.bucket) IN (
			SELECT library,level,kind,field,bucket FROM json_to_recordset(CAST(? AS JSON))
				AS wanted(library BIGINT,level TEXT,kind TEXT,field TEXT,bucket BIGINT))
		AND NOT t.shelf_prefix_counted AND t.kind IN `+shelfNumberKinds, string(encoded)); err != nil {
		return cursor, false, err
	}
	next, err := json.Marshal(keys[len(keys)-1])
	return string(next), false, err
}

func shelfNumberCountSchema(d store.Dialect) string {
	const source = "plugin_facet_number_count"
	const ddl = `CREATE TABLE ` + shelfNumberCountsTable + ` (
		library_id BIGINT NOT NULL, level TEXT NOT NULL, kind TEXT NOT NULL, field TEXT NOT NULL,
		prefix TEXT NOT NULL, cnt BIGINT NOT NULL,
		PRIMARY KEY (` + shelfNumberCountKey + `)
	);`
	return ddl + collectionDerivedTrigger(d, source, "INSERT", "shelf_prefix_add", "NEW.cnt<>0 AND NEW.kind IN "+shelfNumberKinds, shelfNumberDelta("NEW", "NEW.cnt", false)) +
		collectionDerivedTrigger(d, source, "UPDATE OF cnt", "shelf_prefix_change", "NEW.cnt<>OLD.cnt AND NEW.kind IN "+shelfNumberKinds, shelfNumberDelta("NEW", "NEW.cnt-OLD.cnt", true)) +
		collectionDerivedTrigger(d, source, "DELETE", "shelf_prefix_remove", "OLD.cnt<>0 AND OLD.kind IN "+shelfNumberKinds, shelfNumberDelta("OLD", "-OLD.cnt", true))
}

func shelfNumberDelta(row, value string, subtract bool) string {
	write := shelfNumberCountInsert + "SELECT " + row + ".library_id," + row + ".level," +
		row + ".kind," + row + ".field,CAST(sh.n AS TEXT)||':'||CAST(" + row + ".bucket >> sh.n AS TEXT)," +
		value + " FROM " + shelfNumberShifts + " WHERE TRUE ORDER BY sh.n" +
		" ON CONFLICT(" + shelfNumberCountKey + ") DO UPDATE SET cnt=" + shelfNumberCountsTable + ".cnt+excluded.cnt;"
	if subtract {
		write += "DELETE FROM " + shelfNumberCountsTable + " WHERE library_id=" + row + ".library_id AND level=" + row +
			".level AND kind=" + row + ".kind AND field=" + row + ".field AND cnt=0 AND prefix IN (" +
			"SELECT CAST(sh.n AS TEXT)||':'||CAST(" + row + ".bucket >> sh.n AS TEXT) FROM " + shelfNumberShifts + ");"
	}
	return write
}

// The range cover has at most two blocks per digit value at every depth.
// Summing those indexed prefix counts gives the exact bucket weights without
// reading the individual values or the intervening tally blocks.
func (t facetNumberTally) shelfRangeCounts(ctx context.Context, db queryer, buckets []tallyFacetBucket) error {
	var tuples []string
	var args []any
	for idx, bucket := range buckets {
		for _, seek := range shelfRangePrefixes(bucket.lo, bucket.hi, t.kind, t.field) {
			tuples = append(tuples, "(CAST(? AS INTEGER),CAST(? AS TEXT))")
			args = append(args, idx, seek.value)
		}
	}
	if len(tuples) == 0 {
		return nil
	}
	query := "WITH wanted(idx,prefix) AS (VALUES " + strings.Join(tuples, ",") + ") " +
		"SELECT w.idx,SUM(COALESCE(c.cnt,0)) FROM wanted w LEFT JOIN " + shelfNumberCountsTable +
		" c ON " + numericTallyScope + " AND c.prefix=w.prefix GROUP BY w.idx"
	rows, err := db.QueryContext(ctx, query, append(args, t.args()...)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var idx, count int
		if err := rows.Scan(&idx, &count); err != nil {
			return err
		}
		buckets[idx].Count = count
	}
	return rows.Err()
}
