package pluginitems

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// A database of a beta has the counts of digit ranges, their triggers and the mark that
// they are complete. Nothing writes them from the step on, an older beta doesn't look for
// them, and the table goes beside the server.
func TestBetasRangeCountsGo(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "ether.db")
	db, err := store.OpenPath(store.WithMigrationCeiling(ctx, map[string]int{shelfNumberCountsRetired: 0}), path)
	if err != nil {
		t.Fatal(err)
	}
	exec := func(query string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TABLE plugin_shelf_number_prefix_count (library_id BIGINT NOT NULL, level TEXT NOT NULL, kind TEXT NOT NULL, field TEXT NOT NULL,
 prefix TEXT NOT NULL, cnt BIGINT NOT NULL, PRIMARY KEY (library_id,level,kind,field,prefix));
CREATE TRIGGER plugin_facet_number_count_shelf_prefix_add AFTER INSERT ON plugin_facet_number_count BEGIN
 INSERT INTO plugin_shelf_number_prefix_count VALUES(NEW.library_id,NEW.level,NEW.kind,NEW.field,'0:'||NEW.bucket,NEW.cnt); END;
CREATE TRIGGER plugin_facet_number_count_shelf_prefix_change AFTER UPDATE OF cnt ON plugin_facet_number_count BEGIN
 UPDATE plugin_shelf_number_prefix_count SET cnt=NEW.cnt; END;
CREATE TRIGGER plugin_facet_number_count_shelf_prefix_remove AFTER DELETE ON plugin_facet_number_count BEGIN
 DELETE FROM plugin_shelf_number_prefix_count; END;
INSERT INTO schema_migrations(component,version) VALUES('plugin_shelf_projection_backfill',3);
INSERT INTO plugin_facet_number_count(library_id,level,kind,field,bucket,cnt,search_label) VALUES(1,'','int','size',7,1,'7')`)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if db, err = store.OpenPath(ctx, path); err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	count := func(query string) (n int) {
		t.Helper()
		if err := db.QueryRowContext(ctx, query).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	exec(`UPDATE plugin_facet_number_count SET cnt=2; DELETE FROM plugin_facet_number_count`)
	if n := count(`SELECT COUNT(*) FROM sqlite_schema WHERE type='trigger' AND name LIKE '%shelf_prefix%'`); n != 0 {
		t.Errorf("%d triggers still write the counts", n)
	}
	if n := count(`SELECT COUNT(*) FROM schema_migrations WHERE component='plugin_shelf_projection_backfill' AND version=3`); n != 0 {
		t.Error("an older beta takes the counts for complete")
	}
	work, stop := context.WithCancel(ctx)
	defer stop()
	served := make(chan struct{})
	go func() {
		defer close(served)
		store.ServeOnlineWork(work, db, func(key string, err error) { t.Error(key, err) })
	}()
	for count(`SELECT COUNT(*) FROM sqlite_schema WHERE name LIKE 'plugin_shelf_number_prefix%'`) != 0 {
		time.Sleep(10 * time.Millisecond)
	}
	stop()
	<-served
}
