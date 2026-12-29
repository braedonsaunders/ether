package vault

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

// An NZB of the old cache came from outside as well.
func TestMigratedNZBHasNoHints(t *testing.T) {
	dir := t.TempDir()
	doc := `<nzb><head><meta type="ether-member">{"name":"b.mkv","files":[0]}</meta></head><file subject="a.mkv" poster="p"><groups><group>g</group></groups><segments><segment bytes="5" number="1">a@x</segment></segments></file></nzb>`
	if err := os.WriteFile(filepath.Join(dir, "old.nzb"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	v, err := Open(t.Context(), Options{Dir: t.TempDir(), DB: store.OpenTest(t)})
	if err != nil {
		t.Fatal(err)
	}
	if err := v.(Migrator).MigrateDir(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
	key, found, err := v.ByAlias(t.Context(), LegacyAliasIndexer, "old")
	if err != nil || !found {
		t.Fatal(found, err)
	}
	if rec, err := v.Get(t.Context(), key); err != nil || len(rec.NZB.Files) != 1 || len(rec.NZB.Meta) != 0 {
		t.Errorf("%+v, %v", rec, err)
	}
}
