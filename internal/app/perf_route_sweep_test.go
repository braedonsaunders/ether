package app

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/agent/tools"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/perfharness"
	"github.com/braedonsaunders/ether/internal/personalize"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/catalogue"
	"github.com/braedonsaunders/ether/internal/plugins/studio"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestRouteScalingSweep(t *testing.T) {
	path := os.Getenv("ETHER_ROUTE_SWEEP_REPORT")
	shard := readRouteSweepShard(t)
	if mergeDir := os.Getenv("ETHER_ROUTE_SWEEP_MERGE"); mergeDir != "" {
		small, large := mergeRouteSweepShards(t, mergeDir, shard.total)
		reportRouteSweep(t, path, small, large)
		return
	}
	mode := os.Getenv(PerfGateEnv)
	if *perfGateFlag != "" {
		mode = *perfGateFlag
	}
	if mode == "" || mode == "matrix" {
		t.Skip("use -perf-gate=quick, -perf-gate=large, or -perf-gate=xlarge")
	}
	if shard.total > 1 && path == "" {
		t.Fatal("ETHER_ROUTE_SWEEP_REPORT is required for a sharded sweep")
	}
	if (os.Getenv(routeSweepSQLiteFixturesEnv) == "") != (os.Getenv(routeSweepSQLiteFixtureDigestEnv) == "") {
		t.Fatalf("%s and %s must be set together for a SQLite artifact replay", routeSweepSQLiteFixturesEnv, routeSweepSQLiteFixtureDigestEnv)
	}
	if os.Getenv(routeSweepSQLiteFixturesEnv) != "" && (os.Getenv(PerfGatePGEnv) != "" || os.Getenv(routeSweepPGFixtureDigestEnv) != "") {
		t.Fatal("SQLite route sweep artifacts require the SQLite backend")
	}
	small, large := routeSweepScales(mode)
	var partial *os.File
	if path != "" {
		var err error
		partial, err = os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		defer partial.Close()
		fmt.Fprintln(partial, "| Scale | Surface | Client | Request | Scenario | Cache | Statements | Writes | Write transactions | SQL rows | Est. scan rows | Est. SQLite sort rows | DB time | Status | Issue |")
		fmt.Fprintln(partial, "|---|---|---|---|---|---|---:|---:|---:|---:|---:|---:|---:|---:|---|")
	}
	workerCount := routeSweepWorkerCount(t, shard)
	var reportMu sync.Mutex
	// A SQLite reset may copy the entire catalogue. Keep concurrent resets
	// from competing with the new app's deadline-bound playback store open.
	// Serving and measuring requests still run concurrently.
	var sqliteSetup chan struct{}
	if os.Getenv(PerfGatePGEnv) == "" {
		sqliteSetup = make(chan struct{}, 1)
	}
	replay := func(t *testing.T, name string, scale perfharness.Scale) perfharness.SweepResults {
		var results perfharness.SweepResults
		progress := func(key perfharness.SweepKey, sample perfharness.SweepSample) {
			if partial == nil {
				return
			}
			reportMu.Lock()
			defer reportMu.Unlock()
			rec := sample.Trace
			note := strings.ReplaceAll(strings.Join(strings.Fields(sample.Issue+" "+sample.Skip), " "), "|", "\\|")
			if _, err := fmt.Fprintf(partial, "| %s | %s | %s | %s %s | %s | %s | %d | %d | %d | %d | %d | %d | %s | %d | %s |\n",
				name, key.Surface, key.Client, key.Method, strings.ReplaceAll(key.Pattern, "|", "\\|"),
				strings.ReplaceAll(sample.Shape, "|", "\\|"), key.Phase,
				rec.Queries, rec.Writes, rec.WriteTransactions, rec.Rows, sample.Work.ScanRows, sample.Work.SortRows, rec.DBTime, sample.Status, note); err != nil {
				t.Error(err)
			}
		}
		runPerfScale(t, "route_"+name, scale, false, func(ctx context.Context, initial *App, opts Options, viewers []perfharness.Viewer, _ string) {
			results = replayScalingRoutes(t, ctx, initial, opts, viewers, scale, workerCount, shard, sqliteSetup, progress)
		})
		return results
	}
	var s, l perfharness.SweepResults
	scalesOK := t.Run("scales", func(t *testing.T) {
		t.Run("small", func(t *testing.T) {
			t.Parallel()
			s = replay(t, "small", small)
		})
		t.Run("large", func(t *testing.T) {
			t.Parallel()
			l = replay(t, "large", large)
		})
	})
	if s == nil || l == nil {
		return // A scale already reported its setup failure. Keep the partial report.
	}
	if shard.total > 1 && scalesOK {
		writeRouteSweepShard(t, path, shard, s, l)
	}
	reportRouteSweep(t, path, s, l)
}

func routeSweepScales(mode string) (perfharness.Scale, perfharness.Scale) {
	target := perfharness.LargeScale
	switch {
	case mode == "xlarge":
		target = perfharness.XLargeScale
	case mode == "quick" || testing.Short():
		target = perfharness.SmallScale
	}
	small := target.Divide(10)
	// The captured clients page as deep as 24,000 movies and 6,000
	// episodes. Keep those windows populated even in the quick fixture.
	small.Movies = max(small.Movies, 25_000)
	episodesPerShow := small.SeasonsPerShow * small.EpisodesPerSeason
	openedShows := (6_100 + episodesPerShow - 1) / episodesPerShow
	small.Shows = max(small.Shows, openedShows)
	small.Viewers, small.SweepFactor = 2, 1
	small.HistoryPerViewer /= 10
	small.InProgressPerViewer /= 10
	if target.EpisodeShows > 0 {
		small.EpisodeShows = max(target.EpisodeShows/10, openedShows)
	}
	large := small
	large.Movies *= 10
	large.Shows *= 10
	large.EpisodeShows *= 10
	large.PluginItems *= 10
	// Scale includes the owner in its total even though Viewers excludes it.
	large.Viewers = (small.Viewers+1)*10 - 1
	large.SweepFactor = 10
	return small, large
}

func reportRouteSweep(t *testing.T, path string, small, large perfharness.SweepResults) {
	t.Helper()
	var report bytes.Buffer
	failures := perfharness.CompareRouteSweep(&report, small, large)
	t.Log("\n" + report.String())
	if path != "" {
		if err := finishRouteSweepReport(path, report.Bytes()); err != nil {
			t.Error(err)
		}
		data, err := json.MarshalIndent(failures, "", "  ")
		if err == nil {
			err = finishRouteSweepReport(path+".failures.json", append(data, '\n'))
		}
		if err != nil {
			t.Errorf("writing route sweep failures: %v", err)
		}
	}
	if len(failures) != 0 {
		t.Errorf("%d route/cache pairs failed the scaling sweep", len(failures))
	}
}

// Leave the streamed samples intact until the final report is fully written.
func finishRouteSweepReport(path string, report []byte) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".route-sweep-*.txt")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(report)
	closeErr := file.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(file.Name(), path)
}

func seedRouteSweep(ctx context.Context, db *sql.DB, scale perfharness.Scale) error {
	if err := seedPerfMatrixCatalogue(ctx, db, false, false, scale); err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := seedPerfMatrixLive(ctx, tx, perfGateNow()); err != nil {
		return err
	}
	at := perfGateNow().Unix()
	firstMovie := core.MovieKey(perfharness.SweepAnchorMovie)
	lastMovie := core.MovieKey(perfharness.SweepAnchorMovie + 95)
	// Stock the genre shelf and both Recently Added continuation pages
	// with the same released movies in each catalogue.
	if _, err := tx.ExecContext(ctx, `UPDATE catalog_titles
		SET rating=9.5, vote_count=25000, popularity=1000000, released_ts=?, primary_released_ts=?
		WHERE key BETWEEN ? AND ?`, at-86400, at-86400, firstMovie, lastMovie); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_genres (key,genre)
		SELECT key,'Drama' FROM catalog_titles WHERE key BETWEEN ? AND ?
		ON CONFLICT DO NOTHING`, firstMovie, lastMovie); err != nil {
		return err
	}
	// Pick a cast member with a complete movie page at both sizes.
	if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_credits(key,person_tmdb,name,role,kind,ord,thumb)
		SELECT key,2000000000,'Sweep Cast Member','Lead','cast',-1,'/p.jpg'
		FROM catalog_titles WHERE key BETWEEN ? AND ?`, firstMovie, lastMovie); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE catalog_home_release SET earliest_ts=? WHERE key BETWEEN ? AND ?`,
		at-300*86400, firstMovie, lastMovie); err != nil {
		return err
	}
	// Use the same known, released movies for the studio route at both sizes.
	if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_studios (key,studio)
		SELECT key,? FROM catalog_titles WHERE key BETWEEN ? AND ?`, perfharness.SweepStudio, firstMovie, lastMovie); err != nil {
		return err
	}
	// Both libraries have the same recent playback used by Home and
	// Insights. Grow the older history so Insights still has to seek into
	// its requested window, and Home does not get a different popularity row.
	if _, err := tx.ExecContext(ctx, `INSERT INTO stats_plays
		(id,user_id,rating_key,username,title,platform,device,decision,started,updated,ended,watched_ms,bytes,completed)
		SELECT CASE WHEN t.n=1 THEN 'route-sweep-play' ELSE 'route-sweep-play-' || CAST(t.n AS TEXT) END,
		       u.id,t.key,u.username,t.title,'plex','Sweep fixture','direct',
		       t.ended-60,t.ended,t.ended,60000,1024,1
		FROM auth_users u CROSS JOIN (
			SELECT key,title,n,CASE WHEN n=1 THEN CAST(? AS BIGINT) ELSE CAST(? AS BIGINT) END AS ended
			FROM (
				SELECT key,title,ROW_NUMBER() OVER (ORDER BY key) AS n
				FROM catalog_titles WHERE type='movie' AND adult=0 ORDER BY key LIMIT ?
			) ranked
		) t WHERE u.is_owner=1`, at, at-45*86400, scale.SweepFactor); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return checkRouteSweepFixture(ctx, db, scale)
}

func checkRouteSweepFixture(ctx context.Context, db *sql.DB, scale perfharness.Scale) error {
	for _, axis := range []struct {
		name, query string
		want        int
	}{
		{"catalogue items", "SELECT COUNT(*) FROM catalog_titles", scale.Rows()},
		{"collections", "SELECT COUNT(*) FROM collections_specs", 240 * scale.SweepFactor},
		{"collection members", "SELECT COUNT(*) FROM collections_members", 240*48*scale.SweepFactor + routeSweepAnchorCollectionMembers - 48},
		{"add-on collections", "SELECT COUNT(*) FROM collections_specs WHERE browse_group LIKE 'addon:%'", 80 * scale.SweepFactor},
		{"playlists", "SELECT COUNT(*) FROM state_playlists", 9 * scale.SweepFactor},
		{"owner playlists", "SELECT COUNT(*) FROM state_playlists p JOIN auth_users u ON u.id=p.user_id WHERE u.is_owner=1", 3},
		{"anchor person credits", "SELECT COUNT(*) FROM catalog_credits WHERE person_tmdb=2000000000 AND kind='cast'", 96},
		{"plugin items", "SELECT COUNT(*) FROM plugin_items", scale.PluginItems},
		{"viewers", "SELECT COUNT(*) FROM auth_users", 1 + scale.Viewers},
		{"watch history", "SELECT COUNT(*) FROM state_history", 3 * scale.HistoryPerViewer * scale.SweepFactor},
	} {
		var got int
		if err := db.QueryRowContext(ctx, axis.query).Scan(&got); err != nil {
			return fmt.Errorf("route fixture %s: %w", axis.name, err)
		}
		if got != axis.want {
			return fmt.Errorf("route fixture %s: got %d, want %d", axis.name, got, axis.want)
		}
	}
	return nil
}

// The sweep advances on completion signals. This deadline only diagnoses a
// stuck worker; queue depth and slow fixture disks are not pass criteria.
const routeSweepHangTimeout = perfSweepSettleTimeout

func replayScalingRoutes(t *testing.T, ctx context.Context, initial *App, opts Options, viewers []perfharness.Viewer, scale perfharness.Scale, workerCount int, shard routeSweepShard, sqliteSetup chan struct{}, progress func(perfharness.SweepKey, perfharness.SweepSample)) perfharness.SweepResults {
	t.Helper()
	if len(viewers) < 2 {
		t.Fatal("route sweep requires an owner and a separate viewer")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.Header.Get("X-Api-Key") == "route-sweep-arr" {
			switch r.URL.Path {
			case "/fixture-arr/api/v3/rootfolder":
				_, _ = w.Write([]byte(`[{"id":1,"path":"/fixture/movies"}]`))
				return
			case "/fixture-arr/api/v3/qualityprofile":
				_, _ = w.Write([]byte(`[{"id":1,"name":"Fixture quality"}]`))
				return
			case "/fixture-arr/api/v3/tag", "/fixture-arr/api/v3/movie":
				_, _ = w.Write([]byte(`[]`))
				return
			}
		}
		initial.Handler().ServeHTTP(w, r)
	}))
	defer server.Close()
	initial.frontends.start(ctx, server.Listener.Addr())
	mcpArgs, err := seedRouteSweepMCP(ctx, initial, viewers, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	if err := seedRouteSweepApp(ctx, initial, viewers[0], scale.SweepFactor); err != nil {
		t.Fatal(err)
	}
	port := server.Listener.Addr().(*net.TCPAddr).Port
	runner := perfharness.NewRunner(port, true, viewers)
	defer runner.Close()
	runner.SetRequestTime(perfGateNow())
	runner.SetTimeout(routeSweepHangTimeout)
	surfaces := map[string]bool{
		"plex": true, "jellyfin": true, "emby": true, "vela": true, "console": true,
	}
	inventory := perfMatrixInventory(t, initial, surfaces, nil, true)
	checkReplicaRoutes := func(a *App) error {
		routes, err := perfMountedFrontendRoutes(a, surfaces)
		if err != nil {
			return err
		}
		for _, surface := range slices.Sorted(maps.Keys(routes)) {
			if !slices.Equal(routes[surface], inventory[surface]) {
				return fmt.Errorf("%s frontend routes differ from the scale's fixture inventory", surface)
			}
		}
		return nil
	}
	if initial.extendRT == nil || initial.extendRT.tools == nil {
		t.Fatal("MCP tools are unavailable")
	}
	var readTools []perfharness.SweepTool
	for _, tool := range initial.extendRT.tools.Visible(ctx, tools.Principal{
		ViewerID: viewers[0].ID, IsOwner: true, Surface: "mcp", Scopes: []string{"read"},
	}) {
		var schema map[string]any
		if err := json.Unmarshal(tool.InputSchema, &schema); err != nil {
			t.Fatal(err)
		}
		readTools = append(readTools, perfharness.SweepTool{Name: tool.Name, Schema: schema, FixtureArgs: mcpArgs[tool.Name]})
	}
	if len(readTools) == 0 {
		t.Fatal("MCP read tool inventory is empty")
	}
	var closeWorkers []func()
	defer func() {
		for _, closeWorker := range closeWorkers {
			closeWorker()
		}
	}()
	stats := &routeSweepSetupStats{}
	setup := func() ([]perfharness.SweepWorker, error) {
		start := time.Now()
		defer func() { stats.workersReady.Store(int64(time.Since(start))) }()
		settleCtx, cancel := context.WithTimeout(ctx, routeSweepHangTimeout)
		defer cancel()
		if err := initial.waitForIdle(settleCtx); err != nil {
			return nil, fmt.Errorf("waiting for fixture background work: %w", err)
		}
		database := initial.cfg.Read().Database.URL
		if os.Getenv(PerfGatePGEnv) == "" {
			var busy, log, checkpointed int
			if err := initial.db.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &log, &checkpointed); err != nil {
				return nil, err
			}
			if busy != 0 {
				return nil, fmt.Errorf("fixture WAL checkpoint did not finish")
			}
		}
		initial.Close()
		makeClone, err := routeSweepSnapshot(t, ctx, opts.DataDir, database)
		if err != nil {
			return nil, err
		}
		planDir := t.TempDir()
		planURL, restorePlan, err := makeClone(planDir, workerCount)
		if err != nil {
			return nil, err
		}
		if err := withRouteSweepSetup(ctx, sqliteSetup, func() error {
			_, err := restorePlan()
			return err
		}); err != nil {
			return nil, err
		}
		// Plan inspection and table counts must not warm the serving clones.
		var planDB *sql.DB
		if planURL == "" {
			planDB, err = store.OpenSQLiteReader(filepath.Join(planDir, "ether.db"), 1)
		} else {
			planDB, err = store.OpenPostgresMonitor(planURL)
		}
		if err != nil {
			return nil, err
		}
		closeWorkers = append(closeWorkers, func() { planDB.Close() })
		plans := newRouteSweepPlans(planDB)
		workers := make([]perfharness.SweepWorker, 0, workerCount)
		for n := range workerCount {
			workerDir := t.TempDir()
			if err := copyRouteSweepFiles(opts.DataDir, workerDir); err != nil {
				return nil, err
			}
			databaseURL, restore, err := makeClone(workerDir, n)
			if err != nil {
				return nil, err
			}
			workerOpts := opts
			workerOpts.DataDir = workerDir
			cfg, err := config.Open(workerDir)
			if err != nil {
				return nil, err
			}
			err = cfg.Update(func(c *config.Config) error {
				c.Database.URL = databaseURL
				return nil
			})
			cfg.Close()
			if err != nil {
				return nil, err
			}
			worker, closeWorker := newRouteSweepWorker(ctx, workerOpts, restore, plans, checkReplicaRoutes, sqliteSetup, stats)
			workers = append(workers, worker)
			closeWorkers = append(closeWorkers, closeWorker)
		}
		return workers, nil
	}
	results, err := runner.SweepRoutes(ctx, viewers[0], viewers[1], inventory, filepath.Join("..", "conform", "profiles"), routeSweepSkips(), readTools, shard.includes, setup, progress)
	t.Logf("route sweep setup (%d workers): %s", workerCount, stats)
	if err != nil {
		t.Error(err)
	}
	if len(results) == 0 {
		t.Error("empty route scaling sweep")
	}
	return results
}

func withRouteSweepSetup(ctx context.Context, slot chan struct{}, setup func() error) error {
	if slot != nil {
		select {
		case slot <- struct{}{}:
			defer func() { <-slot }()
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return setup()
}

func newRouteSweepWorker(ctx context.Context, opts Options, restore func() (routeSweepRestore, error), plans *routeSweepPlans, checkRoutes func(*App) error, sqliteSetup chan struct{}, stats *routeSweepSetupStats) (perfharness.SweepWorker, func()) {
	var serving sync.RWMutex
	var active, current *App
	var stopApp context.CancelFunc
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serving.RLock()
		defer serving.RUnlock()
		if active == nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		active.Handler().ServeHTTP(w, r)
	}))
	closeApp := func() {
		if current != nil {
			stopApp()
			server.CloseClientConnections()
			serving.Lock()
			active = nil
			serving.Unlock()
			current.perf.waitTraces()
			current.Close()
			current = nil
		}
	}
	recent := map[string]PerfTraceRecord{}
	staticClean := false
	return perfharness.SweepWorker{
		Port: server.Listener.Addr().(*net.TCPAddr).Port,
		Cold: func(reuseStatic bool) error {
			if current != nil && staticClean && reuseStatic {
				return nil
			}
			staticClean = false
			coldStart := time.Now()
			appCtx, stop := context.WithCancel(ctx)
			var a *App
			if err := withRouteSweepSetup(ctx, sqliteSetup, func() error {
				closeApp()
				restoreStart := time.Now()
				how, err := restore()
				if err != nil {
					return fmt.Errorf("restoring cold fixture: %w", err)
				}
				stats.restored(how, time.Since(restoreStart))
				a, err = New(appCtx, opts)
				if err != nil {
					return fmt.Errorf("starting cold fixture: %w", err)
				}
				return nil
			}); err != nil {
				stop()
				return err
			}
			current, stopApp = a, stop
			a.catalog.FreezeCacheMinute()
			a.frontends.start(appCtx, server.Listener.Addr())
			if err := checkRoutes(a); err != nil {
				closeApp()
				return fmt.Errorf("cold fixture route inventory: %w", err)
			}
			a.perf.mu.Lock()
			a.perf.asyncTrace = true
			a.perf.sweepCollect = true
			a.perf.sweepSettle = func(wait context.Context) bool { return a.waitForIdle(wait) == nil }
			a.perf.sweepTrace = func(rec PerfTraceRecord) {
				recent[rec.Tag] = rec
			}
			a.perf.mu.Unlock()
			settleCtx, cancel := context.WithTimeout(ctx, routeSweepHangTimeout)
			defer cancel()
			if err := a.waitForIdle(settleCtx); err != nil {
				return fmt.Errorf("waiting for cold fixture startup: %w", err)
			}
			// Startup work can populate different catalogue entries at each
			// scale. Start the measured cold route with a fresh read generation.
			a.catalog.CatalogueSourcesChanged()
			serving.Lock()
			active = a
			serving.Unlock()
			staticClean = reuseStatic
			stats.coldNanos.Add(int64(time.Since(coldStart)))
			return nil
		},
		IssueWebCode: func(ctx context.Context, viewerID int64) (string, error) {
			grants, err := identity.NewGrants(current.db, current.users, time.Hour, nil, current.cfg)
			if err != nil {
				return "", err
			}
			return grants.IssueWebCode(ctx, viewerID)
		},
		Trace: func(tag string) (perfharness.TraceRecord, perfharness.SweepWork, error) {
			current.perf.waitTraces()
			current.perf.mu.Lock()
			rec := recent[tag]
			clear(recent)
			current.perf.mu.Unlock()
			staticClean = staticClean && rec.Tag != "" && !rec.Unsettled && rec.Status < 400 &&
				rec.Reads == 0 && rec.Writes == 0 && rec.WriteTransactions == 0
			trace := perfharness.TraceRecord{
				Registration: rec.Registration, Unsettled: rec.Unsettled, Tag: rec.Tag, Method: rec.Method,
				Status: rec.Status, Queries: rec.Queries, Reads: rec.Reads, Writes: rec.Writes,
				WriteTransactions: rec.WriteTransactions, Rows: rec.Rows, DBTime: rec.DBTime,
			}
			if rec.Unsettled || !isMeasuredSweepTag(rec.Tag) {
				return trace, perfharness.SweepWork{}, nil
			}
			work, err := plans.measure(ctx, rec.Statements)
			return trace, work, err
		},
	}, func() {
		closeApp()
		server.Close()
	}
}

func copyRouteSweepFiles(src, dst string) error {
	return filepath.WalkDir(src, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		switch {
		case entry.IsDir():
			return os.MkdirAll(target, 0o700)
		case strings.HasPrefix(rel, "ether.db") || rel == "trace.jsonl":
			return nil
		case entry.Type() == fs.ModeSymlink:
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		case entry.Type().IsRegular():
			return cloneFile(path, target)
		}
		return nil
	})
}

// routeSweepRestore says how a cold start got its sealed fixture.
type routeSweepRestore int

const (
	// The previous cold life left the database as restored, so it is reused.
	routeSweepReused routeSweepRestore = iota
	// SQLite: a copy-on-write clone of the fixture, the same cost at any size.
	routeSweepCloned
	// SQLite: a byte copy, on a file system without clones.
	routeSweepCopied
	// PostgreSQL: dropped and created again from the sealed template.
	routeSweepRecreated
)

// routeSweepSetupStats is the harness's own per-route setup cost at one scale.
// None of it is part of a route's measurement.
type routeSweepSetupStats struct {
	workersReady                             atomic.Int64
	colds, reused, cloned, copied, recreated atomic.Int64
	restoreNanos, coldNanos                  atomic.Int64
}

func (s *routeSweepSetupStats) restored(how routeSweepRestore, d time.Duration) {
	s.colds.Add(1)
	s.restoreNanos.Add(int64(d))
	switch how {
	case routeSweepReused:
		s.reused.Add(1)
	case routeSweepCloned:
		s.cloned.Add(1)
	case routeSweepCopied:
		s.copied.Add(1)
	case routeSweepRecreated:
		s.recreated.Add(1)
	}
}

func (s *routeSweepSetupStats) String() string {
	text := fmt.Sprintf("workers ready in %s; %d cold starts (%d reused an unchanged database, %d cloned, %d copied, %d recreated); restoring took %s and cold starts %s in total",
		time.Duration(s.workersReady.Load()).Round(time.Millisecond), s.colds.Load(), s.reused.Load(), s.cloned.Load(), s.copied.Load(), s.recreated.Load(),
		time.Duration(s.restoreNanos.Load()).Round(time.Millisecond), time.Duration(s.coldNanos.Load()).Round(time.Millisecond))
	if s.copied.Load() != 0 {
		text += ". This file system has no copy-on-write clones, so each changed database was copied whole: run the sweep on APFS, XFS or btrfs"
	}
	return text
}

type routeSweepClone func(dir string, replica int) (databaseURL string, restore func() (routeSweepRestore, error), err error)

// routeSweepSnapshot seals the fixture once and gives every replica a restore
// that runs before each cold start. A cold start needs the sealed contents,
// not a fresh copy: a replica whose previous cold life changed nothing is
// already the fixture and is reused. Only a changed replica is reset, as a
// copy-on-write clone (SQLite) or from the template (PostgreSQL).
func routeSweepSnapshot(t *testing.T, ctx context.Context, dir, database string) (routeSweepClone, error) {
	if os.Getenv(PerfGatePGEnv) == "" {
		pristine := filepath.Join(t.TempDir(), "pristine.db")
		if err := os.Rename(filepath.Join(dir, "ether.db"), pristine); err != nil {
			return nil, err
		}
		sealed, err := os.Stat(pristine)
		if err != nil {
			return nil, err
		}
		return func(workerDir string, replica int) (string, func() (routeSweepRestore, error), error) {
			live := filepath.Join(workerDir, "ether.db")
			// A restore stamps this past time on the replica. Any write(2)
			// to the file sets its modification time to the present, so a
			// change that reached the file never keeps the stamp, and one
			// that did not is still in the WAL.
			stamp := time.Unix(978307200+int64(replica), 0)
			restored := false
			return "", func() (routeSweepRestore, error) {
				if restored {
					unchanged, err := routeSweepSQLiteUnchanged(live, sealed.Size(), stamp)
					if err != nil {
						return 0, err
					}
					if unchanged {
						// Start from the same files as a restore: the
						// closed database's empty WAL and index go.
						if err := removeRouteSweepSQLiteSidecars(live); err != nil {
							return 0, err
						}
						return routeSweepReused, nil
					}
				}
				restored = false
				if err := removeRouteSweepSQLiteSidecars(live); err != nil {
					return 0, err
				}
				cloned, err := cloneOrCopyFile(pristine, live)
				if err != nil {
					return 0, err
				}
				if err := os.Chtimes(live, stamp, stamp); err != nil {
					return 0, err
				}
				restored = true
				if cloned {
					return routeSweepCloned, nil
				}
				return routeSweepCopied, nil
			}, nil
		}, nil
	}
	u, err := url.Parse(database)
	if err != nil {
		return nil, err
	}
	name := strings.TrimPrefix(u.Path, "/")
	// Only clone the disposable database generated by perfGatePostgres.
	if !strings.HasPrefix(name, "ether_gate_route_") || strings.Trim(name, "abcdefghijklmnopqrstuvwxyz_0123456789") != "" {
		return nil, fmt.Errorf("unexpected sweep database name")
	}
	admin, err := sql.Open(store.PostgresDriverName, os.Getenv(PerfGatePGEnv))
	if err != nil {
		return nil, err
	}
	var version int
	if err := admin.QueryRowContext(ctx, "SHOW server_version_num").Scan(&version); err != nil {
		admin.Close()
		return nil, fmt.Errorf("reading sweep PostgreSQL version: %w", err)
	}
	strategy := ""
	if version >= 150000 {
		// A changed replica needs a full copy of the sealed fixture. WAL_LOG
		// logs every copied block and repeatedly forces WAL-driven checkpoints
		// when two workers clone the large fixture. FILE_COPY logs directory
		// copies and preserves the same data, indexes and planner statistics.
		// PostgreSQL 14 already uses file copying and has no STRATEGY clause.
		strategy = " STRATEGY FILE_COPY"
	}
	// The seed database is already closed. Seal it and use it directly as
	// the template for both planning and serving replicas.
	if err := drainRouteSweepDatabase(ctx, admin, name); err != nil {
		admin.Close()
		return nil, err
	}
	cleanup := func(database string) {
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := dropRouteSweepDatabase(cleanup, admin, database); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() { admin.Close() })
	return func(_ string, replica int) (string, func() (routeSweepRestore, error), error) {
		clone := fmt.Sprintf("%s_w%d", name, replica)
		cloneURL := *u
		cloneURL.Path, cloneURL.RawPath = "/"+clone, ""
		dsn := cloneURL.String()
		t.Cleanup(func() { cleanup(clone) })
		created, sealed := false, ""
		return dsn, func() (routeSweepRestore, error) {
			reset, cancel := context.WithTimeout(ctx, routeSweepHangTimeout)
			defer cancel()
			if created {
				unchanged, err := routeSweepPGUnchanged(reset, admin, clone, dsn, sealed)
				if err != nil {
					return 0, err
				}
				if unchanged {
					return routeSweepReused, nil
				}
			}
			created = false
			if err := dropRouteSweepDatabase(reset, admin, clone); err != nil {
				return 0, err
			}
			if _, err := admin.ExecContext(reset, "CREATE DATABASE "+sweepQuoteIdentifier(clone)+" TEMPLATE "+sweepQuoteIdentifier(name)+strategy); err != nil {
				return 0, fmt.Errorf("cloning sweep database: %w", err)
			}
			fingerprint, err := routeSweepPGFingerprint(reset, dsn)
			if err != nil {
				return 0, err
			}
			created, sealed = true, fingerprint
			return routeSweepRecreated, nil
		}, nil
	}, nil
}

// routeSweepSQLiteUnchanged reports whether a closed replica is still exactly
// what its restore left: the fixture's size, the restore's stamp, and no WAL
// or rollback journal holding a change that has not reached the file.
func routeSweepSQLiteUnchanged(live string, size int64, stamp time.Time) (bool, error) {
	info, err := os.Stat(live)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if info.Size() != size || !info.ModTime().Equal(stamp) {
		return false, nil
	}
	for _, suffix := range []string{"-wal", "-journal"} {
		info, err := os.Stat(live + suffix)
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			return false, err
		case info.Size() != 0:
			return false, nil
		}
	}
	return true, nil
}

func removeRouteSweepSQLiteSidecars(live string) error {
	for _, path := range []string{live + "-wal", live + "-shm", live + "-journal"} {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// routeSweepPGExitGrace bounds the wait for a closed replica's connections.
// It decides only between reusing the replica and the full reset, which are
// both correct, so it is not a pass criterion.
const routeSweepPGExitGrace = 5 * time.Second

// routeSweepPGUnchanged reports whether the replica's previous cold life
// changed nothing. The App has closed its pools; a backend reports its
// statistics as it exits, so the change counters are read once the
// replica's backends are gone. A backend still there after the grace gets
// the full reset, which terminates it.
func routeSweepPGUnchanged(ctx context.Context, admin *sql.DB, name, dsn, sealed string) (bool, error) {
	grace := time.NewTimer(routeSweepPGExitGrace)
	defer grace.Stop()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		var remaining int
		if err := admin.QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_stat_activity WHERE datname = $1`, name).Scan(&remaining); err != nil {
			return false, fmt.Errorf("counting sweep database backends: %w", err)
		}
		if remaining == 0 {
			break
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-grace.C:
			return false, nil
		case <-ticker.C:
		}
	}
	fingerprint, err := routeSweepPGFingerprint(ctx, dsn)
	return err == nil && fingerprint == sealed, err
}

// routeSweepPGFingerprint summarizes every change a session can make to a
// database: row changes in any of its tables (catalogues and TOAST included,
// so DDL and large objects count), VACUUM and ANALYZE, which rewrite planner
// statistics in place, the relation set, and sequence positions, which move
// without a row change. Shared catalogues are left out: they change when
// another replica is created or dropped.
func routeSweepPGFingerprint(ctx context.Context, dsn string) (string, error) {
	db, err := sql.Open(store.PostgresDriverName, dsn)
	if err != nil {
		return "", err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	var changes, relations int64
	var sequences string
	if err := db.QueryRowContext(ctx, `SELECT
		(SELECT COALESCE(SUM(s.n_tup_ins + s.n_tup_upd + s.n_tup_del + s.vacuum_count + s.autovacuum_count + s.analyze_count + s.autoanalyze_count), 0)::bigint
		 FROM pg_stat_all_tables s JOIN pg_class c ON c.oid = s.relid WHERE NOT c.relisshared),
		(SELECT COUNT(*) FROM pg_class),
		(SELECT COALESCE(string_agg(format('%I.%I=%s', schemaname, sequencename, COALESCE(last_value::text, '-')), ',' ORDER BY schemaname, sequencename), '') FROM pg_sequences)`).Scan(&changes, &relations, &sequences); err != nil {
		return "", fmt.Errorf("reading sweep database changes: %w", err)
	}
	return fmt.Sprintf("%d rows/%d relations/%s", changes, relations, sequences), nil
}

// The replica's App and its pools have already closed. Block reconnects and
// wait for any remaining backends to exit before PostgreSQL invalidates pages.
func dropRouteSweepDatabase(ctx context.Context, admin *sql.DB, name string) error {
	var exists bool
	if err := admin.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)", name).Scan(&exists); err != nil {
		return fmt.Errorf("finding sweep database: %w", err)
	}
	if !exists {
		return nil
	}
	if err := drainRouteSweepDatabase(ctx, admin, name); err != nil {
		return err
	}
	if _, err := admin.ExecContext(ctx, "DROP DATABASE "+sweepQuoteIdentifier(name)+" WITH (FORCE)"); err != nil {
		return fmt.Errorf("dropping sweep database: %w", err)
	}
	return nil
}

func drainRouteSweepDatabase(ctx context.Context, admin *sql.DB, name string) error {
	if _, err := admin.ExecContext(ctx, "ALTER DATABASE "+sweepQuoteIdentifier(name)+" ALLOW_CONNECTIONS false"); err != nil {
		return fmt.Errorf("blocking sweep database connections: %w", err)
	}
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		var remaining int
		if err := admin.QueryRowContext(ctx, `
			SELECT COUNT(pg_terminate_backend(pid))
			FROM pg_stat_activity WHERE datname = $1`, name).Scan(&remaining); err != nil {
			return fmt.Errorf("terminating sweep database backends: %w", err)
		}
		if remaining == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for sweep database backends: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

// Seed the persisted signed index so the listing survives cold clones and
// never depends on a live marketplace.
func seedRouteSweepMarketplace(ctx context.Context, a *App, pluginID string) error {
	const indexURL = "https://route-sweep.example.invalid/index.json"
	seed := sha256.Sum256([]byte("ether route sweep marketplace fixture"))
	private := ed25519.NewKeyFromSeed(seed[:])
	public := base64.StdEncoding.EncodeToString(private.Public().(ed25519.PublicKey))
	public, err := config.MarketplacePublicKey(public)
	if err != nil {
		return err
	}
	index, err := json.Marshal(catalogue.Index{
		Schema: 1, Name: "Fixture marketplace",
		Entries: []catalogue.Entry{{
			ID: pluginID, Name: "Fixture directory", Kind: "integration",
			Summary: "Finds local fixture accounts",
			Versions: []catalogue.Version{{
				Version: "1.0.0", URL: "https://route-sweep.example.invalid/directory.zip",
				SHA256: strings.Repeat("0", 64),
			}},
		}},
	})
	if err != nil {
		return err
	}
	signature := catalogue.SignDetached(index, private)
	if _, err := catalogue.ParseAndVerify(index, []byte(signature), private.Public().(ed25519.PublicKey)); err != nil {
		return err
	}
	id := sha256.Sum256([]byte(indexURL + "\x00" + public))
	if _, err := a.db.ExecContext(ctx, `INSERT INTO plugins_marketplace_indexes (id, raw_json, signature, fetched_at)
		VALUES (?, ?, ?, ?)`, fmt.Sprintf("%x", id), string(index), signature, perfGateNow().Unix()); err != nil {
		return err
	}
	return a.cfg.Update(func(c *config.Config) error {
		c.Plugins.Marketplaces = []config.Marketplace{{IndexURL: indexURL, PublicKey: public}}
		return nil
	})
}

func seedRouteSweepMCP(ctx context.Context, a *App, viewers []perfharness.Viewer, fixtureURL string) (map[string]json.RawMessage, error) {
	var contactID int64
	for _, viewer := range viewers {
		if !viewer.Owner {
			contactID = viewer.ID
			break
		}
	}
	if contactID == 0 {
		return nil, fmt.Errorf("MCP sweep requires a non-owner viewer")
	}

	const directoryID = "community.example.matrixdirectory"
	if err := seedRouteSweepMarketplace(ctx, a, directoryID); err != nil {
		return nil, fmt.Errorf("seeding sweep marketplace: %w", err)
	}
	const directoryManifest = `{
		"id":"community.example.matrixdirectory","name":"Fixture directory","version":"1.0.0",
		"ether":{"protocol":1,"kind":"integration","summary":"Finds local fixture accounts",
			"runtime":{"kind":"hosted","entry":"plugin.js"},"capabilities":["sign_in"],
			"contributes":{"integration":{"category":"automation","adds":["Finds fixture accounts"],"connect":"none"}}}
	}`
	const directoryScript = `function handle(req) {
		if (req.path === "/ether/sign-in/find") {
			return {status:200, body:{active:req.body.username === "fixture-viewer", externalId:"fixture-viewer", displayName:"Fixture Viewer"}};
		}
		return {status:200, body:{status:"ok"}};
	}`
	mgr := a.pluginsRT.mgr
	preview, err := mgr.PreviewInstall(ctx, plugins.Source{
		Kind: "studio", Manifest: []byte(directoryManifest),
		Files: map[string][]byte{"plugin.js": []byte(directoryScript)},
	})
	if err != nil {
		return nil, err
	}
	if _, err := mgr.Install(ctx, preview, plugins.InstallOptions{AcceptAddedPermissions: true}); err != nil {
		return nil, err
	}
	if err := a.cfg.Update(func(c *config.Config) error {
		c.SignInProviders = append(c.SignInProviders, config.SignInProvider{PluginID: directoryID})
		c.ArrIntegrations = append(c.ArrIntegrations, config.ArrIntegration{
			ID: "route-sweep", Kind: "radarr", Name: "Fixture Radarr",
			URL: fixtureURL + "/fixture-arr", APIKey: "route-sweep-arr",
		})
		return nil
	}); err != nil {
		return nil, err
	}

	now := perfGateNow().Unix()
	movie := core.MovieKey(1)
	var historyID, collectionID int64
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := tx.QueryRowContext(ctx, `INSERT INTO resolver_history(resolved_at,rating_key,title_name,release_id,release_name,candidates,trace)
		VALUES(?,?,'Fixture movie','fixture-release','Fixture release',1,?) RETURNING id`, now, movie,
		`{"candidates":[{"releaseId":"fixture-release","name":"Fixture release","score":90}]}`).Scan(&historyID); err != nil {
		return nil, err
	}
	// Use a collection already in the scaled library for the MCP preview.
	if err := tx.QueryRowContext(ctx, `SELECT id FROM collections_specs WHERE build_hash='matrix-build-1'`).Scan(&collectionID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}

	ranker, err := studio.Scaffold(studio.ScaffoldRequest{ID: "community.example.matrixranker", Name: "Fixture ranker"})
	if err != nil {
		return nil, err
	}
	const sportsID = "community.example.matrixsports"
	viewSpec := json.RawMessage(`{"specVersion":1,"layout":"list","header":[{"kind":"page-header","title":"Fixture overview"}],"body":[{"kind":"stat-tile","iconKey":"check","accent":"teal","label":"Matched","value":"1"}]}`)
	args := map[string]map[string]any{
		"viewspec_validate":          {"spec": viewSpec},
		"viewspec_render":            {"spec": viewSpec, "data": map[string]any{"count": 1}},
		"viewer_contact_get":         {"viewerId": contactID},
		"viewer_directory_find":      {"pluginId": directoryID, "username": "fixture-viewer"},
		"marketplace_plugin_details": {"pluginId": directoryID},
		"plugin_scaffold":            {"id": ranker.Manifest.ID, "name": ranker.Manifest.Name},
		"plugin_check":               {"manifest": ranker.Manifest, "files": ranker.Files},
		"plugin_replay":              {"kind": "ranking", "devInstance": map[string]any{"manifest": ranker.Manifest, "files": ranker.Files}},
		"resolve_trace":              {"historyId": historyID},
		"collection_preview":         {"collectionKey": fmt.Sprint(core.SmartKey(collectionID)), "limit": 10},
		"livetv_look_draft":          {"look": json.RawMessage(`{"name":"Fixture style","scenes":[]}`)},
		"audit_log_list":             {"limit": 10},
		"arr_options":                {"connection": "route-sweep"},
		"plugin_health":              {"pluginId": sportsID},
		"plugin_shadow_report":       {"plugin": sportsID, "limit": 10},
	}
	out := make(map[string]json.RawMessage, len(args))
	for tool, input := range args {
		encoded, err := json.Marshal(input)
		if err != nil {
			return nil, fmt.Errorf("MCP fixture for %s: %w", tool, err)
		}
		out[tool] = encoded
	}
	return out, nil
}

func seedRouteSweepApp(ctx context.Context, a *App, viewer perfharness.Viewer, factor int) error {
	var poster bytes.Buffer
	if err := jpeg.Encode(&poster, image.NewRGBA(image.Rect(0, 0, 10, 16)), nil); err != nil {
		return err
	}
	for _, key := range []string{"original/p.jpg", "w500/p.jpg", "w185/p.jpg", "original/b.jpg"} {
		if _, _, err := a.images.GetLoaded(ctx, key, func(context.Context) ([]byte, string, error) {
			return poster.Bytes(), "image/jpeg", nil
		}); err != nil {
			return err
		}
	}
	for _, seed := range []func(context.Context, *App) error{
		seedPerfMatrixBranding, installPerfMatrixSports,
		seedPerfMatrixConsoleAPIKey,
	} {
		if err := seed(ctx, a); err != nil {
			return err
		}
	}
	if err := seedPerfMatrixSkins(ctx, a, poster.Bytes()); err != nil {
		return err
	}
	if err := installPerfMatrixVelaCatalogue(ctx, a, viewer, poster.Bytes(), factor); err != nil {
		return err
	}
	if err := installPerfMatrixMediaBrowserMusic(ctx, a, viewer, factor); err != nil {
		return err
	}
	if err := pinRouteSweepShelves(ctx, a); err != nil {
		return err
	}
	if err := a.state.Scrobble(ctx, viewer.ID, core.MovieKey(perfharness.SweepAnchorMovie)); err != nil {
		return fmt.Errorf("recording sweep history: %w", err)
	}
	if err := a.livetv.SaveOwnerGroups(ctx, []livetv.OwnerGroup{{
		ID: "matrix-sports", Name: "Matrix sports",
		Groups: []livetv.OwnerGroupSource{{SourceID: "matrix-guide", Name: "Sports"}},
	}}); err != nil {
		return err
	}
	return a.registrar.RefreshOwner(ctx)
}

func pinRouteSweepShelves(ctx context.Context, a *App) error {
	// Anchor the top of Home on the same stocked sources at both sizes.
	// Keep the rest of the template available to the ordinary row planner.
	var collectionID int64
	if err := a.db.QueryRowContext(ctx, `SELECT id FROM collections_specs WHERE build_hash='matrix-build-1'`).Scan(&collectionID); err != nil {
		return err
	}
	collection := core.SmartKey(collectionID).String()
	home, _ := a.personalize.Page(ctx, core.PageHome)
	home.Rows = append(home.Rows,
		core.Row{
			ID:        perfharness.VelaCollectionPageRow,
			Source:    core.RowSource{Kind: personalize.SourceCollectionCards, Params: map[string]string{"collections": collection}},
			Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: 2},
			CollectionPage: &core.CollectionPageLayout{Rows: []core.CollectionPageRow{
				{Source: core.RowSource{Kind: "collection-popular"}},
			}},
		},
		core.Row{
			ID:        perfharness.SweepVelaTitleRow,
			Source:    core.RowSource{Kind: personalize.SourceCollection, Params: map[string]string{"collection": fmt.Sprint(collectionID)}},
			Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: 5},
		},
	)
	if err := pinRouteSweepPage(ctx, a, home, map[string]int{
		personalize.KindContinue: 1, personalize.KindRecentlyAdded: 3, personalize.KindPopular: 4,
	}); err != nil {
		return err
	}

	tab := a.libraryRowsTab(ctx, core.LibraryMovies)
	if tab == "" {
		return fmt.Errorf("movie library has no recommendations tab")
	}
	movies, err := a.personalize.TemplatePage(ctx, core.LibraryPage(core.LibraryMovies, tab))
	if err != nil {
		return err
	}
	return pinRouteSweepPage(ctx, a, movies, map[string]int{
		personalize.KindTopGenre: 2, personalize.KindRecentlyAdded: 3,
	})
}

func pinRouteSweepPage(ctx context.Context, a *App, page core.RowPage, positions map[string]int) error {
	pinned := map[string]bool{}
	for i := range page.Rows {
		position, ok := positions[page.Rows[i].Source.Kind]
		if !ok {
			continue
		}
		page.Rows[i].Placement.Mode = core.PlacementPinned
		page.Rows[i].Placement.Position = position
		pinned[page.Rows[i].Source.Kind] = true
	}
	// The default template does not carry every sweep shelf (Home has no
	// Popular row), so add the missing ones the way an owner would.
	for _, kind := range slices.Sorted(maps.Keys(positions)) {
		if !pinned[kind] {
			page.Rows = append(page.Rows, core.Row{Source: core.RowSource{Kind: kind}, Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: positions[kind]}})
		}
	}
	if page.ListOrder {
		// SavePage clears absolute positions for list-ordered pages. Put
		// the fixture rows first in the persisted order before that happens.
		position := func(row core.Row) int {
			if row.Placement.Mode == core.PlacementPinned && row.Placement.Position > 0 {
				return row.Placement.Position
			}
			return len(page.Rows) + 1
		}
		slices.SortStableFunc(page.Rows, func(left, right core.Row) int {
			return cmp.Compare(position(left), position(right))
		})
	}
	_, err := a.personalize.SavePage(ctx, page)
	return err
}

func routeSweepSkips() map[perfharness.MatrixRouteKey]string {
	// Share the explicit inventory exemptions for provider dependencies,
	// sessions and dispatcher mounts with the route matrix.
	skips := matrixRouteExceptions()
	addRouteSweepFixtureSkips(skips)
	skips[perfharness.MatrixRouteKey{Surface: "emby", Method: http.MethodGet, Pattern: "/emby/SyncPlay/List"}] = "SyncPlay is a Jellyfin endpoint, with no matching request in the Emby client captures"
	for _, entry := range []struct{ surface, path string }{
		{"console", "/ether/api/stream"},
		{"vela", "/vela/v0/events"},
		{"vela", "/vela/v0/live/stream"},
		{"vela", "/vela/v0/sessions/{id}/events"},
	} {
		skips[perfharness.MatrixRouteKey{Surface: entry.surface, Method: "*", Pattern: entry.path}] = "open event stream requires an event producer and a streaming scenario"
	}
	skips[perfharness.MatrixRouteKey{Surface: "vela", Method: "*", Pattern: "/vela/v0/search/updates"}] = "requires an in-memory search turn created by the initiating POST"
	// These route outputs need a session or a provider-produced file.
	for _, path := range []string{
		"/vela/v0/disc-sessions/{id}/state",
		"/vela/v0/disc-sessions/{id}/assets/{asset}",
		"/vela/v0/download/{ticket}/subtitles/{track}",
		"/vela/v0/downloads/{job}",
	} {
		skips[perfharness.MatrixRouteKey{Surface: "vela", Method: "*", Pattern: path}] = "requires a resolved media asset or playback session"
	}
	return skips
}
