package newznab

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestDatedMissAgesOutForUndatedPlayAfterReopen(t *testing.T) {
	dir := t.TempDir()
	open := func(now time.Time) *Client {
		db, err := store.Open(t.Context(), dir)
		if err != nil {
			t.Fatal(err)
		}
		return New(config.Indexer{ID: "ix", URL: "https://example.invalid", Enabled: true}, db, Options{Now: func() time.Time { return now }})
	}
	now := time.Now().UTC().Truncate(time.Second)
	c := open(now)
	req := core.SearchRequest{Title: "Example", Type: core.TypeShow, Released: now.Add(-365 * 24 * time.Hour)}
	c.cachePut(withCacheAge(t.Context(), req.Released), cacheKey(c, req), nil)
	c.cacheWriter.close()
	if err := c.db.Close(); err != nil {
		t.Fatal(err)
	}
	c = open(now.Add(20 * time.Minute))
	defer c.db.Close()
	defer c.cacheWriter.close()
	req.Released = time.Time{}
	key := cacheKey(c, req)
	if _, hit := c.cacheGet(t.Context(), key); !hit {
		t.Fatal("expected a stored miss for the page after reopening")
	}
	play := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
	if _, hit := c.cacheGet(play, key); hit {
		t.Fatal("undated Play served a 20-minute-old miss")
	}
}
