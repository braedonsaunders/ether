package app

import (
	"context"
	"path/filepath"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/localmedia"
	"github.com/braedonsaunders/ether/internal/localmedia/identify"
	"github.com/braedonsaunders/ether/internal/store"
)

func (a *App) Locations(ctx context.Context) (map[core.LibraryID][]string, error) {
	out := map[core.LibraryID][]string{}
	if svc := a.localMediaService(); svc != nil {
		roots, err := svc.ListRoots(ctx, 0)
		if err != nil {
			return out, err
		}
		for _, root := range roots {
			out[root.LibraryID] = append(out[root.LibraryID], root.Path)
		}
	}
	if a.libraries == nil || a.db == nil {
		return out, nil
	}
	libs, err := a.libraries.List(ctx)
	if err != nil {
		return out, err
	}
	arrRoots := map[string][]string{}
	for _, row := range a.cfg.Read().ArrIntegrations {
		if !row.Disabled {
			arrRoots[row.ID] = []string{row.RootFolder, row.ArrPath, row.EtherPath}
		}
	}
	if len(arrRoots) != 0 {
		rows, err := a.db.QueryContext(ctx, `SELECT connection_id,arr_root,ether_root FROM arr_node_roots WHERE node_id=?`, a.clusterNodeID())
		if err != nil {
			return out, err
		}
		defer rows.Close()
		for rows.Next() {
			var id, remote, local string
			if err := rows.Scan(&id, &remote, &local); err != nil {
				return out, err
			}
			if _, active := arrRoots[id]; active {
				arrRoots[id] = append(arrRoots[id], remote, local)
			}
		}
		if err := rows.Err(); err != nil {
			return out, err
		}
	}
	for _, lib := range libs {
		for _, source := range lib.Sources {
			if id, ok := strings.CutPrefix(source, core.ArrCatalogueSourcePrefix); ok {
				out[lib.ID] = append(out[lib.ID], arrRoots[id]...)
			}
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
	return out, nil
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
