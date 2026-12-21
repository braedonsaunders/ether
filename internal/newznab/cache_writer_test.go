package newznab

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestSearchCacheDoesNotWaitForSQLiteWriter(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenPath(ctx, filepath.Join(t.TempDir(), "ether.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c := New(testConfig("https://x"), db, Options{})
	defer c.cacheWriter.close()

	results := make([]core.Release, 400)
	for i := range results {
		results[i] = core.Release{
			ID: fmt.Sprint(i), Name: strings.Repeat("A returned release. ", 40),
			NZBURL: "https://x/api?id=" + fmt.Sprint(i),
		}
	}
	c.cachePut(ctx, "old", results)
	waitSearchCache(t, c.cacheWriter)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()

	done := make(chan error, 1)
	go func() {
		c.cachePut(ctx, "new", results)
		got, ok := c.cacheGet(ctx, "old")
		if !ok || len(got) != len(results) {
			done <- fmt.Errorf("cache read during write: hit=%v, count=%d", ok, len(got))
			return
		}
		done <- nil
	}()
	select {
	case err = <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("search cache admission or read waited for the writer")
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	waitSearchCache(t, c.cacheWriter)
	var raw string
	if err := db.QueryRowContext(ctx, "SELECT results FROM newznab_cache WHERE cache_key='new'").Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if len(raw) > searchCacheRowLimit || !strings.HasPrefix(raw, store.CompressedJSONPrefix) {
		t.Fatalf("stored search has %d bytes", len(raw))
	}
	if got, ok := c.decodeCached(raw); !ok || len(got) != len(results) || got[399].NZBURL != results[399].NZBURL {
		t.Fatal("packed search lost a playable result")
	}
}

func TestOversizeSearchSurvivesPersistenceAndMigration(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	cfg := testConfig("https://indexer.example")
	c := New(cfg, db, Options{})
	defer c.cacheWriter.close()

	rng := rand.NewChaCha8([32]byte{1})
	results := make([]core.Release, 1075)
	for i := range results {
		var entropy [480]byte
		_, _ = rng.Read(entropy[:])
		results[i] = core.Release{
			ID: fmt.Sprint(i), Name: "Release.1080p", Category: 2000,
			NZBURL: cfg.URL + "/download/" + base64.RawURLEncoding.EncodeToString(entropy[:]),
		}
	}
	c.cachePut(ctx, "large", results)
	if got, ok := c.cacheGet(ctx, "large"); !ok || len(got) != len(results) {
		t.Fatalf("warm search has %d releases, hit=%v", len(got), ok)
	}
	waitSearchCache(t, c.cacheWriter)

	legacy, err := json.Marshal(cachedResults{Format: cacheFormat, Identity: searchIdentity(cfg), Releases: results})
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO newznab_cache(cache_key,indexer_id,results,expires_at) VALUES (?,?,?,?)`,
		"legacy", c.indexerID(), string(legacy), time.Now().Add(time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	if err := compactStoredSearchCache(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	reopened := New(cfg, db, Options{})
	defer reopened.cacheWriter.close()
	for _, key := range []string{"large", "legacy"} {
		var marker string
		if err := db.QueryRowContext(ctx, `SELECT results FROM newznab_cache WHERE cache_key=?`, key).Scan(&marker); err != nil || marker != searchCachePartsMarker {
			t.Fatalf("%s did not use bounded overflow rows: %v", key, err)
		}
		var maxPart int
		if err := db.QueryRowContext(ctx, `SELECT MAX(octet_length(data)) FROM newznab_cache_parts WHERE cache_key=?`, key).Scan(&maxPart); err != nil || maxPart > searchCacheRowLimit {
			t.Fatalf("%s part size=%d: %v", key, maxPart, err)
		}
		got, ok := reopened.cacheGet(ctx, key)
		if !ok || len(got) != len(results) || got[len(got)-1].NZBURL != results[len(results)-1].NZBURL {
			t.Fatalf("%s after reopen has %d releases, hit=%v", key, len(got), ok)
		}
	}
}
