package transcode

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
	"github.com/google/uuid"
)

func init() {
	store.Register("transcode", 6, "")
	store.RegisterSQLiteApply("transcode", 6, func(ctx context.Context, tx *sql.Tx) error {
		return upgradeCapabilityKeys(ctx, tx, "-rowid", "CAST(rowid AS TEXT)", "rowid=CAST(? AS BIGINT)", false)
	})
	store.RegisterPostgresApply("transcode", 6, func(ctx context.Context, tx *sql.Tx) error {
		return upgradeCapabilityKeys(ctx, tx, "CAST(age(xmin) AS BIGINT)", "CAST(ctid AS TEXT)", "ctid=CAST(? AS tid)", true)
	})
}

// Legacy rows have no measurement timestamp. Visit SQLite rows in reverse
// insertion order and PostgreSQL rows in reverse transaction order, using the
// physical location to break ties. A previously adopted result takes priority.
func upgradeCapabilityKeys(ctx context.Context, tx *sql.Tx, order, locator, locate string, postgres bool) error {
	for _, table := range []struct{ name, scope, columns string }{
		{"transcode_decode_caps", "source", "supported, reason, retry_at, attempts"},
		{"transcode_tone_speed", "device_scope", `source_range, encoder, ten_bit, full_range, input_height, output_height, fps,
			gpu_method, cpu_factor, gpu_factor, software_decode, hardware_scale`},
	} {
		read := fmt.Sprintf(`SELECT scope, recency, locator FROM (
			SELECT %s AS scope, %s AS recency, %s AS locator FROM %s WHERE %s LIKE '[4,%%'
		) AS legacy WHERE (recency, locator) > (?, ?) ORDER BY recency, locator LIMIT 128`,
			table.scope, order, locator, table.name, table.scope)
		copyRow := fmt.Sprintf(`INSERT INTO %s (build, %s, %s)
			SELECT build, ?, %s FROM %s WHERE %s ON CONFLICT DO NOTHING`,
			table.name, table.scope, table.columns, table.columns, table.name, locate)
		deleteRow := fmt.Sprintf("DELETE FROM %s WHERE %s", table.name, locate)
		type legacyRow struct {
			scope, locator string
			recency        int64
		}
		cursor := legacyRow{recency: -1 << 63}
		for {
			rows, err := tx.QueryContext(ctx, read, cursor.recency, cursor.locator)
			if err != nil {
				return err
			}
			var batch []legacyRow
			for rows.Next() {
				var row legacyRow
				if err := rows.Scan(&row.scope, &row.recency, &row.locator); err != nil {
					rows.Close()
					return err
				}
				batch = append(batch, row)
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
			if len(batch) == 0 {
				break
			}
			if postgres {
				keys := make([]capabilityUpgradeRow, 0, len(batch))
				for _, row := range batch {
					if key, ok := stableLegacyCapabilityKey(row.scope); ok {
						keys = append(keys, capabilityUpgradeRow{row.locator, key, len(keys)})
					}
				}
				if err := upgradePostgresCapabilityBatch(ctx, tx, table.name, table.scope, table.columns, keys); err != nil {
					return err
				}
				cursor = batch[len(batch)-1]
				continue
			}
			for _, row := range batch {
				key, ok := stableLegacyCapabilityKey(row.scope)
				if !ok {
					continue
				}
				if _, err := tx.ExecContext(ctx, copyRow, key, row.locator); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, deleteRow, row.locator); err != nil {
					return err
				}
			}
			cursor = batch[len(batch)-1]
		}
	}
	return nil
}

type capabilityUpgradeRow struct {
	Locator string `json:"locator"`
	Key     string `json:"stable_key"`
	Order   int    `json:"ordinal"`
}

func upgradePostgresCapabilityBatch(ctx context.Context, tx *sql.Tx, table, scope, columns string, keys []capabilityUpgradeRow) error {
	if len(keys) == 0 {
		return nil
	}
	data, err := json.Marshal(keys)
	if err != nil {
		return err
	}
	// The ORDER BY preserves the old first-writer precedence when several
	// legacy scopes map to the same key. A previously adopted result wins.
	query := fmt.Sprintf(`WITH mapping AS (
	SELECT * FROM jsonb_to_recordset(CAST(? AS JSONB)) AS m(locator TEXT,stable_key TEXT,ordinal INTEGER)
), moved AS (
	DELETE FROM %s t USING mapping m WHERE t.ctid=CAST(m.locator AS tid)
	RETURNING build, m.stable_key, m.ordinal, %s
)
INSERT INTO %s(build, %s, %s)
SELECT build, stable_key, %s FROM moved ORDER BY ordinal ON CONFLICT DO NOTHING`,
		table, columns, table, scope, columns, columns)
	_, err = tx.ExecContext(ctx, query, string(data))
	return err
}

func stableLegacyCapabilityKey(source string) (string, bool) {
	// Version 4 used the same benchmark and encoded its scope as
	// [version, node, hostname, release, device identity, operation, ...].
	var legacy []any
	if json.Unmarshal([]byte(source), &legacy) != nil || len(legacy) < 13 || legacy[0] != float64(4) {
		return "", false
	}
	identity, ok := legacy[4].(string)
	if !ok {
		return "", false
	}
	if legacy[7] == string(AccelVAAPI) || legacy[7] == string(AccelQSV) {
		if last := strings.LastIndexByte(identity, ':'); last >= 0 {
			fingerprint, boot := identity[:last], identity[last+1:]
			if _, err := uuid.Parse(boot); err == nil || boot == "" {
				identity = fingerprint
			}
		}
	}
	key, err := json.Marshal(append([]any{capabilityKeyFormat, 4, legacy[1], identity}, legacy[5:]...))
	return string(key), err == nil
}
