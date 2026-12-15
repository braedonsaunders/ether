package catalog

import (
	"database/sql"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

func TestArrSnapshotRepairsLegacyFolderIndex(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	d := store.DialectOf(db)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	backslash := "CHAR(92)"
	if d == store.Postgres {
		backslash = "CHR(92)"
	}
	exec("DROP INDEX arr_titles_folder")
	exec("CREATE INDEX arr_titles_folder ON arr_titles(source_id,arr_url,LOWER(RTRIM(REPLACE(TRIM(" +
		store.JSONText(d, "data", "path") + ")," + backslash + ",'/'),'/')))")
	exec("DELETE FROM schema_migrations WHERE component='arr_sync' AND version=6")
	const insert = "INSERT INTO arr_titles(source_id,arr_id,key,arr_url,data) VALUES('arr:radarr',?,?,'local',?)"
	exec(insert, 1, 101, `{"path":"/Movies/Film/","hasFile":true}`)
	if d == store.Postgres {
		exec("DROP FUNCTION arr_snapshot_json(TEXT)")
	}
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	exec(insert, 2, 102, "invalid JSON")
	var path sql.NullString
	if err := db.QueryRowContext(ctx, "SELECT "+ArrTitlePathSQL(d)+" FROM arr_titles WHERE arr_id=2").Scan(&path); err != nil || path.Valid {
		t.Fatalf("malformed snapshot path = %v, err = %v", path, err)
	}
	if err := db.QueryRowContext(ctx, "SELECT "+ArrTitlePathSQL(d)+" FROM arr_titles WHERE source_id='arr:radarr' AND arr_url='local' AND "+
		ArrTitleFolderSQL(d)+"=?", "/movies/film").Scan(&path); err != nil || path.String != "/Movies/Film/" {
		t.Fatalf("matching snapshot path = %v, err = %v", path, err)
	}
	exec("UPDATE arr_titles SET data='invalid JSON' WHERE arr_id=1")
	var count int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM arr_downloaded_titles").Scan(&count); err != nil || count != 0 {
		t.Fatalf("downloaded titles = %d after invalid update, err = %v", count, err)
	}
}
