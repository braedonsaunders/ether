package resolver

import (
	"bytes"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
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
	if err := s.StoredChoices(t.Context(), "", each); err != nil || len(pinned) != 2 || pinned[0].InfoHash != "strict" || pinned[1].InfoHash != "preferred" || len(remembered) != 1 || remembered[0].InfoHash != "mine" {
		t.Fatal(pinned, remembered, err)
	}
	// For one torrent every pin is read, and of the versions those that name it, however
	// it is spelled. What names it is read as it is now, also under an old ID.
	raw := bytes.Repeat([]byte{0xab, 0x1c}, 10)
	hash, coded := hex.EncodeToString(raw), base32.StdEncoding.EncodeToString(raw)
	for i, r := range []core.Release{{InfoHash: hash}, {InfoHash: strings.ToUpper(hash)}, {MagnetURL: "magnet:?xt=urn:btih:" + coded}, {MagnetURL: "magnet:?xt=urn:btih:" + strings.ToLower(coded)}, {InfoHash: strings.Repeat("0", 40)}} {
		r.ID, r.Name, r.Protocol = "same", fmt.Sprint(i), core.ProtocolTorrent
		data, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		put(`INSERT INTO resolver_viewer_choices(user_id,rating_key,release_id,release_json,chosen_at) VALUES(5,?,'same',?,1)`, i+1, string(data))
	}
	pinned, remembered = nil, nil
	if err := s.StoredChoices(t.Context(), hash, each); err != nil || len(pinned) != 2 || len(remembered) != 4 || slices.ContainsFunc(remembered, func(r core.Release) bool { return r.Name == "4" }) {
		t.Error(pinned, remembered, err)
	}
	put(`UPDATE resolver_viewer_choices SET release_json='{' WHERE user_id=5 AND rating_key=5`)
	if err := s.StoredChoices(t.Context(), hash, each); err != nil {
		t.Errorf("one that cannot be read and does not name it: %v", err)
	}
	put(`UPDATE resolver_viewer_choices SET release_json='{"'||? WHERE user_id=5 AND rating_key=5`, hash)
	if err := s.StoredChoices(t.Context(), hash, each); err == nil {
		t.Error("a version that cannot be read and may name it is passed over")
	}
	put(`UPDATE resolver_pins SET release_json='{' WHERE rating_key=2`)
	for _, hash := range []string{"", hash} {
		if err := s.StoredChoices(t.Context(), hash, each); err == nil {
			t.Error("a pin that cannot be read is passed over")
		}
	}
}
