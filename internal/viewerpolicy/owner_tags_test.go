package viewerpolicy_test

import (
	"context"
	"testing"

	_ "github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/viewerpolicy"
)

// Owner tags decide what tag-restricted viewers see, so each tag write
// advances the policy epoch that fences home pages and snapshots.
func TestOwnerTagWritesAdvanceEpoch(t *testing.T) {
	db := store.OpenTest(t)
	ctx := context.Background()
	before, err := viewerpolicy.Read(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	key := int64(core.MovieKey(1))
	for _, query := range []string{
		`INSERT INTO catalog_owner_tags(key,tag) VALUES(?,'kids')`,
		`UPDATE catalog_owner_tags SET tag='family' WHERE key=?`,
		`DELETE FROM catalog_owner_tags WHERE key=?`,
	} {
		if _, err := db.ExecContext(ctx, query, key); err != nil {
			t.Fatal(err)
		}
		after, err := viewerpolicy.Read(ctx, db)
		if err != nil || after <= before {
			t.Fatalf("%s: generation %d -> %d: %v", query, before, after, err)
		}
		before = after
	}
}
