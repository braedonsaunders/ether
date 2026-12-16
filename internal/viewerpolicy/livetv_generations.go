package viewerpolicy

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("viewer_policy", 13, "SELECT 1;")
	store.RegisterSQLiteApply("viewer_policy", 13, func(ctx context.Context, tx *sql.Tx) error {
		var exists int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='livetv_guide_generations'`).Scan(&exists); err != nil || exists == 0 {
			return err
		}
		for _, table := range []string{"livetv_programmes", "livetv_guide_channels"} {
			for _, event := range []string{"INSERT", "UPDATE", "DELETE"} {
				row := "NEW"
				if event == "DELETE" {
					row = "OLD"
				}
				name := "viewer_policy_" + table + "_" + strings.ToLower(event)
				_, err := tx.ExecContext(ctx, fmt.Sprintf(`
DROP TRIGGER IF EXISTS %[1]s;
CREATE TRIGGER %[1]s AFTER %[2]s ON %[3]s
WHEN COALESCE((SELECT active FROM livetv_guide_generations WHERE storage_id=%[4]s.source_id), 1)=1
BEGIN UPDATE viewer_policy_epoch SET generation=generation+1 WHERE id=1; END;
`, name, event, table, row))
				if err != nil {
					return err
				}
			}
		}
		_, err := tx.ExecContext(ctx, `
CREATE TRIGGER viewer_policy_livetv_guide_publish AFTER UPDATE OF active ON livetv_guide_generations
WHEN new.active<>old.active
BEGIN UPDATE viewer_policy_epoch SET generation=generation+1 WHERE id=1; END;`)
		return err
	})
}
