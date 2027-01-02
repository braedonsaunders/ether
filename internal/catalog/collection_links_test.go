package catalog_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

func newCollectionLinkCatalog(t *testing.T, now time.Time) (*catalog.Catalog, *sql.DB) {
	t.Helper()
	return newCollectionLinkCatalogAt(t, now, fakeTMDB(t).URL)
}

func newCollectionLinkCatalogAt(t *testing.T, now time.Time, tmdbURL string) (*catalog.Catalog, *sql.DB) {
	t.Helper()
	db := store.OpenTest(t)
	client := tmdb.New("testkey", nil, tmdb.WithBaseURL(tmdbURL))
	t.Cleanup(client.Close)
	c, err := catalog.New(db, client,
		config.Catalog{Language: "en-US", Region: "US", RefreshInterval: config.Duration(24 * time.Hour)},
		slog.New(slog.DiscardHandler), catalog.WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c, db
}

func seedCollectionFilm(t *testing.T, ctx context.Context, c *catalog.Catalog, id int64, title string, released time.Time, detailed bool) {
	t.Helper()
	film := core.Title{
		Key: core.MovieKey(id), Type: core.TypeMovie, IDs: core.IDs{TMDB: id},
		Title: title, Released: released, Year: released.Year(), Popularity: 15, VoteCount: 900,
	}
	var err error
	if detailed {
		err = c.UpsertDetailedTitle(ctx, film)
	} else {
		err = c.UpsertTitle(ctx, film, true)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func collectionLink(t *testing.T, ctx context.Context, db *sql.DB, key core.RatingKey) (int64, string) {
	t.Helper()
	var id int64
	var name string
	if err := db.QueryRowContext(ctx, `SELECT collection_id, collection_name FROM catalog_titles WHERE key=?`, int64(key)).Scan(&id, &name); err != nil {
		t.Fatal(err)
	}
	return id, name
}

// Franchise parts already in the catalogue without a link must be linked by
// a refresh, including rows that already hold full details.
func TestCollectionRefreshLinksCatalogueFilms(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	c, db := newCollectionLinkCatalog(t, now)
	seedCollectionFilm(t, ctx, c, 550, "Fjord Harbor", time.Date(1999, 10, 15, 0, 0, 0, 0, time.UTC), true)
	seedCollectionFilm(t, ctx, c, 552, "Saga Two", time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC), false)

	if _, _, err := c.Collection(ctx, 10); err != nil {
		t.Fatal(err)
	}
	c.WaitRefreshes()

	for _, key := range []core.RatingKey{core.MovieKey(550), core.MovieKey(552)} {
		id, name := collectionLink(t, ctx, db, key)
		if id != 10 || name != "Saga Collection" {
			t.Fatalf("%s collection link = %d %q, want 10 %q", key, id, name, "Saga Collection")
		}
	}
	_, parts, err := c.Collection(ctx, 10)
	if err != nil || len(parts) != 2 {
		t.Fatalf("collection after refresh: %d parts, %v", len(parts), err)
	}
}

// The preserveDetailed conflict path skips detailed rows, so a missing
// sibling part that makes the summary mirror run must not be the only way
// the detailed part receives its link.
func TestCollectionRefreshLinksDetailedRowWhenSiblingIsMissing(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	c, db := newCollectionLinkCatalog(t, now)
	seedCollectionFilm(t, ctx, c, 550, "Fjord Harbor", time.Date(1999, 10, 15, 0, 0, 0, 0, time.UTC), true)

	if _, _, err := c.Collection(ctx, 10); err != nil {
		t.Fatal(err)
	}
	c.WaitRefreshes()

	id, name := collectionLink(t, ctx, db, core.MovieKey(550))
	if id != 10 || name != "Saga Collection" {
		t.Fatalf("detailed part link = %d %q, want 10 %q", id, name, "Saga Collection")
	}
	id, name = collectionLink(t, ctx, db, core.MovieKey(552))
	if id != 10 || name != "Saga Collection" {
		t.Fatalf("missing part link = %d %q, want 10 %q", id, name, "Saga Collection")
	}
}

// A published detail list may outlive one of its links. Even within the
// refresh window, a subsequent read should queue a repair.
func TestCollectionRefreshRepairsPublishedMembership(t *testing.T) {
	ctx := context.Background()
	c, db := newCollectionLinkCatalog(t, time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC))
	if _, _, err := c.Collection(ctx, 10); err != nil {
		t.Fatal(err)
	}
	c.WaitRefreshes()
	if _, err := db.ExecContext(ctx, `UPDATE catalog_titles SET collection_id=0 WHERE key=?`, int64(core.MovieKey(552))); err != nil {
		t.Fatal(err)
	}
	if _, parts, err := c.Collection(ctx, 10); err != nil || len(parts) != 1 {
		t.Fatalf("partial collection: %d parts, %v", len(parts), err)
	}
	c.WaitRefreshes()
	if id, _ := collectionLink(t, ctx, db, core.MovieKey(552)); id != 10 {
		t.Fatalf("repaired link = %d, want 10", id)
	}
}

// A franchise refreshed within the daily period by the old writer must still
// repair its missing part links on a later read.
func TestCollectionRefreshedWithinDayRepairsMissingLinks(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	c, db := newCollectionLinkCatalog(t, now)
	if _, err := db.ExecContext(ctx, `INSERT INTO catalog_collections(tmdb_id,name,summary,poster,backdrop,fetched_at) VALUES(10,'Saga Collection','','','',?)`, now.Unix()); err != nil {
		t.Fatal(err)
	}
	seedCollectionFilm(t, ctx, c, 550, "Fjord Harbor", time.Date(1999, 10, 15, 0, 0, 0, 0, time.UTC), false)
	if _, err := db.ExecContext(ctx, `UPDATE catalog_titles SET collection_id=10, collection_name='Saga Collection' WHERE key=?`, int64(core.MovieKey(550))); err != nil {
		t.Fatal(err)
	}
	seedCollectionFilm(t, ctx, c, 552, "Saga Two", time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC), false)
	publishCollectionParts(t, ctx, db, now, core.MovieKey(550), core.MovieKey(552))

	_, parts, err := c.Collection(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(parts) != 1 {
		t.Fatalf("partial collection before repair: %d parts, want 1", len(parts))
	}
	c.WaitRefreshes()

	id, name := collectionLink(t, ctx, db, core.MovieKey(552))
	if id != 10 || name != "Saga Collection" {
		t.Fatalf("missing part link = %d %q, want 10 %q", id, name, "Saga Collection")
	}
	_, parts, err = c.Collection(ctx, 10)
	if err != nil || len(parts) != 2 {
		t.Fatalf("collection after repair: %d parts, %v", len(parts), err)
	}
}

// A film that left the franchise and still carries its link must not hide that
// another part is missing its own.
func TestCollectionRefreshLinksPartBesideAFilmThatLeft(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	c, db := newCollectionLinkCatalog(t, now)
	if _, err := db.ExecContext(ctx, `INSERT INTO catalog_collections(tmdb_id,name,summary,poster,backdrop,fetched_at) VALUES(10,'Saga Collection','','','',?)`, now.Unix()); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{550, 553, 552} {
		seedCollectionFilm(t, ctx, c, id, "Saga Film", time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC), false)
	}
	if _, err := db.ExecContext(ctx, `UPDATE catalog_titles SET collection_id=10 WHERE key IN (?,?)`, int64(core.MovieKey(550)), int64(core.MovieKey(553))); err != nil {
		t.Fatal(err)
	}
	publishCollectionParts(t, ctx, db, now, core.MovieKey(550), core.MovieKey(552))

	if _, _, err := c.Collection(ctx, 10); err != nil {
		t.Fatal(err)
	}
	c.WaitRefreshes()
	if id, _ := collectionLink(t, ctx, db, core.MovieKey(552)); id != 10 {
		t.Fatalf("part link = %d, want 10", id)
	}
}

// publishCollectionParts stores a franchise's part list as a refresh leaves it.
func publishCollectionParts(t *testing.T, ctx context.Context, db *sql.DB, at time.Time, keys ...core.RatingKey) {
	t.Helper()
	raw, err := json.Marshal(keys)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO catalog_detail_lists(source,id,fetched_at,name,items) VALUES('collection',10,?,'Saga Collection',?)`, at.Unix(), string(raw)); err != nil {
		t.Fatal(err)
	}
}

// A part the catalogue has no film row for can never be linked. Reads of its
// franchise must not ask TMDB for it again and again.
func TestCollectionPartThatCannotLinkAsksTMDBNothing(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	var asked atomic.Int64
	upstream := fakeTMDB(t).Config.Handler
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		upstream.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	c, db := newCollectionLinkCatalogAt(t, now, server.URL)
	if _, err := db.ExecContext(ctx, `INSERT INTO catalog_collections(tmdb_id,name,summary,poster,backdrop,fetched_at) VALUES(10,'Saga Collection','','','',?)`, now.Unix()); err != nil {
		t.Fatal(err)
	}
	seedCollectionFilm(t, ctx, c, 550, "Fjord Harbor", time.Date(1999, 10, 15, 0, 0, 0, 0, time.UTC), false)
	if _, err := db.ExecContext(ctx, `UPDATE catalog_titles SET collection_id=10, collection_name='Saga Collection' WHERE key=?`, int64(core.MovieKey(550))); err != nil {
		t.Fatal(err)
	}
	publishCollectionParts(t, ctx, db, now, core.MovieKey(550), core.MovieKey(999999))

	for range 3 {
		if _, parts, err := c.Collection(ctx, 10); err != nil || len(parts) != 1 {
			t.Fatalf("collection: %d parts, %v", len(parts), err)
		}
		c.WaitRefreshes()
	}
	if n := asked.Load(); n != 0 {
		t.Fatalf("TMDB was asked %d times for a part that cannot link", n)
	}
}
