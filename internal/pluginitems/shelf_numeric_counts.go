package pluginitems

import "github.com/braedonsaunders/ether/internal/store"

// Betas of 0.4.2 kept a count for every range of digits of every number a plugin's items
// have (plugin_shelf_number_prefix_count): ten rows for each number, 125 MB for 117,000
// items. The blocks of plugin_facet_number_block answer the same question, how many items
// lie between two numbers, in a fifth of a millisecond for 105,000 numbers
// (facetNumberTally.rangeCounts).
func init() {
	store.RegisterRetired(store.Retired{
		Tables: []string{"plugin_shelf_number_prefix_count", "plugin_shelf_number_prefix_fill"},
		Steps:  []string{"pluginitems/82", "pluginitems/86", shelfProjectionBackfill + "/3"},
		Heirs:  []string{"pluginitems"},
		Postgres: `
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
ALTER TABLE plugin_facet_number_count DROP COLUMN IF EXISTS shelf_prefix_counted;`,
	})
}
