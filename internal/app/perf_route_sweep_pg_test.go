package app

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterconfig"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/perfharness"
	"github.com/braedonsaunders/ether/internal/store"
)

const routeSweepPGFixtureDigestEnv = "ETHER_ROUTE_SWEEP_PG_FIXTURE_DIGEST"

func routeSweepPGFixtureURL(t *testing.T, name string) string {
	t.Helper()
	raw := os.Getenv(PerfGatePGEnv)
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		t.Fatalf("%s must be a PostgreSQL URL", PerfGatePGEnv)
	}
	u.Path, u.RawPath = "/ether_gate_"+name+"_fixture", ""
	query := u.Query()
	query.Set("search_path", "public")
	u.RawQuery = query.Encode()
	return u.String()
}

// The dump includes sealed cluster settings. Use the same synthetic key on
// the builder and each shard so no credential key needs to travel with it.
func installRouteSweepPGFixtureKey(t *testing.T, dir, name string) {
	t.Helper()
	key := sha256.Sum256([]byte("ether disposable route sweep fixture: " + name))
	if err := config.InstallCredentialKey(dir, key[:]); err != nil {
		t.Fatal(err)
	}
}

// TestBuildRouteSweepPostgresFixtures prepares both scales for the CI dump
// step. Credentials and replay-specific state are minted on the shard.
func TestBuildRouteSweepPostgresFixtures(t *testing.T) {
	if os.Getenv("ETHER_ROUTE_SWEEP_BUILD_PG_FIXTURES") != "1" {
		t.Skip("requires disposable PostgreSQL fixture databases")
	}
	small, large := routeSweepScales("large")
	for name, scale := range map[string]perfharness.Scale{"route_small": small, "route_large": large} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			dir := t.TempDir()
			start := time.Now()
			installRouteSweepPGFixtureKey(t, dir, name)
			configurePerfScale(t, dir, true, nil)
			seedRouteSweepSQLiteFixture(t, ctx, dir, scale)
			t.Logf("%s: generated %d catalogue rows in %s", name, scale.Rows(), time.Since(start).Round(time.Millisecond))

			start = time.Now()
			databaseURL := routeSweepPGFixtureURL(t, name)
			err := clusterconfig.Init(store.WithDisposablePostgresCopy(ctx), clusterconfig.InitOptions{
				DataDir: dir, DatabaseURL: databaseURL, RequireEmpty: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("%s: bulk loaded PostgreSQL in %s", name, time.Since(start).Round(time.Millisecond))

			start = time.Now()
			db, err := store.OpenPostgresMonitor(databaseURL)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			// Collect stats after COPY, index creation, restore hooks and
			// shared settings writes have finished.
			if _, err := db.ExecContext(ctx, "ANALYZE"); err != nil {
				t.Fatalf("analyzing built PostgreSQL fixture: %v", err)
			}
			t.Logf("%s: analyzed PostgreSQL in %s", name, time.Since(start).Round(time.Millisecond))
		})
	}
}

func seedRouteSweepSQLiteFixture(t *testing.T, ctx context.Context, dir string, scale perfharness.Scale) {
	t.Helper()
	db, err := store.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := perfharness.GeneratePostgresFixture(ctx, db, scale, perfGateNow()); err != nil {
		t.Fatal(err)
	}
	// SQLite staging is consumed by COPY. The SQLite artifact path analyzes
	// its own fully seeded database and fingerprints its planner statistics.
	if err := seedRouteSweep(ctx, db, scale); err != nil {
		t.Fatal(err)
	}
}

func openRouteSweepPGFixture(t *testing.T, ctx context.Context, dir, name string) []perfharness.Viewer {
	t.Helper()
	databaseURL := routeSweepPGFixtureURL(t, name)
	db, err := store.OpenPostgresMonitor(databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	viewers, err := perfharness.MintCredentials(ctx, db, perfharness.RestrictedViewer+1)
	if err != nil {
		t.Fatal(fmt.Errorf("minting credentials in restored %s fixture: %w", name, err))
	}
	cfg, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	if err := cfg.Update(func(c *config.Config) error {
		c.Database = config.Database{Driver: config.DatabasePostgres, URL: databaseURL, Mode: config.DatabaseModeCluster}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return viewers
}
