package safety

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/viewerpolicy"
)

// The first start that reads ratings in another way advances the policy
// generation once, so nothing kept under the old reading is served.
func TestAnotherReadingOfRatingsAdvancesThePolicy(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	if _, err := New(ctx, db); err != nil {
		t.Fatal(err)
	}
	start := func() int64 {
		t.Helper()
		if err := viewerpolicy.RebuildInputs(ctx, db, viewerpolicy.Rebuild{Source: viewerpolicy.SourceSafety, Read: ReadPolicyInputs}); err != nil {
			t.Fatal(err)
		}
		generation, err := viewerpolicy.Read(ctx, db)
		if err != nil {
			t.Fatal(err)
		}
		return generation
	}
	current := start()
	if again := start(); again != current {
		t.Errorf("a second start moves the generation from %d to %d", current, again)
	}
	if _, err := db.ExecContext(ctx, `UPDATE viewer_policy_inputs SET field='shareRatings1' WHERE field=?`, ratingRule); err != nil {
		t.Fatal(err)
	}
	if next := start(); next != current+1 {
		t.Errorf("another reading moves the generation from %d to %d, want one step", current, next)
	}
}
