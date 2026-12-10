package viewerpolicy

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/store"
)

// Owner tags (catalog_owner_tags) decide visibility for viewers whose
// safety policy allows only some tags or excludes some, for library rules
// on the tag field and for plex.tv share labels. The owner edits them by
// hand, so every change advances the epoch: a home page or a fenced
// snapshot built before the edit must not keep showing a title the edit
// hid. Their triggers live in their own component so the pinned
// viewer_policy migration versions stay as released.
func init() {
	store.RegisterAfter("viewer_policy_tags", "viewer_policy", "catalog")
	store.Register("viewer_policy_tags", 1, "SELECT 1;")
	store.RegisterSQLiteApply("viewer_policy_tags", 1, func(ctx context.Context, tx *sql.Tx) error {
		for _, table := range []string{"catalog_owner_tags", "viewer_policy_epoch"} {
			var n int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&n); err != nil {
				return err
			}
			if n == 0 {
				return nil // partial binaries without the catalogue or the epoch
			}
		}
		_, err := tx.ExecContext(ctx, `DROP TRIGGER IF EXISTS viewer_policy_catalog_owner_tags_insert;
DROP TRIGGER IF EXISTS viewer_policy_catalog_owner_tags_update;
DROP TRIGGER IF EXISTS viewer_policy_catalog_owner_tags_delete;
CREATE TRIGGER viewer_policy_catalog_owner_tags_insert AFTER INSERT ON catalog_owner_tags BEGIN `+sqliteBump+` END;
CREATE TRIGGER viewer_policy_catalog_owner_tags_update AFTER UPDATE ON catalog_owner_tags WHEN old.key IS NOT new.key OR old.tag IS NOT new.tag BEGIN `+sqliteBump+` END;
CREATE TRIGGER viewer_policy_catalog_owner_tags_delete AFTER DELETE ON catalog_owner_tags BEGIN `+sqliteBump+` END;`)
		return err
	})
	store.RegisterDialect("viewer_policy_tags", 1, store.Postgres, `DO $do$ BEGIN IF to_regclass('catalog_owner_tags') IS NOT NULL AND to_regclass('viewer_policy_epoch') IS NOT NULL THEN
 EXECUTE 'DROP TRIGGER IF EXISTS viewer_policy_catalog_owner_tags ON catalog_owner_tags';
 EXECUTE 'CREATE TRIGGER viewer_policy_catalog_owner_tags AFTER INSERT OR UPDATE OR DELETE ON catalog_owner_tags FOR EACH ROW EXECUTE FUNCTION viewer_policy_bump()';
END IF; END $do$;`)
}
