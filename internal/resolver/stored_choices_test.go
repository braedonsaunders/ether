package resolver

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The choices come from the database, whatever this process has in memory, and
// a pin that cannot be read is an error.
func TestStoredChoices(t *testing.T) {
	db := store.OpenTest(t)
	s := &Service{db: db}
	put := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatal(err)
		}
	}
	stored := func(id string) string {
		data, err := json.Marshal(core.Release{ID: id, Protocol: core.ProtocolTorrent, InfoHash: id})
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	put(`INSERT INTO resolver_pins(rating_key,release_id,release_json,pinned_at,fallback) VALUES(1,'strict',?,1,0),(2,'preferred',?,1,1)`, stored("strict"), stored("preferred"))
	put(`INSERT INTO resolver_viewer_choices(user_id,rating_key,release_id,release_json,chosen_at) VALUES(1,1,'mine',?,1)`, stored("mine"))
	put(`INSERT INTO resolver_viewer_choices(user_id,rating_key,scope,chosen_at) VALUES(1,2,'show',1)`)
	var pinned, remembered []core.Release
	each := func(rel core.Release, pin bool) {
		if pin {
			pinned = append(pinned, rel)
		} else {
			remembered = append(remembered, rel)
		}
	}
	if err := s.StoredChoices(t.Context(), nil, each); err != nil || len(pinned) != 2 || pinned[0].InfoHash != "strict" || pinned[1].InfoHash != "preferred" || len(remembered) != 1 || remembered[0].InfoHash != "mine" {
		t.Fatal(pinned, remembered, err)
	}
	// What is told already is not read again, and all that is there is asked about.
	put(`INSERT INTO resolver_pins(rating_key,release_id,release_json,pinned_at) VALUES(3,'new',?,1)`, stored("new"))
	put(`UPDATE resolver_pins SET release_json='{' WHERE rating_key=2`)
	pinned, remembered = nil, nil
	var asked []string
	if err := s.StoredChoices(t.Context(), func(id string, pin bool) bool {
		asked = append(asked, fmt.Sprint(id, " ", pin))
		return id != "new" && id != "mine"
	}, each); err != nil || len(pinned) != 1 || pinned[0].InfoHash != "new" || len(remembered) != 1 || remembered[0].InfoHash != "mine" {
		t.Error(pinned, remembered, err)
	}
	if slices.Sort(asked); !slices.Equal(asked, []string{"mine false", "new true", "preferred true", "strict true"}) {
		t.Errorf("asked about %q", asked)
	}
	if err := s.StoredChoices(t.Context(), func(string, bool) bool { return false }, each); err == nil {
		t.Error("a new pin that cannot be read is passed over")
	}
	if err := s.StoredChoices(t.Context(), nil, each); err == nil {
		t.Error("a pin that cannot be read is passed over")
	}
}
