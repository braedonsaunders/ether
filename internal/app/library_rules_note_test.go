package app

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/plugins"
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

// A stop while the note is still refused must not lose it: the next start makes it, also
// when the rules read the same as before.
func TestNoteOfLibraryRulesIsMadeByTheNextStart(t *testing.T) {
	a := setupTestApp(t, true)
	ctx := t.Context()
	generation := func() (n int64) {
		t.Helper()
		if err := a.db.QueryRowContext(ctx, `SELECT generation FROM viewer_policy_epoch WHERE id=1`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	start := func(moves bool) {
		t.Helper()
		before := generation()
		if err := a.rebuildPolicyInputs(ctx); err != nil {
			t.Fatal(err)
		}
		if moved := generation() > before; moved != moves {
			t.Fatalf("the start moved the generation: %v, want %v", moved, moves)
		}
	}
	save := func(action string) {
		t.Helper()
		if err := a.libraries.SetRules(ctx, core.LibraryMovies, []core.LibraryExclusion{{Name: "Noir", Action: action, MediaType: "movie", Match: "all",
			Rules: []core.CollectionRule{{Field: "keyword", Op: "in", Value: json.RawMessage(`["noir"]`)}}}}, "show"); err != nil {
			t.Fatal(err)
		}
		if err := a.refreshLibraryPolicies(ctx); err != nil {
			t.Fatal(err)
		}
	}
	before := generation()
	save("hide")
	for generation() == before {
		time.Sleep(time.Millisecond)
	}
	start(false) // the note was taken
	if _, err := a.db.ExecContext(ctx, `CREATE TRIGGER refuse_note BEFORE UPDATE ON viewer_policy_epoch BEGIN SELECT RAISE(ABORT,'database is locked'); END`); err != nil {
		t.Fatal(err)
	}
	before = generation()
	save("show")
	save("hide")
	if idle := a.workers.Stop(); idle != nil {
		<-idle
	}
	if _, err := a.db.ExecContext(ctx, `DROP TRIGGER refuse_note`); err != nil {
		t.Fatal(err)
	}
	if generation() != before {
		t.Fatal("the note was not refused")
	}
	start(true)
	start(false)
}

// With a plugin's library every viewer's shelves are given the new rules too, and whoever
// saves them doesn't wait for that either.
func TestLibraryRulesReachPluginShelvesBehindTheAnswer(t *testing.T) {
	a := setupTestApp(t, true)
	ctx := t.Context()
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "fixture-owner"); err != nil {
		t.Fatal(err)
	}
	preview, err := a.pluginsRT.mgr.PreviewInstall(ctx, plugins.Source{Kind: "studio", Manifest: []byte(`{
		"id":"community.example.rules","version":"1.0.0","name":"Rules",
		"ether":{"protocol":1,"kind":"content","summary":"Fixture for library rules","runtime":{"kind":"hosted","entry":"dist/plugin.js"},
		"capabilities":["catalog_provider","kind_resolver"],"contributes":{"mediaKinds":[{
			"key":"feature","label":"Features","media":"video","library":{"name":"Rules"},
			"levels":[{"key":"feature","label":"Feature","role":"movie","playable":true}],
			"present":{"plex":{"base":"movie"},"mediaBrowser":{"collectionType":"movies"}},
			"sync":{"mode":"push"}}]}}}`),
		Files: map[string][]byte{"dist/plugin.js": []byte(`function handle() { return {status: 200, body: {status: "ok"}}; }`)}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.pluginsRT.mgr.Install(ctx, preview, plugins.InstallOptions{AcceptAddedPermissions: true}); err != nil {
		t.Fatal(err)
	}
	a.republishPluginShelfPolicies(ctx)
	policy := func() (hash string) {
		t.Helper()
		if err := a.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(p.program_hash),'') FROM plugin_shelf_viewer v JOIN plugin_shelf_policy p ON p.library_id=v.library_id AND p.policy_id=v.policy_id`).Scan(&hash); err != nil {
			t.Fatal(err)
		}
		return hash
	}
	before := policy()
	if before == "" {
		t.Fatal("no viewer reads the plugin's library")
	}
	if err := a.libraries.SetRules(ctx, core.LibraryMovies, []core.LibraryExclusion{{Name: "Noir", Action: "hide", MediaType: "movie", Match: "all",
		Rules: []core.CollectionRule{{Field: "keyword", Op: "in", Value: json.RawMessage(`["noir"]`)}}}}, "show"); err != nil {
		t.Fatal(err)
	}
	busy, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Rollback()
	if err := a.refreshLibraryPolicies(ctx); err != nil {
		t.Fatal(err)
	}
	// Here the answer is given.
	if policy() != before {
		t.Fatal("the writer was not held")
	}
	if err := busy.Rollback(); err != nil {
		t.Fatal(err)
	}
	for policy() == before {
		time.Sleep(time.Millisecond)
	}
}
