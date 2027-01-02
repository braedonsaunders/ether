package plex

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/jackc/pgx/v5/pgconn"
)

type postgresCollectionRecommender struct {
	fakeRecommender
	catalog *catalog.Catalog
}

func (r postgresCollectionRecommender) HomeHubs(ctx context.Context, _ *core.User, limit int) ([]core.Hub, error) {
	page, err := r.catalog.Browse(ctx, core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie}, Sort: core.SortTitle, Limit: limit})
	if err != nil {
		return nil, err
	}
	return []core.Hub{{ID: "fixture.movies", Title: "Fictional movies", Type: core.TypeMovie, Promoted: true, Items: page.Items}}, nil
}

func TestPostgresCollectionsSharedMemory(t *testing.T) {
	mode := os.Getenv("ETHER_TEST_PG_COLLECTION_SHM")
	if mode == "" {
		t.Skip("requires a dedicated PostgreSQL container (ETHER_TEST_PG_COLLECTION_SHM=tiny, retry, or default)")
	}
	tiny := mode == "tiny" || mode == "retry"
	ctx := t.Context()
	seed := store.OpenTest(t)
	seed.SetMaxOpenConns(1)
	if _, err := seed.ExecContext(ctx, "SET max_parallel_workers_per_gather = 0"); err != nil {
		t.Fatal(err)
	}
	var schema string
	if err := seed.QueryRowContext(ctx, "SELECT current_schema()").Scan(&schema); err != nil {
		t.Fatal(err)
	}
	titleCount := 60000
	if count := os.Getenv("ETHER_TEST_PG_COLLECTION_TITLES"); count != "" {
		var err error
		titleCount, err = strconv.Atoi(count)
		if err != nil || titleCount < 100 {
			t.Fatal("ETHER_TEST_PG_COLLECTION_TITLES must be an integer of at least 100")
		}
	}
	// The fixture has thousands of title-specific trigger locks. Keep each
	// seed transaction below PostgreSQL's lock table capacity.
	for first := 1; first <= titleCount; first += 1000 {
		last := min(first+999, titleCount)
		if _, err := seed.ExecContext(ctx, `INSERT INTO catalog_titles(key,type,tmdb_id,title,sort_title,released_ts,browsable,detail,content_rating,enforcement_rating,content_rating_rank)
			SELECT CAST(? AS BIGINT)+i,'movie',i,'Fictional Film '||i,'fictional film '||i,1600000000,1,1,
				CASE WHEN i%2=0 THEN 'PG' ELSE 'R' END, CASE WHEN i%2=0 THEN 'PG' ELSE 'R' END,
				CASE WHEN i%2=0 THEN CAST(? AS INTEGER) ELSE CAST(? AS INTEGER) END
			FROM generate_series(CAST(? AS INTEGER),CAST(? AS INTEGER)) i`,
			core.MovieKey(0), int(contentrating.EnforceLevelOf("PG")), int(contentrating.EnforceLevelOf("R")), first, last); err != nil {
			t.Fatalf("seed titles %d to %d: %v", first, last, err)
		}
		for _, query := range []string{
			`INSERT INTO catalog_genres(key,genre) SELECT key,CASE WHEN tmdb_id%2=0 THEN 'Fictional Genre '||tmdb_id%10 ELSE 'Restricted Genre' END FROM catalog_titles WHERE key BETWEEN ? AND ?`,
			`INSERT INTO catalog_studios(key,studio) SELECT key,CASE WHEN tmdb_id%2=0 THEN 'Fictional Studio '||tmdb_id%20 ELSE 'Restricted Studio' END FROM catalog_titles WHERE key BETWEEN ? AND ?`,
			`INSERT INTO catalog_countries(key,country) SELECT key,CASE WHEN tmdb_id%2=0 THEN 'CA' ELSE 'GB' END FROM catalog_titles WHERE key BETWEEN ? AND ?`,
		} {
			if _, err := seed.ExecContext(ctx, query, core.MovieKey(int64(first)), core.MovieKey(int64(last))); err != nil {
				t.Fatalf("seed facets %d to %d: %v", first, last, err)
			}
		}
	}
	const collectionCount, members = 1052, 224
	for _, step := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO collections_specs(id,spec_json,browse_type,browse_mode,last_built_at,build_hash,item_count)
			SELECT i, json_build_object('name','Fictional Set '||i,'mediaType','movie','sources',json_build_array(json_build_object('kind','catalog')),
				'refresh','daily','browseInApps',true,'limit',225)::text,'movie',2,1600000000,'fixture',?
			FROM generate_series(1,?) i`, []any{members, collectionCount}},
		{`INSERT INTO collections_members(spec_id,pos,key)
			SELECT i,j,CAST(? AS BIGINT)+((i-1)*?+j-1)%?+1
			FROM generate_series(1,?) i CROSS JOIN generate_series(1,?) j`,
			[]any{core.MovieKey(0), members, titleCount, collectionCount, members}},
		{`ANALYZE catalog_titles`, nil},
		{`ANALYZE collections_specs`, nil},
		{`ANALYZE collections_members`, nil},
	} {
		if _, err := seed.ExecContext(ctx, step.sql, step.args...); err != nil {
			t.Fatalf("seed collections: %v", err)
		}
	}
	// The direct inserts do not run the catalogue's commit worker.
	if err := catalog.RebuildLibraryCounts(ctx, seed, time.Now()); err != nil {
		t.Fatalf("publish fixture tallies: %v", err)
	}
	dsn, err := url.Parse(os.Getenv(store.TestPostgresEnv))
	if err != nil {
		t.Fatal("invalid test PostgreSQL URL")
	}
	q := dsn.Query()
	q.Set("search_path", schema)
	if tiny {
		q.Set("max_parallel_workers_per_gather", "2")
		q.Set("max_parallel_maintenance_workers", "3")
	}
	dsn.RawQuery = q.Encode()
	db, _, err := store.OpenWith(ctx, store.Options{URL: dsn.String()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cfg := config.Catalog{HideFranchiseCollections: true}
	cat, err := catalog.New(db, nil, cfg, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	cols, err := collections.New(db, cat, nil, collections.WithCatalogConfig(func() config.Catalog { return cfg }))
	if err != nil {
		t.Fatal(err)
	}
	limited := friendUser
	limited.MaxContentRating = "PG-13"
	active := func(_ context.Context, id int64) (*core.User, error) {
		if id == limited.ID {
			return &limited, nil
		}
		return &ownerUser, nil
	}
	recommend := &postgresCollectionRecommender{catalog: cat}
	exp := experience.NewDirectService(experience.ServiceDeps{
		Active: active, Catalog: cat, Collections: cols, Franchises: cat, CollectionMemberCounts: cat.CollectionMemberCounts,
		Recommender: recommend,
		FacetFilter: cat.FacetFilter,
		PageExclusions: func(context.Context, *core.User, core.MediaType) experience.LibraryPageExclusions {
			return experience.LibraryPageExclusions{AvailabilityInSQL: true}
		},
		Libraries:  []experience.Library{{ID: 1, Type: core.TypeMovie}},
		Visibility: experience.Visibility{SectionFor: func(core.MediaType) (int, bool) { return 1, true }},
	})
	f := newFixture(func(d *testServerDeps) {
		d.Experience = exp
		setDepsAuth(d, &fakeAuth{users: map[string]core.User{ownerToken: ownerUser, friendToken: limited}})
	})
	t.Cleanup(func() { _ = f.srv.Close() })

	pools := []struct {
		name string
		db   *sql.DB
	}{
		{"primary", db},
		{"background", store.BackgroundDB(db)},
		{"catalogue", store.CatalogueReader(store.WithCatalogueRead(ctx), db)},
	}
	checkWorkers := func(want int) {
		t.Helper()
		for _, pool := range pools {
			var n int
			if err := pool.db.QueryRowContext(ctx, "SHOW max_parallel_workers_per_gather").Scan(&n); err != nil || n != want {
				t.Errorf("%s query workers = %d, want %d: %v", pool.name, n, want, err)
			}
			if tiny {
				if err := pool.db.QueryRowContext(ctx, "SHOW max_parallel_maintenance_workers").Scan(&n); err != nil || n != 3 {
					t.Errorf("%s maintenance workers = %d, want 3: %v", pool.name, n, err)
				}
			}
		}
	}
	checkWorkers(2)
	if mode == "retry" {
		checkPostgresIndexSharedMemoryRetry(t, db)
		checkWorkers(2)
		return
	}

	if tiny {
		for _, pool := range pools {
			forceParallelFixturePlans(t, pool.db)
		}
	}

	paths := []struct {
		label, path, token string
		count              int
	}{
		{"collections-30", "/library/sections/1/collections?includeCollections=1&X-Plex-Container-Start=0&X-Plex-Container-Size=30", ownerToken, 30},
		{"collections-0", "/library/sections/1/collections?includeCollections=1&X-Plex-Container-Start=0&X-Plex-Container-Size=0", ownerToken, 0},
		{"genre", "/library/sections/1/genre", friendToken, -1},
		{"studio", "/library/sections/1/studio", friendToken, -1},
		{"country", "/library/sections/1/country", friendToken, -1},
		{"home", "/hubs/promoted?contentDirectoryID=1&count=12", ownerToken, -2},
	}
	for round := range 15 {
		var group sync.WaitGroup
		begin := make(chan struct{})
		for i, route := range paths {
			group.Go(func() {
				<-begin
				ctx, stats := store.WithQueryStats(t.Context())
				req := httptest.NewRequestWithContext(ctx, "GET", route.path, nil)
				req.RemoteAddr = "192.168.1.50:51000"
				req.Header.Set("X-Plex-Token", route.token)
				req.Header.Set("X-Plex-Client-Identifier", "fixture-"+strconv.Itoa(i))
				req.Header.Set("Accept", "application/json")
				response := httptest.NewRecorder()
				start := time.Now()
				f.srv.ServeHTTP(response, req)
				t.Logf("titles=%d round=%d %s HTTP %d elapsed=%s db=%s statements=%d",
					titleCount, round, route.label, response.Code, time.Since(start).Round(time.Millisecond),
					stats.DBTime().Round(time.Millisecond), stats.Queries())
				if response.Code != 200 {
					t.Errorf("%s: HTTP %d", route.label, response.Code)
					return
				}
				mc := decodeShelfContainer(t, response.Body.Bytes())
				if route.count == -2 {
					if len(mc.Hub) == 0 {
						t.Error("home: expected a promoted hub")
					}
				} else if route.count == -1 {
					if len(mc.Directory) == 0 {
						t.Errorf("%s: expected visible filter choices", route.label)
					}
					for _, entry := range mc.Directory {
						if strings.HasPrefix(entry.Title, "Restricted ") || entry.Key == "GB" || entry.Title == "United Kingdom" {
							t.Errorf("%s: restricted choice %q", route.label, entry.Title)
						}
					}
				} else if mc.TotalSize == nil || *mc.TotalSize != collectionCount || len(mc.Metadata) != route.count {
					t.Errorf("%s: wrong collection total or page length (cards=%d, want %d)", route.label, len(mc.Metadata), route.count)
				}
			})
		}
		close(begin)
		group.Wait()
	}
	if tiny {
		checkWorkers(0)
	} else {
		checkWorkers(2)
	}
}

// Apply the fixture's eager planner settings to page connections only.
// Migrations use the normal planner, including their own transactions.
func forceParallelFixturePlans(t *testing.T, db *sql.DB) {
	t.Helper()
	places := min(db.Stats().MaxOpenConnections, 6)
	db.SetMaxOpenConns(places)
	db.SetMaxIdleConns(places)
	var conns []*sql.Conn
	defer func() {
		for _, conn := range conns {
			conn.Close()
		}
	}()
	for range places {
		conn, err := db.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, conn)
		if _, err := conn.ExecContext(t.Context(), `SET parallel_setup_cost = 0;
			SET parallel_tuple_cost = 0;
			SET min_parallel_table_scan_size = 0;
			SET min_parallel_index_scan_size = 0;
			SET work_mem = '24MB';
			DISCARD PLANS`); err != nil {
			t.Fatal(err)
		}
	}
}

// The retry row needs a /dev/shm smaller than the DSM segment requested
// by PostgreSQL's parallel index build. The fixture uses 256 KiB.
func checkPostgresIndexSharedMemoryRetry(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := t.Context()
	conn, err := store.BackgroundDB(db).Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	exec := func(query string) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	exec("SET min_parallel_table_scan_size = 0; SET min_parallel_index_scan_size = 0")
	const index = "fixture_retry_index"
	const definition = "collections_members (key, spec_id)"
	_, err = conn.ExecContext(ctx, "CREATE INDEX CONCURRENTLY "+index+" ON "+definition)
	var pg *pgconn.PgError
	if !errors.As(err, &pg) || pg.Code != "53100" || pg.File != "dsm_impl.c" {
		t.Fatalf("the parallel build must hit the shared-memory limit, got %v", err)
	}
	t.Logf("raw parallel index build: SQLSTATE %s, %s:%s", pg.Code, pg.File, pg.Routine)

	if err := store.BuildPostgresIndex(ctx, conn, index, definition); err != nil {
		t.Fatal(err)
	}
	if valid, err := store.PostgresIndexValid(ctx, conn, index); err != nil || !valid {
		t.Fatalf("serial replacement index: valid=%t, err=%v", valid, err)
	}
	assertWorkers := func() {
		t.Helper()
		var workers int
		if err := conn.QueryRowContext(ctx, "SHOW max_parallel_maintenance_workers").Scan(&workers); err != nil || workers != 3 {
			t.Fatalf("restored maintenance workers=%d, err=%v", workers, err)
		}
	}
	assertWorkers()

	// Raise a separate disk-full SQLSTATE on the serial retry, without
	// consuming this test database's disk. The initial parallel attempt
	// hits the same DSM limit as the control above.
	exec(`CREATE FUNCTION fixture_index_key(k BIGINT) RETURNS BIGINT
		LANGUAGE plpgsql IMMUTABLE PARALLEL SAFE AS $$
		BEGIN
			IF current_setting('max_parallel_maintenance_workers') = '0' THEN
				RAISE 'fixture storage exhausted' USING ERRCODE='53100';
			END IF;
			RETURN k;
		END $$`)
	err = store.BuildPostgresIndex(ctx, conn, "fixture_retry_disk_error", "collections_members (fixture_index_key(key), spec_id)")
	pg = nil
	if !errors.As(err, &pg) || pg.Code != "53100" || pg.Message != "fixture storage exhausted" {
		t.Fatalf("expected the retry's disk-full error, got %v", err)
	}
	t.Logf("serial retry preserved the disk-full error: SQLSTATE %s, %s:%s", pg.Code, pg.File, pg.Routine)
	assertWorkers()
}
