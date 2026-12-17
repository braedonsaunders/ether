package store

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/atomicfile"
)

// SQLiteAddition is a newly created object, never a replacement or an
// IF NOT EXISTS object that could have belonged to the previous version.
type SQLiteAddition struct{ undo string }

func AddedTable(name string) SQLiteAddition {
	return SQLiteAddition{"DROP TABLE " + quoteIdent(name)}
}

func AddedIndex(name string) SQLiteAddition {
	return SQLiteAddition{"DROP INDEX " + quoteIdent(name)}
}

func AddedTrigger(name string) SQLiteAddition {
	return SQLiteAddition{"DROP TRIGGER " + quoteIdent(name)}
}

func AddedColumn(table, column string) SQLiteAddition {
	return SQLiteAddition{"ALTER TABLE " + quoteIdent(table) + " DROP COLUMN " + quoteIdent(column)}
}

// RegisterSQLiteAdditions explicitly certifies that the previous binary
// can still read and write the new schema. List objects in creation order.
// Writes must be confined to new objects. An empty list certifies a SQLite
// no-op. Never infer compatibility from DDL or apply this to a custom hook.
func RegisterSQLiteAdditions(component string, version int, objects ...SQLiteAddition) {
	regMu.Lock()
	defer regMu.Unlock()
	for i := range migrations {
		m := &migrations[i]
		if m.component != component || m.version != version || !m.registered {
			continue
		}
		if m.additions != nil {
			panic("store: duplicate SQLite additions declaration")
		}
		m.additions = make([]SQLiteAddition, len(objects))
		copy(m.additions, objects)
		return
	}
	panic("store: declare SQLite additions after Register")
}

const (
	additiveSuffix  = ".pre-migrate.additive"
	additivePending = "additive migration\n"
)

// The marker is an offline script, never executed automatically. A ledger
// guard precedes every DROP, so sqlite3 -bail refuses an incomplete upgrade
// or an already reverted batch. Each step's ledger entry is removed in the
// same transaction as its objects, allowing the next upgrade to replay it.
func additiveRollback(ms []migration, expected int) string {
	var b strings.Builder
	b.WriteString("-- Stop all Ether writers. Inspect before using sqlite3 -bail.\nBEGIN IMMEDIATE;\n")
	b.WriteString("CREATE TEMP TABLE ether_rollback_guard (applied INTEGER CHECK (applied=1));\n")
	fmt.Fprintf(&b, "INSERT OR ROLLBACK INTO ether_rollback_guard SELECT count(*)=%d FROM schema_migrations;\n", expected)
	for _, m := range ms {
		if m.additions == nil || m.sqliteApply != nil {
			return ""
		}
		fmt.Fprintf(&b, "INSERT OR ROLLBACK INTO ether_rollback_guard SELECT count(*) FROM schema_migrations WHERE %s;\n", ledgerPredicate(m))
	}
	for i := len(ms) - 1; i >= 0; i-- {
		m := ms[i]
		fmt.Fprintf(&b, "-- %s/%d\n", m.component, m.version)
		for j := len(m.additions) - 1; j >= 0; j-- {
			if m.additions[j].undo == "" {
				return ""
			}
			b.WriteString(m.additions[j].undo + ";\n")
		}
		fmt.Fprintf(&b, "DELETE FROM schema_migrations WHERE %s;\n", ledgerPredicate(m))
	}
	b.WriteString("DROP TABLE temp.ether_rollback_guard;\nCOMMIT;\n")
	return b.String()
}

func ledgerPredicate(m migration) string {
	return fmt.Sprintf("component='%s' AND version=%d", strings.ReplaceAll(m.component, "'", "''"), m.version)
}

// Separate batches keep a failed upgrade's original companion files intact
// across retries. Publish the script last, after all files are durable.
func saveAdditiveRollback(path, script string, ms []migration, expected int, files []SnapshotFile) (err error) {
	root := path + additiveSuffix
	if err := os.Mkdir(root, 0700); err != nil && !os.IsExist(err) {
		return err
	}
	if st, err := os.Lstat(root); err != nil || !st.IsDir() {
		return fmt.Errorf("invalid additive recovery directory %q", root)
	}
	dir, err := os.MkdirTemp(root, time.Now().UTC().Format("20060102T150405.000000000Z-"))
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(dir)
		}
	}()
	if len(files) != 0 {
		if err := os.Mkdir(filepath.Join(dir, "files"), 0700); err != nil {
			return err
		}
		for _, file := range files {
			if err := atomicfile.Write(filepath.Join(dir, "files", file.Name), file.Data, 0600); err != nil {
				return err
			}
		}
	}
	// An interrupted upgrade may have committed only a prefix. Supply
	// individually guarded steps in reverse order for that case.
	if len(ms) > 1 {
		for i := range ms {
			step := additiveRollback(ms[i:i+1], expected-len(ms)+i+1)
			name := fmt.Sprintf("undo-%04d.sql", len(ms)-i)
			if err := atomicfile.Write(filepath.Join(dir, name), []byte(step), 0600); err != nil {
				return err
			}
		}
	}
	if err := atomicfile.Write(filepath.Join(dir, "rollback.sql"), []byte(script), 0600); err != nil {
		return err
	}
	if err := atomicfile.SyncDir(root); err != nil {
		return err
	}
	if err := atomicfile.Write(path+PreMigrateSuffix+preMigrateIncomplete, []byte(additivePending), 0600); err != nil {
		return err
	}
	storeLog().Info("store: recorded additive SQLite rollback", "path", dir)
	return nil
}

func sweepAdditiveRollbacks(path string, now time.Time) {
	root := path + additiveSuffix
	if st, err := os.Lstat(root); err != nil || !st.IsDir() {
		return
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, entry := range entries {
		const stamp = "20060102T150405.000000000Z-"
		if !entry.IsDir() || len(entry.Name()) <= len(stamp) {
			continue
		}
		if _, err := time.Parse(stamp, entry.Name()[:len(stamp)]); err != nil {
			continue
		}
		dir := filepath.Join(root, entry.Name())
		st, err := os.Stat(filepath.Join(dir, "rollback.sql"))
		if err == nil && now.Sub(st.ModTime()) > PreMigrateMaxAge {
			_ = os.RemoveAll(dir)
		}
	}
	_ = os.Remove(root) // only succeeds when empty
}
