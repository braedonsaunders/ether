package plex

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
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
		t.Skip("requires a dedicated PostgreSQL container (ETHER_TEST_PG_COLLECTION_SHM=tiny, retry, default, or baseline)")
	}
	tiny := mode == "tiny" || mode == "retry"
	ctx := t.Context()
	seed := store.OpenTest(t)
	var schema string
	if err := seed.QueryRowContext(ctx, "SELECT current_schema()").Scan(&schema); err != nil {
		t.Fatal(err)
	}
	const titleCount, collectionCount, members = 60000, 1052, 224
	for _, step := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO catalog_titles(key,type,tmdb_id,title,sort_title,released_ts,browsable)
			SELECT CAST(? AS BIGINT)+i,'movie',i,'Fictional Film '||i,'fictional film '||i,1600000000,1 FROM generate_series(1,?) i`,
			[]any{core.MovieKey(0), titleCount}},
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
			t.Fatal(err)
		}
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
		q.Set("parallel_setup_cost", "0")
		q.Set("parallel_tuple_cost", "0")
		q.Set("min_parallel_table_scan_size", "0")
		q.Set("min_parallel_index_scan_size", "0")
		q.Set("work_mem", "24MB")
	}
	dsn.RawQuery = q.Encode()
	db, _, err := store.OpenWith(ctx, store.Options{URL: dsn.String()})
	if err != nil {
		var pg *pgconn.PgError
		if !tiny || !errors.As(err, &pg) || pg.Code != "53100" {
			t.Fatal(err)
		}
		t.Errorf("startup: %v", err)
		// The seed connection already migrated the schema. Let the app
		// exercise the same driver even when startup hit the limit.
		db, err = sql.Open(store.PostgresDriverName, dsn.String())
		if err != nil {
			t.Fatal(err)
		}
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
	active := func(context.Context, int64) (*core.User, error) { return &ownerUser, nil }
	recommend := &postgresCollectionRecommender{catalog: cat}
	exp := experience.NewDirectService(experience.ServiceDeps{
		Active: active, Catalog: cat, Collections: cols, Franchises: cat, CollectionMemberCounts: cat.CollectionMemberCounts,
		Recommender: recommend,
		Libraries:   []experience.Library{{ID: 1, Type: core.TypeMovie}},
		Visibility:  experience.Visibility{SectionFor: func(core.MediaType) (int, bool) { return 1, true }},
	})
	f := newFixture(func(d *testServerDeps) { d.Experience = exp })
	t.Cleanup(func() { _ = f.srv.Close() })

	// Observe connection settings independently of HTTP error handling.
	for _, pool := range []struct {
		name string
		db   *sql.DB
	}{
		{"primary", db},
		{"background", store.BackgroundDB(db)},
		{"catalogue", store.CatalogueReader(store.WithCatalogueRead(ctx), db)},
	} {
		for _, setting := range []string{"max_parallel_workers_per_gather", "max_parallel_maintenance_workers"} {
			var n int
			if err := pool.db.QueryRowContext(ctx, "SHOW "+setting).Scan(&n); err != nil {
				t.Errorf("%s %s: %v", pool.name, setting, err)
				continue
			}
			t.Logf("%s %s=%d", pool.name, setting, n)
			switch setting {
			case "max_parallel_workers_per_gather":
				if mode != "baseline" && n != 0 {
					t.Errorf("%s %s=%d, want 0", pool.name, setting, n)
				}
			case "max_parallel_maintenance_workers":
				if tiny && n != 3 {
					t.Errorf("%s %s=%d, want the configured 3", pool.name, setting, n)
				}
			}
		}
	}

	paths := []struct{ label, path string }{
		{"collections-30", "/library/sections/1/collections?includeCollections=1&X-Plex-Container-Start=0&X-Plex-Container-Size=30"},
		{"collections-0", "/library/sections/1/collections?includeCollections=1&X-Plex-Container-Start=0&X-Plex-Container-Size=0"},
		{"home", "/hubs/promoted"},
		{"library", "/library/sections/1/all?X-Plex-Container-Start=0&X-Plex-Container-Size=30"},
		{"search", "/hubs/search?query=Fictional%20Film%202023"},
	}
	for _, route := range paths {
		if tiny && route.label != "collections-30" && route.label != "collections-0" {
			continue
		}
		t.Run(route.label, func(t *testing.T) {
			rounds := 3
			if tiny {
				rounds = 1
			}
			for round := range rounds {
				var group sync.WaitGroup
				begin := make(chan struct{})
				for i := 0; i < 3; i++ {
					group.Go(func() {
						<-begin
						ctx, stats := store.WithQueryStats(t.Context())
						stats.TrackAllStatements()
						req := httptest.NewRequestWithContext(ctx, "GET", route.path, nil)
						req.RemoteAddr = "192.168.1.50:51000"
						req.Header.Set("X-Plex-Token", ownerToken)
						req.Header.Set("X-Plex-Client-Identifier", "client-1")
						req.Header.Set("Accept", "application/json")
						response := httptest.NewRecorder()
						start := time.Now()
						f.srv.ServeHTTP(response, req)
						elapsed := time.Since(start).Round(time.Millisecond)
						t.Logf("round=%d status=%d elapsed=%s db=%s statements=%d dbrows=%d bytes=%d", round, response.Code,
							elapsed, stats.DBTime().Round(time.Millisecond), stats.Queries(), stats.Rows(), response.Body.Len())
						if route.label == "collections-30" && i == 0 {
							statements := stats.Statements()
							for _, statement := range statements[:min(len(statements), 2)] {
								t.Logf("round=%d DB statement %s, %d rows: %.100s", round, statement.Time.Round(time.Millisecond),
									statement.Rows, strings.Join(strings.Fields(statement.SQL), " "))
							}
						}
						if response.Code != 200 {
							t.Errorf("request failed: HTTP %d", response.Code)
							return
						}
						mc := decodeShelfContainer(t, response.Body.Bytes())
						switch route.label {
						case "collections-30", "collections-0":
							want := 30
							if route.label == "collections-0" {
								want = 0
							}
							if mc.TotalSize == nil || *mc.TotalSize != collectionCount || len(mc.Metadata) != want {
								t.Errorf("wrong collection total or page length (cards=%d, want %d)", len(mc.Metadata), want)
							}
						case "home", "search":
							if len(mc.Hub) == 0 {
								t.Error("no hubs")
							}
						case "library":
							if len(mc.Metadata) != 30 {
								t.Errorf("library cards=%d, want 30", len(mc.Metadata))
							}
						}
					})
				}
				close(begin)
				group.Wait()
			}
		})
	}
	if mode != "baseline" {
		measurePostgresCollectionMaintenance(t, db, dsn.String(), collectionCount*members, tiny)
	}
	if mode == "retry" {
		checkPostgresIndexSharedMemoryRetry(t, db)
	}
}

func measurePostgresCollectionMaintenance(t *testing.T, db *sql.DB, dsn string, memberCount int, tiny bool) {
	t.Helper()
	ctx := t.Context()
	if _, err := db.ExecContext(ctx, `ALTER TABLE collections_members SET (parallel_workers = 2)`); err != nil {
		t.Fatal(err)
	}

	// Reproduce the previous policy in a private connection that no other
	// request uses, with the same data and server caches as the serial run.
	baseline, err := sql.Open(store.PostgresDriverName, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer baseline.Close()
	baseline.SetMaxOpenConns(1)
	previous, err := baseline.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer previous.Close()
	if _, err := previous.ExecContext(ctx, `SET max_parallel_workers_per_gather = 2`); err != nil {
		t.Fatal(err)
	}
	serial, err := store.BackgroundDB(db).Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer serial.Close()

	check := func(label string, err error) {
		t.Helper()
		var pg *pgconn.PgError
		if err != nil && label == "parallel" && errors.As(err, &pg) && pg.Code == "53100" && pg.File == "dsm_impl.c" {
			t.Logf("%s SQLSTATE %s: %s", label, pg.Code, pg.Message)
			return
		}
		if err != nil {
			t.Errorf("%s: %v", label, err)
		}
	}
	join := `SELECT COUNT(*) FROM collections_members m JOIN catalog_titles t ON m.key=t.key`
	for trial := range 3 {
		for _, entry := range []struct {
			label string
			conn  *sql.Conn
		}{{"parallel", previous}, {"serial", serial}} {
			start := time.Now()
			var n int
			err := entry.conn.QueryRowContext(ctx, join).Scan(&n)
			t.Logf("background %s round=%d elapsed=%s count=%d", entry.label, trial, time.Since(start).Round(time.Millisecond), n)
			check(entry.label, err)
			if err == nil && n != memberCount {
				t.Errorf("%s background count=%d, want %d", entry.label, n, memberCount)
			}
		}
	}
	for trial := range 3 {
		for _, entry := range []struct {
			label string
			conn  *sql.Conn
		}{{"parallel", previous}, {"serial", serial}} {
			index := fmt.Sprintf("fixture_upgrade_%s_%d", entry.label, trial)
			start := time.Now()
			err := store.BuildPostgresIndex(ctx, entry.conn, index, "collections_members (key, spec_id)")
			t.Logf("upgrade index %s round=%d elapsed=%s", entry.label, trial, time.Since(start).Round(time.Millisecond))
			check(entry.label, err)
			if _, err := entry.conn.ExecContext(ctx, "DROP INDEX IF EXISTS "+index); err != nil {
				t.Fatal(err)
			}
		}
		if tiny {
			// One index build per setting is enough for the small-memory run.
			break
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
