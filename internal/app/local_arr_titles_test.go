package app

import (
	"context"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

func TestVisitLocalArrTitlesUnionAndRevisionReuse(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	a := &App{db: db}
	const src = "arr:test"
	const url = "http://sonarr.test"

	inserts := []struct {
		id   int64
		key  int64
		data string
		rev  int64
	}{
		{id: 50, key: 500, data: `{"path":"/mnt/media/tv/ShowA"}`, rev: 5},
		{id: 10, key: 100, data: `{}`, rev: 1},                                 // NULL path
		{id: 20, key: 200, data: `{"path":""}`, rev: 2},                        // empty path
		{id: 30, key: 300, data: `{"path":"/mnt/media/tv"}`, rev: 3},           // parent path
		{id: 40, key: 400, data: `{"path":"/mnt/media/tv/ShowA/S01"}`, rev: 4}, // nested under overlapping prefixes
		{id: 60, key: 600, data: `{"path":"/mnt/media/other/Nope"}`, rev: 6},   // excluded
		{id: 70, key: 700, data: `{"path":"/mnt/media/tv2/Nope"}`, rev: 7},     // excluded (boundary check: '2' > '0')
		{id: 80, key: 800, data: `{"path":"/mnt/media/anime/ShowB"}`, rev: 8},  // second prefix
	}
	for _, row := range inserts {
		if _, err := db.ExecContext(ctx, `INSERT INTO arr_titles(source_id,arr_id,key,arr_url,data) VALUES(?,?,?,?,?)`, src, row.id, row.key, url, row.data); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO arr_scan_title_revisions(source_id,arr_id,revision) VALUES(?,?,?) ON CONFLICT(source_id,arr_id) DO UPDATE SET revision=excluded.revision`, src, row.id, row.rev); err != nil {
			t.Fatal(err)
		}
	}

	var seenIDs []int64
	var seenRevs []int64
	var visitedKeys []int64
	err = a.visitLocalArrTitles(ctx, src, url, []string{
		"/mnt/media/tv",
		"/mnt/media/tv/ShowA",
		"/mnt/media/anime",
	}, func(_ string, id, rev int64) (bool, error) {
		seenIDs = append(seenIDs, id)
		seenRevs = append(seenRevs, rev)
		return id == 40, nil // simulate revision reuse for arr_id=40
	}, func(key int64, _ string) error {
		visitedKeys = append(visitedKeys, key)
		return nil
	})
	if err != nil {
		t.Fatalf("visitLocalArrTitles: %v", err)
	}

	wantIDs := []int64{10, 20, 30, 40, 50, 80}
	if !slices.Equal(seenIDs, wantIDs) {
		t.Fatalf("seenIDs = %v, want %v", seenIDs, wantIDs)
	}
	wantRevs := []int64{1, 2, 3, 4, 5, 8}
	if !slices.Equal(seenRevs, wantRevs) {
		t.Fatalf("seenRevs = %v, want %v", seenRevs, wantRevs)
	}
	wantVisited := []int64{100, 200, 300, 500, 800}
	if !slices.Equal(visitedKeys, wantVisited) {
		t.Fatalf("visitedKeys = %v, want %v", visitedKeys, wantVisited)
	}
}
