//go:build migrationhistory

package app

import (
	"encoding/json"
	"maps"
	"os"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

func TestPublishedMigrationRegistrationsRemainAppendOnly(t *testing.T) {
	var history struct {
		Release    string
		Components map[string]struct {
			Through int
			Digest  string
		}
	}
	raw, err := os.ReadFile("testdata/migration-history-beta9.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &history); err != nil {
		t.Fatal(err)
	}
	if history.Release == "" || len(history.Components) == 0 {
		t.Fatal("published migration baseline is empty")
	}
	through := make(map[string]int, len(history.Components))
	for component, entry := range history.Components {
		through[component] = entry.Through
	}
	current := store.MigrationRegistrationDigests(through)
	for _, component := range slices.Sorted(maps.Keys(history.Components)) {
		entry := history.Components[component]
		if current[component] != entry.Digest {
			t.Errorf("%s through version %d changed since %s; add a new migration instead of editing a published registration", component, entry.Through, history.Release)
		}
	}
}
