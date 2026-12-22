package backup

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestUpgradeCopyInventoryAndDeletion(t *testing.T) {
	dir := t.TempDir()
	s := New(nil, filepath.Join(dir, "config.json"), filepath.Join(dir, "backups"), 1)
	h, cfg := backupAPI(t, s, true)
	defer cfg.Close()
	const path = "/upgrade-copies"
	const legacy = "ether-backup-2026-12-14-pre-0.4.1-beta.4.db"
	const other = "ether-backup-2026-12-15-pre-beta-tag.db"
	const marker = upgradeDBName + ".incomplete"
	files := upgradeDBName + store.PreMigrateFilesSuffix
	if err := os.Mkdir(filepath.Join(dir, files), 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(name, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("ether.db", "live")
	write(upgradeDBName, "rollback")
	write(filepath.Join(files, "config.json"), "config")
	write(filepath.Join(files, config.CredentialKeyFile), "key")
	write(marker, "awaiting full integrity check\n")
	write("ether-backup-2026-12-15-pre-beta-tag.tar.gz", "archive")
	for name, values := range map[string]string{
		legacy: `('auth',1),('catalog',1),('state',1)`,
		other:  `('unrelated',1)`,
	} {
		db, err := sql.Open("sqlite", filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		_, err = db.Exec(`CREATE TABLE schema_migrations(component TEXT,version INT); INSERT INTO schema_migrations VALUES ` + values)
		if closeErr := db.Close(); err != nil || closeErr != nil {
			t.Fatalf("write %s: %v, close: %v", name, err, closeErr)
		}
	}
	if w := (call{method: "GET", path: path}).do(h); w.Code == http.StatusOK {
		t.Fatal("unauthenticated caller could list copies")
	}
	list := func() map[string]upgradeCopy {
		t.Helper()
		w := (call{method: "GET", path: path, owner: true}).do(h)
		var body struct{ Copies []upgradeCopy }
		if err := json.Unmarshal(w.Body.Bytes(), &body); w.Code != http.StatusOK || err != nil {
			t.Fatalf("list copies: %d %s, %v", w.Code, w.Body, err)
		}
		copies := map[string]upgradeCopy{}
		for _, c := range body.Copies {
			copies[c.ID] = c
		}
		return copies
	}
	remove := func(name string, status int) {
		t.Helper()
		w := (call{method: "DELETE", path: path + "/" + name, owner: true}).do(h)
		if w.Code != status {
			t.Fatalf("delete %s: got %d %s, want %d", name, w.Code, w.Body, status)
		}
	}
	copies := list()
	if c := copies[upgradeDBName]; len(copies) != 2 || !c.Protected || c.Kind != "pre_migrate" || c.SizeBytes != 17 {
		t.Fatalf("expected protected copy with both companion sizes: %+v", copies)
	}
	if c := copies[legacy]; c.Kind != "legacy" || c.Protected || c.SizeBytes == 0 {
		t.Fatalf("expected recognized Ether copy: %+v", c)
	}
	remove(upgradeDBName, http.StatusConflict)
	remove(other, http.StatusNotFound)
	remove("ether.db", http.StatusNotFound)
	write(legacy+"-wal", "active")
	if c := list()[legacy]; !c.Protected {
		t.Fatalf("copy with an active journal should be protected: %+v", c)
	}
	remove(legacy, http.StatusConflict)
	for _, name := range []string{marker, legacy + "-wal"} {
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	remove(upgradeDBName, http.StatusNoContent)
	remove(legacy, http.StatusNoContent)
	if copies := list(); len(copies) != 0 {
		t.Fatalf("unexpected remaining copies: %+v", copies)
	}
	if _, err := os.Stat(filepath.Join(dir, files)); !os.IsNotExist(err) {
		t.Fatalf("companion directory still exists: %v", err)
	}
	for _, name := range []string{"ether.db", other, "ether-backup-2026-12-15-pre-beta-tag.tar.gz"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("unrelated %s was affected: %v", name, err)
		}
	}
}
