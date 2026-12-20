package collections

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/store"
)

func collectionSearchName(spec string) string {
	return "CASE WHEN json_valid(" + spec + ") THEN COALESCE(json_extract(" + spec + ", '$.name'),'') ELSE '' END"
}

// Non-ASCII and control characters can tokenize differently in Go and
// SQLite. Keep them in an indexed fallback where the Go scorer decides.
func collectionSearchNonASCII(spec string) string {
	name := "(" + collectionSearchName(spec) + ")"
	return "(" + name + " GLOB '*[^ -~]*' OR instr(" + name + ",char(0))>0)"
}

func rebuildCollectionNameIndex() string {
	return `INSERT INTO collections_search_ascii(rowid,name)
 SELECT id,` + collectionSearchName("spec_json") + ` FROM collections_specs WHERE NOT ` + collectionSearchNonASCII("spec_json") + `;`
}

func init() {
	const component = "collections_search_names"
	store.RegisterAfter(component, "collections")
	store.RegisterDialect(component, 1, store.SQLite, `
CREATE VIRTUAL TABLE collections_search_ascii USING fts5(name, prefix='1', detail=none, columnsize=0);
CREATE INDEX collections_search_other ON collections_specs(id) WHERE `+collectionSearchNonASCII("spec_json")+`;
`+rebuildCollectionNameIndex()+`
CREATE TRIGGER collections_search_insert AFTER INSERT ON collections_specs
BEGIN
 DELETE FROM collections_search_ascii WHERE rowid=new.id;
 INSERT INTO collections_search_ascii(rowid,name)
  SELECT new.id,`+collectionSearchName("new.spec_json")+` WHERE NOT `+collectionSearchNonASCII("new.spec_json")+`;
END;
CREATE TRIGGER collections_search_delete AFTER DELETE ON collections_specs BEGIN
 DELETE FROM collections_search_ascii WHERE rowid=old.id;
END;
CREATE TRIGGER collections_search_update AFTER UPDATE OF id,spec_json ON collections_specs
WHEN new.id IS NOT old.id OR `+collectionSearchName("new.spec_json")+` IS NOT `+collectionSearchName("old.spec_json")+` BEGIN
 DELETE FROM collections_search_ascii WHERE rowid=old.id;
 INSERT INTO collections_search_ascii(rowid,name)
  SELECT new.id,`+collectionSearchName("new.spec_json")+` WHERE NOT `+collectionSearchNonASCII("new.spec_json")+`;
END;
`)
	store.RegisterRestore(component, func(ctx context.Context, _ *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		if store.RestoreDialect(ctx) != store.SQLite {
			return nil, nil
		}
		return func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, "DELETE FROM collections_search_ascii;"+rebuildCollectionNameIndex())
			return err
		}, nil
	})
}
