package store

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"
)

type deferPostgresIndexesKey struct{}

type upgradeIndex struct {
	name       string
	definition string
	replace    bool
	optional   bool
}

var upgradeIndexDDL = regexp.MustCompile(`(?is)^CREATE INDEX (IF NOT EXISTS )?([a-z_][a-z_0-9]*)\s+ON\s+(.+)$`)
var dropUpgradeIndexDDL = regexp.MustCompile(`(?i)^DROP INDEX IF EXISTS ([a-z_][a-z_0-9]*)$`)

// These migrations contain only optional query indexes. PostgreSQL never
// pins them by name, and subsequent schema migrations work without them.
func deferredPostgresIndexes(m migration) []upgradeIndex {
	switch m.component {
	case "catalog":
		if m.version != 109 {
			return nil
		}
	case "catalog_client_sort", "catalog_scoped_search", "catalog_latest_movie", "catalog_discovery_episode_seek", "catalog_person_credit_order", "catalog_search_identity", "state_completed_home_window":
		if m.version != 1 {
			return nil
		}
	case "catalog_union_added_order", "plugin_library_browse_order":
		if m.version != 1 && m.version != 2 {
			return nil
		}
	case "localmedia":
		if m.version != 36 {
			return nil
		}
	case "pluginitems":
		if m.version != 77 && m.version != 80 {
			return nil
		}
	case "stats":
		if m.version != 39 {
			return nil
		}
	default:
		return nil
	}
	if m.pgApply != nil {
		return nil
	}
	var indexes []upgradeIndex
	replacements := make(map[string]bool)
	for _, statement := range strings.Split(m.sqlFor(Postgres), ";") {
		statement = strings.TrimSpace(statement)
		if statement == "" {
			continue
		}
		if drop := dropUpgradeIndexDDL.FindStringSubmatch(statement); drop != nil {
			replacements[drop[1]] = true
			continue
		}
		match := upgradeIndexDDL.FindStringSubmatch(statement)
		if match == nil {
			return nil
		}
		indexes = append(indexes, upgradeIndex{
			name: match[2], definition: match[3], replace: replacements[match[2]], optional: match[1] != "",
		})
		delete(replacements, match[2])
	}
	if len(replacements) != 0 {
		return nil
	}
	return indexes
}

// RunDeferredPostgresIndexes builds indexes after readiness. Temporary names
// allow a previous binary to apply the original migration after interruption.
// Only the short final rename transaction records the migration as applied.
func RunDeferredPostgresIndexes(ctx context.Context, primary *sql.DB, gate MigrationGate, log *slog.Logger) {
	db := BackgroundDB(primary)
	for _, m := range pendingFor(ctx) {
		indexes := deferredPostgresIndexes(m)
		if len(indexes) == 0 {
			continue
		}
		for ctx.Err() == nil {
			var applied bool
			err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE component=? AND version=?)`,
				m.component, m.version).Scan(&applied)
			if err == nil && applied {
				break
			}
			if err == nil {
				var finished bool
				finished, err = TryPostgresIndexBuild(ctx, db, func(conn *sql.Conn) error {
					return finishDeferredPostgresIndexes(ctx, conn, gate, m, indexes)
				})
				if finished {
					break
				}
			}
			if err != nil && ctx.Err() == nil {
				log.Warn("store: deferred PostgreSQL indexes will retry", "component", m.component, "version", m.version, "err", err)
			}
			timer := time.NewTimer(15 * time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}
}

func finishDeferredPostgresIndexes(ctx context.Context, conn *sql.Conn, gate MigrationGate, m migration, indexes []upgradeIndex) error {
	var applied bool
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE component=? AND version=?)`,
		m.component, m.version).Scan(&applied); err != nil || applied {
		return err
	}
	if gate != nil {
		if err := gate(ctx, conn, []string{fmt.Sprintf("%s/%d", m.component, m.version)}); err != nil {
			return err
		}
	}
	var built []upgradeIndex
	for _, index := range indexes {
		if index.optional {
			valid, err := PostgresIndexValid(ctx, conn, index.name)
			if err != nil {
				return err
			}
			if valid {
				continue
			}
		}
		if err := BuildPostgresIndex(ctx, conn, upgradeIndexName(index.name), index.definition); err != nil {
			return err
		}
		built = append(built, index)
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, index := range built {
		if index.replace || index.optional {
			if _, err := tx.ExecContext(ctx, "DROP INDEX IF EXISTS "+index.name); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, "ALTER INDEX "+upgradeIndexName(index.name)+" RENAME TO "+index.name); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(component,version) VALUES(?,?)`, m.component, m.version); err != nil {
		return err
	}
	return tx.Commit()
}

func upgradeIndexName(name string) string {
	return fmt.Sprintf("ether_upgrade_%016x", uint64(LockHash(name)))
}
