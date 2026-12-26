package app

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// The rules of a library are saved before viewers' remembered rows are told of them.
// Whoever saves them has an answer while the note is still refused; it is tried again until
// it is taken, without another save and without a restart.
func TestRefusedNoteOfLibraryRulesIsTriedAgain(t *testing.T) {
	a := setupTestApp(t, true)
	refused, again := make(chan struct{}), make(chan struct{})
	a.libraryRulesPause = func() { refused <- struct{}{}; <-again }
	ctx := t.Context()
	generation := func() (n int64) {
		t.Helper()
		if err := a.db.QueryRowContext(ctx, `SELECT generation FROM viewer_policy_epoch WHERE id=1`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	noted := func() (n int) {
		t.Helper()
		if err := a.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM viewer_policy_inputs WHERE value LIKE '%noir%'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if _, err := a.db.ExecContext(ctx, `CREATE TRIGGER refuse_note BEFORE UPDATE ON viewer_policy_epoch BEGIN SELECT RAISE(ABORT,'database is locked'); END`); err != nil {
		t.Fatal(err)
	}
	before := generation()
	rules := []core.LibraryExclusion{{Name: "No noir", Action: "hide", MediaType: "movie", Match: "all",
		Rules: []core.CollectionRule{{Field: "keyword", Op: "in", Value: json.RawMessage(`["noir"]`)}}}}
	if err := a.libraries.SetRules(ctx, core.LibraryMovies, rules, "show"); err != nil {
		t.Fatal(err)
	}
	if err := a.refreshLibraryPolicies(ctx); err != nil {
		t.Fatal(err)
	}
	// Here the answer is given.
	<-refused
	if generation() != before || noted() != 0 {
		t.Fatal("the note was not refused")
	}
	if _, err := a.db.ExecContext(ctx, `DROP TRIGGER refuse_note`); err != nil {
		t.Fatal(err)
	}
	close(again)
	for generation() == before {
		time.Sleep(time.Millisecond)
	}
	if noted() == 0 {
		t.Error("the epoch moved without what the rules read")
	}
}
