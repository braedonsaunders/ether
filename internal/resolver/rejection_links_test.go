package resolver

import (
	"strconv"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func keyedRelease(id string) core.Release {
	return core.Release{
		ID: id, Indexer: "example", Name: "Example.Film.2020.1080p.WEB-DL-GRP", Size: 4 << 30,
		GUID:          "https://indexer.invalid/details?id=1&apikey=SECRETKEY",
		NZBURL:        "https://indexer.invalid/get?id=1&apikey=SECRETKEY",
		MagnetURL:     "magnet:?xt=urn:btih:abc&tr=https://tracker.invalid/SECRETKEY/announce",
		StreamURL:     "https://service.invalid/dl?token=SECRETKEY",
		StreamHeaders: map[string]string{"Authorization": "Bearer SECRETKEY"},
	}
}

func storedSecrets(t *testing.T, s *Service) int {
	t.Helper()
	var n int
	if err := s.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM resolver_rejected WHERE release_json LIKE '%SECRETKEY%'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestRejectionKeepsNoLinks(t *testing.T) {
	db := store.OpenTest(t)
	s := New(&fakeIndexer{}, nil, db, testCfg(), Options{})
	t.Cleanup(func() { _ = s.Close() })
	rel := keyedRelease("rejected")
	rel.RuntimeRejection, rel.FileName = "runtime doesn't match this title", "example.mkv"
	key := core.RatingKey(4242)
	if err := s.RejectRelease(t.Context(), key, rel); err != nil {
		t.Fatal(err)
	}
	if n := storedSecrets(t, s); n != 0 {
		t.Fatalf("%d stored rejections hold the key", n)
	}
	// A later search finds it again, also under another indexer's ID.
	s.loadRejectionsFor(t.Context(), key)
	again := keyedRelease("rejected-elsewhere")
	again.Indexer = "other"
	if !s.rejectedFor(key, again) {
		t.Fatal("the release is no longer recognised")
	}
}

func TestUpdateTakesLinksOutOfStoredRejections(t *testing.T) {
	db := store.OpenTest(t)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatal(err)
		}
	}
	// The schema is ready, but the server has not yet run the cleanup.
	exec(`DELETE FROM schema_migrations WHERE component=? AND version=1`, rejectionLinksBackfill)
	exec(store.BackfillPending(rejectionLinksBackfill))
	// More than one chunk.
	const rows = rejectionLinkRows + 1
	for i := range rows {
		id := "old-" + strconv.Itoa(i)
		rel := keyedRelease(id)
		raw := `{"id":"` + id + `","name":"` + rel.Name + `","nzbUrl":"` + rel.NZBURL + `","guid":"` + rel.GUID + `","size":1}`
		exec(`INSERT INTO resolver_rejected VALUES (?,?,?)`, 4242, id, raw)
	}
	if err := store.Migrate(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	s := New(&fakeIndexer{}, nil, db, testCfg(), Options{})
	t.Cleanup(func() { _ = s.Close() })
	if n := storedSecrets(t, s); n != 0 {
		t.Fatalf("%d rows still hold the key", n)
	}
	var kept int
	if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM resolver_rejected WHERE release_json LIKE ?`, "%"+strings.Split(keyedRelease("x").Name, ".")[0]+"%").Scan(&kept); err != nil || kept != rows {
		t.Fatalf("%d of %d rejections kept: %v", kept, rows, err)
	}
}
