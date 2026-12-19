package app

import (
	"context"
	"encoding/json"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/localmedia"
	"github.com/braedonsaunders/ether/internal/localmedia/identify"
	"github.com/braedonsaunders/ether/internal/store"
)

func (a *App) Locations(ctx context.Context) (map[core.LibraryID][]string, error) {
	out := map[core.LibraryID][]string{}
	localSources := map[string][]string{}
	if svc := a.localMediaService(); svc != nil {
		roots, err := svc.ListRoots(ctx, 0)
		if err != nil {
			return out, err
		}
		for _, root := range roots {
			out[root.LibraryID] = append(out[root.LibraryID], root.Path)
			source := core.LocalCatalogueSource(root.LibraryID)
			localSources[source] = append(localSources[source], root.Path)
			localSources[core.FolderSource(root.ID)] = []string{root.Path}
		}
	}
	if a.libraries == nil {
		return out, nil
	}
	libs, err := a.libraries.List(ctx)
	if err != nil {
		return out, err
	}
	connections := a.activeArrSources()
	arrRoots, cacheErr := a.storedArrLibraryRoots(ctx, connections)
	// TMDB titles can play from Arr-managed folders even when the library
	// takes its title list from TMDB. Match only the declared media kind.
	tmdbRoots := map[string][]string{}
	for _, source := range slices.Sorted(maps.Keys(connections)) {
		row := connections[source]
		tmdbSource := libraries.TMDBMoviesSource
		if row.Kind == "sonarr" {
			tmdbSource = libraries.TMDBShowsSource
		}
		tmdbRoots[tmdbSource] = append(tmdbRoots[tmdbSource], arrRoots[source]...)
	}
	byID := make(map[core.LibraryID]core.Library, len(libs))
	for _, lib := range libs {
		byID[lib.ID] = lib
	}
	for _, lib := range libs {
		for _, source := range lib.Sources {
			out[lib.ID] = append(out[lib.ID], localSources[source]...)
			out[lib.ID] = append(out[lib.ID], arrRoots[source]...)
			if lib.Source == core.LibraryBuiltin || lib.Source == core.LibraryCatalog {
				out[lib.ID] = append(out[lib.ID], tmdbRoots[source]...)
			}
		}
		for _, source := range arrLibraryRuleSources(lib, byID) {
			out[lib.ID] = append(out[lib.ID], arrRoots[source]...)
		}
	}
	for id, paths := range out {
		seen := make(map[string]bool, len(paths))
		out[id] = slices.DeleteFunc(paths, func(path string) bool {
			if !absoluteMediaPath(path) {
				return true
			}
			key := normalizeArrPath(path)
			if arrPathFold(key) {
				key = strings.ToLower(key)
			}
			duplicate := seen[key]
			seen[key] = true
			return duplicate
		})
		slices.Sort(out[id])
	}
	return out, cacheErr
}

// A positive "In library" rule can admit titles from an Arr library
// without naming that connection in the catalogue's declared sources.
func arrLibraryRuleSources(lib core.Library, byID map[core.LibraryID]core.Library) []string {
	if lib.Source != core.LibraryCatalog || lib.RulesBroken || lib.FolderOnly() {
		return nil
	}
	var sources []string
	var visit func([]core.CollectionRule, string)
	visit = func(rules []core.CollectionRule, media string) {
		for _, rule := range rules {
			switch {
			case rule.Field == "group" && (rule.Op == "is" || rule.Op == "in"):
				var children []core.CollectionRule
				if json.Unmarshal(rule.Value, &children) == nil {
					visit(children, media)
				}
			case rule.Field == core.RuleFieldLibrary && rule.Op == "is":
				var id core.LibraryID
				if json.Unmarshal(rule.Value, &id) != nil {
					continue
				}
				ref := byID[id]
				if ref.Source == core.LibraryCatalog && ref.ArrBacked() &&
					(media == "" || ref.MediaType == "" || media == string(ref.MediaType)) {
					sources = append(sources, ref.Sources[0])
				}
			}
		}
	}
	for _, group := range lib.Rules {
		if group.Action != "show" || core.IsSeasonRule(group) {
			continue
		}
		media := core.NormalizeRuleMediaType(group.MediaType)
		if media == "" || media == "mixed" {
			media = string(lib.MediaType)
		}
		if lib.MediaType == "" || media == string(lib.MediaType) {
			visit(group.Rules, media)
		}
	}
	return sources
}

// storedArrLibraryRoots combines the Arr's reported roots with the configured
// and discovered paths on this node. Until the Arr answers, previously
// discovered roots remain available.
func (a *App) storedArrLibraryRoots(ctx context.Context, sources map[string]config.ArrIntegration) (map[string][]string, error) {
	roots := make(map[string][]string, len(sources))
	reported := make(map[string][]string, len(sources))
	cache := a.arrReportedRoots.Load()
	for source, row := range sources {
		roots[source] = []string{row.RootFolder, row.ArrPath, row.EtherPath, manualEtherRoot(row, row.RootFolder)}
		if cache != nil {
			if paths, ok := cache.snapshot(row); ok {
				reported[source] = paths
				for _, path := range paths {
					roots[source] = append(roots[source], path, manualEtherRoot(row, path))
				}
			}
		}
	}
	if a.db == nil || len(sources) == 0 {
		return roots, nil
	}
	rows, err := a.db.QueryContext(ctx, `SELECT connection_id,arr_root,ether_root,manual FROM arr_node_roots WHERE node_id=? ORDER BY connection_id,arr_root`, a.clusterNodeID())
	if err != nil {
		return roots, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, remote, local string
		var manual int
		if err := rows.Scan(&id, &remote, &local, &manual); err != nil {
			return roots, err
		}
		source := core.ArrCatalogueSourcePrefix + id
		row, active := sources[source]
		if !active {
			continue
		}
		if paths, ok := reported[source]; ok && !slices.ContainsFunc(paths, func(path string) bool {
			return sameArrPath(path, remote)
		}) {
			continue
		}
		roots[source] = append(roots[source], remote)
		if explicit := manualEtherRoot(row, remote); explicit != "" {
			roots[source] = append(roots[source], explicit)
		} else if manual == 0 {
			roots[source] = append(roots[source], local)
		}
	}
	return roots, rows.Err()
}

func absoluteMediaPath(raw string) bool {
	slashed := slashArrPath(raw)
	return filepath.IsAbs(raw) || strings.HasPrefix(slashed, "/") ||
		(arrDrivePath(slashed) && len(slashed) >= 3 && slashed[2] == '/')
}

func (a *App) activeArrSources() map[string]config.ArrIntegration {
	sources := map[string]config.ArrIntegration{}
	for _, row := range a.cfg.Read().ArrIntegrations {
		if !row.Disabled {
			sources[core.CatalogueSourceStorageKey(core.ArrCatalogueSourcePrefix+row.ID)] = row
		}
	}
	return sources
}

func (a *App) ItemPaths(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]string, error) {
	out := make(map[core.RatingKey]string, len(keys))
	if a.db == nil {
		return out, nil
	}
	sources := a.activeArrSources()
	for batch := range slices.Chunk(keys, 200) {
		args := make([]any, len(batch))
		for n, key := range batch {
			args[n] = int64(key)
		}
		in := strings.TrimSuffix(strings.Repeat("?,", len(batch)), ",")
		if len(sources) > 0 {
			if err := a.arrItemPaths(ctx, sources, in, args, out); err != nil {
				return nil, err
			}
		}
		if err := a.localItemPaths(ctx, in, args, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (a *App) arrItemPaths(ctx context.Context, sources map[string]config.ArrIntegration, in string, args []any, out map[core.RatingKey]string) error {
	pathExpr := store.JSONText(store.DialectOf(a.db), "data", "path")
	rows, err := a.db.QueryContext(ctx, `SELECT key,source_id,arr_url,COALESCE(`+pathExpr+`,'')
		FROM arr_titles WHERE key IN (`+in+`) ORDER BY source_id,arr_id`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		var source, url, path string
		if err := rows.Scan(&key, &source, &url, &path); err != nil {
			return err
		}
		if row, ok := sources[source]; ok && row.URL == url && out[key] == "" && absoluteMediaPath(path) {
			out[key] = path
		}
	}
	return rows.Err()
}

func (a *App) localItemPaths(ctx context.Context, in string, args []any, out map[core.RatingKey]string) error {
	// A stored episode points at its show's title key. Select one local
	// representative per key with the partial title-key index.
	rows, err := a.db.QueryContext(ctx, `SELECT title_key,path,relpath,match_kind FROM (
		SELECT f.title_key,r.path,COALESCE(NULLIF(f.disk_relpath,''),f.relpath) AS relpath,f.match_kind,
		ROW_NUMBER() OVER (PARTITION BY f.title_key ORDER BY f.root_id,f.id) AS rank
		FROM local_files f JOIN local_roots r ON r.id=f.root_id`+localmedia.RootNodeJoinSQL+`
		WHERE f.match_state='matched' AND f.title_key<>0 AND f.title_key IN (`+in+`)
		AND f.match_kind IN ('movie','episode') AND f.missing_since=0 AND f.unreadable=0
		AND `+localmedia.RootOnlineSQL+`<>0) ranked WHERE rank=1`, append([]any{a.clusterNodeID()}, args...)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		var root, rel, kind string
		if err := rows.Scan(&key, &root, &rel, &kind); err != nil {
			return err
		}
		if out[key] != "" {
			continue
		}
		if kind == "episode" {
			rel = identify.TitleFolder(rel)
		}
		if filepath.IsLocal(filepath.FromSlash(rel)) {
			out[key] = filepath.Join(root, filepath.FromSlash(rel))
		}
	}
	return rows.Err()
}
