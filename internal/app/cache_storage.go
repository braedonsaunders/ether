package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

type configStorage struct {
	Bytes    map[string]int64 `json:"bytes"`
	Total    int64            `json:"total"`
	Partial  bool             `json:"partial"`
	Database map[string]int64 `json:"database,omitempty"`
}

func (a *App) getConfigStorage(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
	defer cancel()
	report := configStorage{Bytes: make(map[string]int64)}
	filesCtx, stopFiles := context.WithTimeout(ctx, 3*time.Second)
	report.Partial = scanConfigFiles(filesCtx, a.opts.DataDir, &report) != nil
	stopFiles()
	report.Database = cacheTableSizes(ctx, a.db)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(report)
}

func scanConfigFiles(ctx context.Context, dir string, report *configStorage) error {
	if dir == "" {
		return os.ErrNotExist
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	incomplete := false
	err = filepath.WalkDir(resolved, func(path string, entry fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			incomplete = incomplete || !errors.Is(walkErr, os.ErrNotExist) || path == resolved
			return nil
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			incomplete = incomplete || !errors.Is(err, os.ErrNotExist)
			return nil
		}
		rel, err := filepath.Rel(resolved, path)
		if err != nil {
			incomplete = true
			return nil
		}
		report.Bytes[configStorageGroup(filepath.ToSlash(rel))] += info.Size()
		report.Total += info.Size()
		return nil
	})
	if err == nil && incomplete {
		return errors.New("some data folder entries could not be read")
	}
	return err
}

func configStorageGroup(path string) string {
	top, rest, _ := strings.Cut(path, "/")
	switch top {
	case "ether.db", "ether.db-shm":
		return "database"
	case "ether.db-wal", "ether.db-journal":
		return "journal"
	case "backups", "rollbacks":
		return "backups"
	case "logs":
		return "logs"
	case "tmdb-exports":
		return "search"
	case "nzb":
		return "releases"
	case "artwork":
		return "artwork"
	case "subtitles":
		return "subtitles"
	case "seek-previews-v1":
		return "previews"
	case "cache", "cache-fallback", "cache-nas-local":
		child, _, _ := strings.Cut(rest, "/")
		switch child {
		case "preload.json":
			return "preloading"
		case "vault":
			return "releases"
		case "images":
			return "artwork"
		case "posters", "title-posters", "personal-posters", "library-collages", "overlays":
			return "posters"
		case "tmdb", "tvdb", "animemap":
			return "metadata"
		default:
			return "cache"
		}
	case "blobcache":
		return "cache"
	default:
		if strings.HasPrefix(top, "ether.db.pre-migrate.bak") {
			return "backups"
		}
		return "other"
	}
}

// These sizes are part of the database allocation. SQLite uses the same
// interior-page accounting as the support report and can return an estimate
// for large payloads. Each read has a deadline and stays off playback paths.
func cacheTableSizes(ctx context.Context, db *sql.DB) map[string]int64 {
	out := make(map[string]int64)
	if db == nil {
		return out
	}
	groups := []struct {
		name   string
		tables []string
	}{
		{"search", []string{"newznab_cache", "newznab_cache_parts", "experience_row_views"}},
		{"probes", []string{"release_probes", "release_indexes", "playback_probe", "playback_index"}},
		{"preloading", []string{"cachefill_shared"}},
		{"availability", []string{"availability_feed_matches", "availability_feed_items", "availability_releases"}},
	}
	if store.DialectOf(db) == store.Postgres {
		for _, group := range groups {
			var n int64
			if err := db.QueryRowContext(ctx, `SELECT COALESCE(SUM(pg_total_relation_size(to_regclass(name))),0)
 FROM unnest(string_to_array(?, ',')) AS t(name)`, strings.Join(group.tables, ",")).Scan(&n); err == nil {
				out[group.name] = n
			}
		}
		return out
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return out
	}
	defer tx.Rollback()
	var pageSize, free int64
	var header []byte
	if tx.QueryRowContext(ctx, `PRAGMA page_size`).Scan(&pageSize) != nil {
		return out
	}
	if tx.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&free) == nil {
		out["free"] = pageSize * free
	}
	if tx.QueryRowContext(ctx, `SELECT data FROM sqlite_dbpage WHERE pgno=1`).Scan(&header) != nil || len(header) < 100 {
		return out
	}
	usable := pageSize - int64(header[20])
	for _, group := range groups {
		var pages int64
		complete := true
		for _, name := range group.tables {
			rows, err := tx.QueryContext(ctx, `SELECT rootpage FROM sqlite_schema WHERE tbl_name=? AND rootpage>0`, name)
			if err != nil {
				complete = false
				break
			}
			var roots []int64
			for rows.Next() {
				var root int64
				if err := rows.Scan(&root); err != nil {
					complete = false
					break
				}
				roots = append(roots, root)
			}
			rows.Close()
			if !complete || rows.Err() != nil {
				complete = false
				break
			}
			for _, root := range roots {
				// Unknown row counts permit the existing bounded leaf sample
				// to account for payload overflow on small trees.
				size, err := btreePages(ctx, tx, root, usable, 0)
				if err != nil {
					complete = false
					break
				}
				pages += size
			}
		}
		if complete {
			out[group.name] = pages * pageSize
		}
	}
	return out
}
