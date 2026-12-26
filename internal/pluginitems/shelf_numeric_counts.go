package pluginitems

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/store"
)

// Betas of 0.4.2 kept a count for every range of digits of every number a plugin's items
// have (plugin_shelf_number_prefix_count): ten rows for each number, 125 MB for 117,000
// items. The blocks of plugin_facet_number_block answer the same question, how many items
// lie between two numbers, in a fifth of a millisecond for 105,000 numbers
// (facetNumberTally.rangeCounts). The steps that made the counts keep their numbers and
// make nothing.
const (
	shelfNumberCountsTable   = "plugin_shelf_number_prefix_count"
	shelfNumberFill          = "plugin_shelf_number_prefix_fill"
	shelfNumberCountsRetired = "plugin_shelf_number_prefix_retired"
)

func init() {
	store.Register("pluginitems", 82, "")
	store.Register("pluginitems", 86, "")
	store.RegisterRetiredTable(shelfNumberCountsTable)
	store.RegisterRetiredTable(shelfNumberFill)

	store.RegisterAfter(shelfNumberCountsRetired, "pluginitems", shelfProjectionBackfill)
	store.Register(shelfNumberCountsRetired, 1, "")
	store.RegisterSQLiteApply(shelfNumberCountsRetired, 1, retireShelfNumberCountsSQLite)
	// Without this mark an older beta that opens the database takes the counts for not yet
	// filled, and reads the blocks as well.
	const unfilled = `
DELETE FROM schema_migrations WHERE component='` + shelfProjectionBackfill + `' AND version=3;
DELETE FROM schema_migration_progress WHERE component='` + shelfProjectionBackfill + `' AND version=3;`
	// Each of these keeps everybody from the counts, beside servers that still answer, so
	// a database that has no copy, from 0.4.1, is only asked.
	store.RegisterDialect(shelfNumberCountsRetired, 1, store.Postgres, `
DO $$ BEGIN
IF EXISTS (SELECT 1 FROM information_schema.columns WHERE table_schema=current_schema() AND table_name='plugin_facet_number_count' AND column_name='shelf_prefix_counted') THEN
 DROP TRIGGER IF EXISTS plugin_facet_number_count_shelf_prefix_add ON plugin_facet_number_count;
 DROP TRIGGER IF EXISTS plugin_facet_number_count_shelf_prefix_change ON plugin_facet_number_count;
 DROP TRIGGER IF EXISTS plugin_facet_number_count_shelf_prefix_remove ON plugin_facet_number_count;
 DROP TRIGGER IF EXISTS plugin_facet_number_count_shelf_prefix_mark ON plugin_facet_number_count;
 DROP TRIGGER IF EXISTS plugin_facet_number_count_shelf_prefix_sync ON plugin_facet_number_count;
 DROP FUNCTION IF EXISTS plugin_facet_number_count_shelf_prefix_add();
 DROP FUNCTION IF EXISTS plugin_facet_number_count_shelf_prefix_change();
 DROP FUNCTION IF EXISTS plugin_facet_number_count_shelf_prefix_remove();
 DROP FUNCTION IF EXISTS plugin_facet_number_count_shelf_prefix_mark();
 DROP FUNCTION IF EXISTS plugin_facet_number_count_shelf_prefix_sync();
 ALTER TABLE plugin_facet_number_count DROP COLUMN shelf_prefix_counted;
END IF; END $$;
DROP TABLE IF EXISTS `+shelfNumberCountsTable+`;`+unfilled)
}

// retireShelfNumberCountsSQLite ends the counts at once; online work drops the table.
func retireShelfNumberCountsSQLite(ctx context.Context, tx *sql.Tx) error {
	for _, suffix := range []string{"add", "change", "remove"} {
		if _, err := tx.ExecContext(ctx, `DROP TRIGGER IF EXISTS plugin_facet_number_count_shelf_prefix_`+suffix); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS `+shelfNumberFill); err != nil {
		return err
	}
	if _, err := store.RetireSQLiteTable(ctx, tx, shelfNumberCountsTable); err != nil {
		return err
	}
	return store.ForgetMigration(ctx, tx, shelfProjectionBackfill, 3)
}
