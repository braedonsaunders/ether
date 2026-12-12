package app

import (
	"database/sql"
	"fmt"
	"sort"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

// These versions identify the announced candidate, not the frozen delivered
// fixture. Keep the latter at 9503; every transition is applied by the binary.
var prismCandidateMigrations = map[string]int{
	"sessions":                   14,
	"sessions_samples":           1,
	"viewer_policy":              11,
	"collections":                31,
	"collections_addon_imports":  3,
	"collections_personal_reads": 1,
	"personalize":                15,
	"resolver":                   18,
	"availability":               7,
	"availability_gate":          4,
	"newznab":                    10,
	"newznab_limits":             2,
	"newznab_usage":              2,
	"capability_tickets":         1,
	"capability_headers":         3,
	"frontend_image_grants":      8,
	"frontend_tickets":           3,
	"experience_receipts":        5,
	"handle_reservations":        2,
	"plexwatch":                  8,
	"state_plexwatch":            6,
	"watchsend":                  2,
	"plexmeta":                   3,
	"invites":                    3,
	"onair":                      6,
	"pluginitems":                51,
	"plugins_catalogue":          3,
	"problems":                   5,
}

func assertPrismCandidateBoundary(t *testing.T) {
	t.Helper()
	known := store.KnownMigrations()
	for component, version := range prismCandidateMigrations {
		if known[component] != version {
			t.Fatalf("candidate %s/%d missing: got %d", component, version, known[component])
		}
	}
}

func TestPrismUpgradeCandidateMigrationFailures(t *testing.T) {
	assertPrismCandidateBoundary(t)
	components := make([]string, 0, len(prismCandidateMigrations))
	for component := range prismCandidateMigrations {
		components = append(components, component)
	}
	sort.Strings(components)
	for _, dialect := range []store.Dialect{store.SQLite, store.Postgres} {
		for _, component := range components {
			first := prismCandidateMigrations[component]
			if component == "viewer_policy" {
				first = 1
			}
			if component == "availability" {
				first = 5
			}
			if component == "collections" {
				first = 19
			}
			if component == "newznab" {
				first = 9
			}
			if component == "personalize" {
				first = 11
			}
			for version := first; version <= prismCandidateMigrations[component]; version++ {
				t.Run(fmt.Sprintf("%s/%s/%d", dialect, component, version), func(t *testing.T) {
					// SQLite cases use private databases. PostgreSQL migrations
					// can install extensions shared by the database.
					if dialect == store.SQLite {
						t.Parallel()
					}
					verifyPrismMigrationFailure(t, dialect, component, version)
				})
			}
		}
	}
}

func assertPrismCandidateArtifacts(t *testing.T, db *sql.DB) {
	t.Helper()
	assertUpgradeInventory(t, db)
	var generation, used int64
	if err := db.QueryRow(`SELECT generation FROM viewer_policy_epoch WHERE id=1`).Scan(&generation); err != nil || generation < 1 {
		t.Fatalf("policy singleton generation %d: %v", generation, err)
	}
	if err := db.QueryRow(`SELECT used FROM sessions_lazy_capacity WHERE id=1`).Scan(&used); err != nil || used < 0 {
		t.Fatalf("lazy capacity singleton %d: %v", used, err)
	}
	var collectionOrder string
	if err := db.QueryRow(`SELECT v FROM collections_meta WHERE k='tab_order'`).Scan(&collectionOrder); err != nil || collectionOrder != "existing" {
		t.Fatalf("default collection order %q: %v", collectionOrder, err)
	}
	for _, query := range []string{
		`SELECT generation FROM viewer_policy_epoch WHERE id=1`,
		`SELECT used FROM sessions_lazy_capacity WHERE id=1`,
		`SELECT viewer_id,used FROM sessions_lazy_viewer_capacity`,
		`SELECT session_id,installation_id,sequence,fingerprint FROM sessions_sample_receipts`,
		`SELECT namespace,digest,purpose FROM capability_claims`,
		`SELECT namespace,digest,purpose,source_hash,device FROM capability_tickets`,
		`SELECT policy_digest FROM availability_releases`,
		`SELECT policy_digest FROM availability_feed_items`,
		`SELECT last_new_at FROM availability_feeds`,
		`SELECT feed_hits FROM newznab_budget`,
		`SELECT endpoint FROM newznab_api_limits`,
		`SELECT at,kind,background,count FROM newznab_request_usage`,
		`SELECT user_id,spec_id FROM collections_console_favorites`,
		`SELECT app_position FROM collections_specs`,
	} {
		rows, err := db.Query(query)
		if err != nil {
			t.Fatalf("candidate artifact %s: %v", query, err)
		}
		rows.Close()
	}
	dialect := store.DialectOf(db)
	for _, table := range []string{"frontend_image_grants", "frontend_tickets", "handle_reservations", "experience_receipt_actions"} {
		if upgradeTableExists(t, db, dialect, table) {
			t.Errorf("retired table %s remains", table)
		}
	}
	for table := range upgradeDroppedTables {
		if upgradeTableExists(t, db, dialect, table) {
			t.Errorf("retired table %s remains", table)
		}
	}
}
