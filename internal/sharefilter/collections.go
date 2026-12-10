package sharefilter

import (
	"context"
	"database/sql"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

// OwnerCollectionsAvailable allows the catalogue and safety service to run
// in binaries that omit the collections module.
func OwnerCollectionsAvailable(ctx context.Context, db *sql.DB) (bool, error) {
	var available bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM schema_migrations WHERE component='collections' AND version=3
	)`).Scan(&available)
	return available, err
}

// OwnerCollectionMatchSQL matches only shared members of collections
// created by the owner. keySQL is a trusted SQL expression for a movie or show.
func OwnerCollectionMatchSQL(d store.Dialect, keySQL string, labels []string) (string, []any) {
	name := "json_extract(cs.spec_json, '$.name')"
	if d == store.Postgres {
		name = "(cs.spec_json::jsonb->>'name')"
	}
	match, args := collectionMatchSQL(d, name, labels)
	return `EXISTS (
		SELECT 1 FROM collections_members cm JOIN collections_specs cs ON cs.id=cm.spec_id
		WHERE cm.key=` + keySQL + ` AND cm.shared=1
		AND cs.owner_user_id=0 AND cs.builtin=0 AND ` + match + ")", args
}

func collectionMatchSQL(d store.Dialect, name string, labels []string) (string, []any) {
	folded := make([]string, len(labels))
	for i, label := range labels {
		folded[i] = strings.ToLower(strings.TrimSpace(label))
	}
	return store.FoldInSQL(d, "TRIM("+name+")", folded)
}

// CollectionLabelPredicateSQL preserves matching against TMDB collection names
// and adds owner collection membership when keySQL is available.
func CollectionLabelPredicateSQL(d store.Dialect, name, keySQL string, labels []string, deny bool) (string, []any) {
	match, args := collectionMatchSQL(d, name, labels)
	if deny {
		match = "NOT (" + match + ")"
	}
	predicate := "(TRIM(" + name + ")='' OR " + match + ")"
	if keySQL == "" {
		return predicate, args
	}
	ownerMatch, ownerArgs := OwnerCollectionMatchSQL(d, keySQL, labels)
	if deny {
		return "(" + predicate + " AND NOT " + ownerMatch + ")", append(args, ownerArgs...)
	}
	return "(" + predicate + " OR " + ownerMatch + ")", append(args, ownerArgs...)
}
