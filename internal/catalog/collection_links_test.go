package catalog_test

import (
	"context"
	"database/sql"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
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
	db := store.OpenTest(t)
	client := tmdb.New("testkey", nil, tmdb.WithBaseURL(fakeTMDB(t).URL))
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

func newCountingCollectionCatalog(t *testing.T, now time.Time) (*catalog.Catalog, *sql.DB, *atomic.Int64) {
	t.Helper()
	upstream, err := url.Parse(fakeTMDB(t).URL)
	if err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int64
	proxy := httputil.NewSingleHostReverseProxy(upstream)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/collection/") {
			hits.Add(1)
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	db := store.OpenTest(t)
	client := tmdb.New("testkey", nil, tmdb.WithBaseURL(srv.URL), tmdb.WithCacheTTL(0))
	t.Cleanup(client.Close)
	c, err := catalog.New(db, client,
		config.Catalog{Language: "en-US", Region: "US", RefreshInterval: config.Duration(24 * time.Hour)},
		slog.New(slog.DiscardHandler), catalog.WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c, db, &hits
}

func seedStoredCollectionList(t *testing.T, ctx context.Context, db *sql.DB, id int64, name string, fetchedAt time.Time, keys ...core.RatingKey) {
	t.Helper()
	if _, err := db.ExecContext(ctx, `INSERT INTO catalog_collections(tmdb_id,name,summary,poster,backdrop,fetched_at) VALUES(?,?,'','','',?)
		ON CONFLICT(tmdb_id) DO UPDATE SET name=excluded.name, fetched_at=excluded.fetched_at`, id, name, fetchedAt.Unix()); err != nil {
		t.Fatal(err)
	}
	body := make([]string, len(keys))
	for i, k := range keys {
		body[i] = strconv.FormatInt(int64(k), 10)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO catalog_detail_lists(source,id,fetched_at,name,items) VALUES('collection',?,?,?,?)
		ON CONFLICT(source,id) DO UPDATE SET fetched_at=excluded.fetched_at, name=excluded.name, items=excluded.items`,
		id, fetchedAt.Unix(), name, "["+strings.Join(body, ",")+"]"); err != nil {
		t.Fatal(err)
	}
}

func setCollectionLink(t *testing.T, ctx context.Context, db *sql.DB, key core.RatingKey, id int64, name string) {
	t.Helper()
	if _, err := db.ExecContext(ctx, `UPDATE catalog_titles SET collection_id=?, collection_name=? WHERE key=?`, id, name, int64(key)); err != nil {
		t.Fatal(err)
	}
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
	seedStoredCollectionList(t, ctx, db, 10, "Saga Collection", now, core.MovieKey(550), core.MovieKey(552))
	seedCollectionFilm(t, ctx, c, 550, "Fjord Harbor", time.Date(1999, 10, 15, 0, 0, 0, 0, time.UTC), false)
	setCollectionLink(t, ctx, db, core.MovieKey(550), 10, "Saga Collection")
	seedCollectionFilm(t, ctx, c, 552, "Saga Two", time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC), false)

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

// A published part that can never become a linked movie row must not make
// every read ask TMDB again inside the daily refresh window.
func TestCollectionPartWithoutRowRefetchesAtMostOncePerDay(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	c, db, hits := newCountingCollectionCatalog(t, now)
	// A manual non-movie row holds the part's key: TMDB cannot write over it,
	// so the published part has no movie row and can never be linked.
	if _, err := db.ExecContext(ctx, `INSERT INTO catalog_titles(key,type,title,manual_type) VALUES(?,'episode','Manual Part','episode')`,
		int64(core.MovieKey(552))); err != nil {
		t.Fatal(err)
	}
	seedCollectionFilm(t, ctx, c, 550, "Fjord Harbor", time.Date(1999, 10, 15, 0, 0, 0, 0, time.UTC), false)

	for i := 0; i < 5; i++ {
		if _, _, err := c.Collection(ctx, 10); err != nil {
			t.Fatalf("read %d: %v", i+1, err)
		}
		c.WaitRefreshes()
	}
	if got := hits.Load(); got > 1 {
		t.Fatalf("TMDB collection requests over five reads within a day = %d, want at most 1", got)
	}
	if id, _ := collectionLink(t, ctx, db, core.MovieKey(550)); id != 10 {
		t.Fatalf("linked part collection = %d, want 10", id)
	}
	var rows int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_titles WHERE key=? AND type='movie'`, int64(core.MovieKey(552))).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("part 552 movie rows = %d, want 0", rows)
	}
}

// When saveDetailList fails after saveCollection stamped fetched_at, later
// reads inside the day must not ask TMDB again.
func TestCollectionDetailListFailureDoesNotRefetchWithinDay(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	c, db, hits := newCountingCollectionCatalog(t, now)
	refuse := `CREATE TRIGGER fail_detail_list BEFORE INSERT ON catalog_detail_lists
		BEGIN SELECT RAISE(ABORT, 'detail list write failed'); END`
	if store.DialectOf(db) == store.Postgres {
		refuse = `CREATE FUNCTION fail_detail_list() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RAISE EXCEPTION 'detail list write failed'; END $$;
CREATE TRIGGER fail_detail_list BEFORE INSERT ON catalog_detail_lists FOR EACH ROW EXECUTE FUNCTION fail_detail_list()`
	}
	if _, err := db.ExecContext(ctx, refuse); err != nil {
		t.Fatal(err)
	}
	seedCollectionFilm(t, ctx, c, 550, "Fjord Harbor", time.Date(1999, 10, 15, 0, 0, 0, 0, time.UTC), false)

	if _, _, err := c.Collection(ctx, 10); err != nil {
		t.Fatalf("cold read: %v", err)
	}
	c.WaitRefreshes()
	first := hits.Load()
	if first != 1 {
		t.Fatalf("requests for the cold fetch = %d, want 1", first)
	}
	for i := 0; i < 4; i++ {
		_, _, _ = c.Collection(ctx, 10)
		c.WaitRefreshes()
	}
	if got := hits.Load(); got != first {
		t.Fatalf("TMDB collection requests after the failed detail list = %d, want %d", got, first)
	}
}

// An existing film without a collection is linked from the stored part list
// without asking TMDB.
func TestCollectionReadRepairsUnlinkedFilmFromStoredList(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	c, db, hits := newCountingCollectionCatalog(t, now)
	seedStoredCollectionList(t, ctx, db, 10, "Saga Collection", now, core.MovieKey(550), core.MovieKey(552))
	seedCollectionFilm(t, ctx, c, 550, "Fjord Harbor", time.Date(1999, 10, 15, 0, 0, 0, 0, time.UTC), false)
	seedCollectionFilm(t, ctx, c, 552, "Saga Two", time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC), false)
	setCollectionLink(t, ctx, db, core.MovieKey(550), 10, "Saga Collection")

	if _, parts, err := c.Collection(ctx, 10); err != nil || len(parts) != 1 {
		t.Fatalf("collection before repair: %d parts, %v", len(parts), err)
	}
	c.WaitRefreshes()

	if got := hits.Load(); got != 0 {
		t.Fatalf("TMDB collection requests for the stored-list repair = %d, want 0", got)
	}
	if id, name := collectionLink(t, ctx, db, core.MovieKey(552)); id != 10 || name != "Saga Collection" {
		t.Fatalf("repaired link = %d %q, want 10 %q", id, name, "Saga Collection")
	}
	if _, parts, err := c.Collection(ctx, 10); err != nil || len(parts) != 2 {
		t.Fatalf("collection after repair: %d parts, %v", len(parts), err)
	}
}

// Two stored lists that both name a film must not take it from each other on
// read-time repair; another collection's film is left to the daily refresh.
func TestCollectionRepairLeavesFilmInAnotherCollection(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	c, db, hits := newCountingCollectionCatalog(t, now)
	seedStoredCollectionList(t, ctx, db, 10, "Saga Collection", now, core.MovieKey(550), core.MovieKey(552), core.MovieKey(560))
	seedStoredCollectionList(t, ctx, db, 11, "Other Collection", now, core.MovieKey(553), core.MovieKey(560))
	seedCollectionFilm(t, ctx, c, 550, "Fjord Harbor", time.Date(1999, 10, 15, 0, 0, 0, 0, time.UTC), false)
	seedCollectionFilm(t, ctx, c, 552, "Saga Two", time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC), false)
	seedCollectionFilm(t, ctx, c, 553, "Third Part", time.Date(2002, 1, 1, 0, 0, 0, 0, time.UTC), false)
	seedCollectionFilm(t, ctx, c, 560, "Shared Film", time.Date(2003, 1, 1, 0, 0, 0, 0, time.UTC), false)
	setCollectionLink(t, ctx, db, core.MovieKey(550), 10, "Saga Collection")
	setCollectionLink(t, ctx, db, core.MovieKey(552), 10, "Saga Collection")
	setCollectionLink(t, ctx, db, core.MovieKey(553), 11, "Other Collection")

	for i := 0; i < 3; i++ {
		for _, id := range []int64{10, 11} {
			if _, _, err := c.Collection(ctx, id); err != nil {
				t.Fatalf("read %d round %d: %v", id, i+1, err)
			}
			c.WaitRefreshes()
		}
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("TMDB collection requests = %d, want 0", got)
	}
	if id, name := collectionLink(t, ctx, db, core.MovieKey(560)); name != "Saga Collection" || id != 10 {
		t.Fatalf("shared film link = %d %q, want 10 %q", id, name, "Saga Collection")
	}
	for key, want := range map[core.RatingKey]int64{
		core.MovieKey(550): 10,
		core.MovieKey(552): 10,
		core.MovieKey(553): 11,
		core.MovieKey(560): 10,
	} {
		if id, _ := collectionLink(t, ctx, db, key); id != want {
			t.Fatalf("%s collection = %d, want %d", key, id, want)
		}
	}
}
