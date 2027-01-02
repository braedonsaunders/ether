package catalog

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

// A restore into PostgreSQL, and a move there, stop at a trigger they do not know as one of
// Ether's. They know all that keep the list of changed titles.
func TestATransferKnowsTheTriggersOfTheChangedTitles(t *testing.T) {
	known := strings.Fields(store.PostgresTransferTriggerCatalog)
	trigger := regexp.MustCompile(`CREATE TRIGGER (\w+) AFTER [^;]*? ON (\w+) FOR EACH ROW`)
	found := trigger.FindAllStringSubmatch(pgTitleChangesSchema()+pgChildChangesSchema(), -1)
	if want := 6 + len(titleChangeFacts); len(found) != want {
		t.Fatalf("%d triggers, want %d", len(found), want)
	}
	for _, m := range found {
		if name := m[2] + ":" + m[1]; !slices.Contains(known, name) {
			t.Errorf("a restore would stop at %s", name)
		}
	}
}
