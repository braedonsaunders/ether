package collections

import (
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

func TestCollectionVisibilityMigrationAndDelete(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenMemory(store.WithMigrationCeiling(ctx, map[string]int{"collections": 18, "viewer_policy": 9}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	trigger := `DROP TRIGGER IF EXISTS viewer_policy_collections_specs_update;
CREATE TRIGGER viewer_policy_collections_specs_update AFTER UPDATE ON collections_specs
 WHEN OLD.enabled<>NEW.enabled BEGIN SELECT 1; END;`
	if store.DialectOf(db) == store.Postgres {
		trigger = `
DROP TRIGGER IF EXISTS viewer_policy_collections_specs_update ON collections_specs;
CREATE FUNCTION test_collection_update() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NEW; END; $$;
CREATE TRIGGER viewer_policy_collections_specs_update AFTER UPDATE OF enabled ON collections_specs
FOR EACH ROW WHEN (OLD.enabled<>NEW.enabled) EXECUTE FUNCTION test_collection_update();`
	}
	if _, err := db.ExecContext(ctx, trigger); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
CREATE TABLE personalize_meta (k TEXT PRIMARY KEY, v TEXT NOT NULL);
INSERT INTO personalize_meta VALUES ('rows-pages-v1-backup', '{"global":[{"rows":[
 {"row":"home.collection:1","status":"pin"},{"row":"collection.2","status":"pin"}
]}]}');
CREATE TABLE personalize_pages (page TEXT PRIMARY KEY, document TEXT NOT NULL, revision INTEGER NOT NULL);
INSERT INTO collections_specs(id, spec_json, enabled) VALUES
  (1, '{"name":"Draft","enabled":false,"browseInApps":true}', 0),
  (2, '{"name":"Page only","enabled":true,"browseInApps":false}', 1),
  (3, '{"name":"Shown","enabled":true,"browseInApps":true}', 1);
INSERT INTO personalize_pages VALUES('home', '{"rows":[
  {"id":"draft","source":{"kind":"collection","params":{"collection":"1"}}},
  {"id":"saved","source":{"kind":"collection","params":{"collection":"2"}}}
], "variants":[{"viewer":7,"rows":[{"row":"draft"},{"row":"saved"}]}]}',5);
INSERT INTO personalize_pages VALUES('movies', '{"rows":[
  {"id":"nested","collectionPage":{"rows":[
    {"id":"child","source":{"kind":"collection","params":{"collection":"2"}}}
  ]}}
]}',2);
`); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	var legacy string
	if err := db.QueryRowContext(ctx, `SELECT v FROM personalize_meta WHERE k='rows-pages-v1-backup'`).Scan(&legacy); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(legacy, "collection:1") || !strings.Contains(legacy, "collection.2") {
		t.Fatalf("legacy rows: %s", legacy)
	}
	svc := &Service{db: db, log: slog.Default(), now: time.Now}
	for id, browse := range map[string]bool{"1": false, "2": false, "3": true} {
		row, err := svc.rowByID(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if row.spec.BrowseInApps != browse || !visible(row, nil) {
			t.Fatalf("collection %s: browse=%v", id, row.spec.BrowseInApps)
		}
	}
	check := func(page string, wantRev int64, absent string) {
		t.Helper()
		var rev int64
		var raw string
		if err := db.QueryRowContext(ctx, `SELECT document,revision FROM personalize_pages WHERE page=?`, page).Scan(&raw, &rev); err != nil {
			t.Fatal(err)
		}
		if _, changed, err := prunePageDocument(raw, map[string]bool{absent: true}, rev); err != nil || changed || rev != wantRev || !json.Valid([]byte(raw)) {
			t.Fatalf("page %s rev %d: %s (%v)", page, rev, raw, err)
		}
	}
	check("home", 6, "1")
	check("movies", 2, "1")
	if err := svc.deleteRowTx(ctx, 2, true); err != nil {
		t.Fatal(err)
	}
	check("home", 7, "2")
	check("movies", 3, "2")
}
