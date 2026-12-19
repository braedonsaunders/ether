package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/localmedia"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestMediaBrowserLibraryPathsFromStoredRoots(t *testing.T) {
	a := arrRootsTestApp(t)
	ctx := context.Background()
	dir := t.TempDir()
	row := config.ArrIntegration{
		ID: "media-compat", Kind: "sonarr", Name: "Sonarr", URL: "http://sonarr.test", APIKey: "fixture",
		ArrSyncSettings: config.ArrSyncSettings{ArrPath: `D:\TV`, EtherPath: dir, RootFolder: `D:\TV`},
	}
	if err := a.cfg.Update(func(c *config.Config) error {
		c.ArrIntegrations = []config.ArrIntegration{row}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	source := core.ArrCatalogueSourcePrefix + row.ID
	arr, err := a.libraries.Create(ctx, "Arr", core.TypeShow, nil, "", core.Presentations{}, libraries.WithCatalogueSources([]string{source}))
	if err != nil {
		t.Fatal(err)
	}
	local, err := a.libraries.CreateLocalFolders(ctx, "Local", core.Presentations{})
	if err != nil {
		t.Fatal(err)
	}
	root, err := a.localMediaService().CreateRoot(ctx, local.ID, dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.ExecContext(ctx, `UPDATE local_roots SET online=1 WHERE id=?`, root.ID); err != nil {
		t.Fatal(err)
	}

	arrKey, localKey := core.ShowKey(123), core.ShowKey(456)
	seedArrSnapshot(t, a, row, collections.ArrItem{ID: 1, Path: `D:\TV\Arr Show`}, arrKey)
	seedArrSnapshot(t, a, row, collections.ArrItem{ID: 2, Path: `D:\TV\Arr Show Extras`}, core.ShowKey(789))
	if _, err := a.db.ExecContext(ctx, `INSERT INTO local_files(id,root_id,relpath,match_state,match_kind,title_key,created_at,updated_at)
		VALUES(1,?,'Local Show/Season 01/episode.mkv','matched','episode',?,1,1)`, root.ID, int64(localKey)); err != nil {
		t.Fatal(err)
	}
	for _, variant := range []string{`D:/TV`, `d:\TV\`} {
		if _, err := a.db.ExecContext(ctx, `INSERT INTO arr_node_roots(connection_id,node_id,arr_root,ether_root,updated_at)
			VALUES(?,?,?,'',1)`, row.ID, a.clusterNodeID(), variant); err != nil {
			t.Fatal(err)
		}
	}
	discovered := t.TempDir()
	if _, err := a.db.ExecContext(ctx, `INSERT INTO arr_node_roots(connection_id,node_id,arr_root,ether_root,updated_at)
		VALUES(?,?,?,?,1)`, row.ID, a.clusterNodeID(), `D:\More TV`, discovered); err != nil {
		t.Fatal(err)
	}
	hidden, err := a.libraries.CreateLocalFolders(ctx, "Shows on disk", core.Presentations{}, libraries.WithoutClientPresentations())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.localMediaService().CreateRoot(ctx, hidden.ID, discovered); err != nil {
		t.Fatal(err)
	}
	tmdb, err := a.libraries.Create(ctx, "TMDB TV", core.TypeShow, nil, "", core.Presentations{},
		libraries.WithCatalogueSources([]string{libraries.TMDBShowsSource}))
	if err != nil {
		t.Fatal(err)
	}
	locations, err := a.Locations(ctx)
	wantArr := []string{dir, `D:\TV`, `D:\More TV`, discovered}
	slices.Sort(wantArr)
	if err != nil || !slices.Equal(locations[arr.ID], wantArr) || !slices.Equal(locations[tmdb.ID], wantArr) ||
		!slices.Equal(locations[local.ID], []string{dir}) || len(locations[core.LibraryMovies]) != 0 {
		t.Fatalf("locations: %v, %v", locations, err)
	}

	ref, err := json.Marshal(arr.ID)
	if err != nil {
		t.Fatal(err)
	}
	ruleLib, err := a.libraries.Create(ctx, "TV by rule", core.TypeShow, []core.LibraryExclusion{{
		Action: "show", MediaType: "show", Match: "all",
		Rules: []core.CollectionRule{{Field: core.RuleFieldLibrary, Op: "is", Value: ref}},
	}}, "hide", core.Presentations{}, libraries.WithCatalogueSources([]string{string(core.MetadataManual)}))
	if err != nil {
		t.Fatal(err)
	}
	a.arrReportedRoots.Store(&arrReportedRoots{snapshots: map[string]arrReportedRootSnapshot{
		source: {url: row.URL, kind: row.Kind, paths: []string{`D:\TV`, `D:\New TV`, "relative"}},
	}})
	locations, err = a.Locations(ctx)
	wantArr = []string{dir, `D:\TV`, `D:\New TV`}
	slices.Sort(wantArr)
	if err != nil || !slices.Equal(locations[arr.ID], wantArr) || !slices.Equal(locations[ruleLib.ID], wantArr) ||
		!slices.Equal(locations[tmdb.ID], wantArr) || len(locations[core.LibraryMovies]) != 0 {
		t.Fatalf("locations after root refresh: %v, %v", locations, err)
	}

	paths, err := a.ItemPaths(ctx, []core.RatingKey{arrKey, localKey, core.MovieKey(1)})
	if err != nil || len(paths) != 2 || paths[arrKey] != `D:\TV\Arr Show` || paths[localKey] != filepath.Join(dir, "Local Show") {
		t.Fatalf("paths: %v, %v", paths, err)
	}
	// Assert the indexed folder expression can constrain all three lookup
	// columns, rather than walking every snapshot row for the connection.
	if store.DialectOf(a.db) == store.SQLite {
		var id, parent, unused int
		var plan string
		err := a.db.QueryRowContext(ctx, `EXPLAIN QUERY PLAN SELECT arr_id FROM arr_titles WHERE source_id=? AND arr_url=?
			AND `+catalog.ArrTitleFolderSQL(store.SQLite)+` IN (LOWER(CAST(? AS TEXT)),LOWER(CAST(? AS TEXT)))`,
			source, row.URL, "D:/TV/Arr Show", "D:/TV").Scan(&id, &parent, &unused, &plan)
		if err != nil || !strings.Contains(plan, "arr_titles_folder") || !strings.Contains(plan, "<expr>=?") {
			t.Fatalf("Arr folder lookup plan: %q, %v", plan, err)
		}
	}

	mappings := a.arrPathMappings(ctx, row)
	for _, path := range []string{`d:\tv\ARR SHOW\Season 1\episode.mkv`, filepath.Join(dir, "Arr Show")} {
		got, err := a.updatedArrIDs(ctx, source, row.URL, mappings, []string{path})
		if err != nil || !slices.Equal(got, []int{1}) {
			t.Fatalf("target %q resolved to %v, %v", path, got, err)
		}
	}
}

func TestMediaBrowserTargetedScanResolvesOnlyRequestedDirectories(t *testing.T) {
	a := arrRootsTestApp(t)
	ctx := context.Background()
	dir := t.TempDir()
	lib, err := a.libraries.CreateLocalFolders(ctx, "Local", core.Presentations{})
	if err != nil {
		t.Fatal(err)
	}
	root, err := a.localMediaService().CreateRoot(ctx, lib.ID, dir)
	if err != nil {
		t.Fatal(err)
	}
	file := writeBackdated(t, dir, "Series/Season 01/episode.mkv", "fixture")
	if _, err := a.db.ExecContext(ctx, `INSERT INTO local_dirs(root_id,relpath) VALUES(?,'Deleted Show')`, root.ID); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "Untouched Show"), 0o755); err != nil {
		t.Fatal(err)
	}
	targets, err := a.mediaScanTargets(ctx, []localmedia.Root{root}, []string{
		file, filepath.Dir(file), filepath.Join(dir, "Deleted Show"), outside,
	})
	if err != nil || len(targets) != 2 ||
		!slices.Contains(targets, mediaScanTarget{root.ID, "Series/Season 01"}) ||
		!slices.Contains(targets, mediaScanTarget{root.ID, "Deleted Show"}) {
		t.Fatalf("targets: %v, %v", targets, err)
	}
}
