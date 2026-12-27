package app

import (
	"context"
	"regexp"
	"testing"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/store"
)

var (
	addedColumn  = regexp.MustCompile(`^\s*ALTER TABLE (\w+) ADD COLUMN (\w+)`)
	createdTable = regexp.MustCompile(`^\s*CREATE TABLE (\w+)`)
)

// A server says only the highest of Keep's steps that it knows. So whatever waits for the other
// servers has to ask for a step that is not below any that brings a column which is written then.
// Each table and column since the lists of titles is here: with who waits before it is written, or
// with none and why an older server does no harm.
func TestKeepGatesAskForTheirSteps(t *testing.T) {
	added, last := map[string]int{}, store.KnownMigrations()["keep"]
	for _, m := range store.MigrationScripts(nil) {
		if m.Component != "keep" || m.Version <= keep.CleanupStep {
			continue
		}
		for _, statement := range m.Statements {
			if of := addedColumn.FindStringSubmatch(statement); of != nil {
				added[of[1]+"."+of[2]] = m.Version
			} else if of := createdTable.FindStringSubmatch(statement); of != nil {
				added[of[1]] = m.Version
			}
		}
	}
	seen := map[string]bool{}
	for _, gate := range []struct {
		name   string
		known  func(*App, context.Context) (bool, error)
		writes []string // what it lets this server write
	}{
		{"searches of many titles", (*App).keptWalksKnown, []string{"keep_walks", "keep_walk_titles"}},
		{"refused copies", (*App).keptRefusalsKnown, []string{"keep_bindings.chosen_hold", "keep_bindings.chosen_at"}},
		// No job writes these reserved columns yet.
		{"", nil, []string{"keep_jobs.wait_need", "keep_jobs.wait_skip", "keep_jobs.others_until"}},
		{"versions", (*App).keptVersionsKnown, []string{"keep_seasons.version_counts"}},
		// An older server leaves the time alone, and that counts only where two choices become one.
		{"", nil, []string{"keep_show_choices.said_at"}},
	} {
		asks := 0
		for step := last; gate.known != nil && step > 0; step-- {
			a := &App{cluster: someNodes{nodes: []cluster.Node{{Live: true, Migrations: map[string]int{"keep": step}}}}}
			ok, err := gate.known(a, t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if !ok {
				break
			}
			asks = step
		}
		for _, column := range gate.writes {
			step, ok := added[column]
			if seen[column] = true; !ok {
				t.Errorf("no step brings %s", column)
			} else if gate.known != nil && asks < step {
				t.Errorf("%s ask for step %d, and %s needs %d", gate.name, asks, column, step)
			}
		}
	}
	for column, step := range added {
		if !seen[column] {
			t.Errorf("nothing is said of %s of step %d", column, step)
		}
	}
}
