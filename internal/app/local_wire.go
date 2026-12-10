package app

import (
	"context"
	"encoding/json"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/localmedia"
	"github.com/braedonsaunders/ether/internal/localmedia/identify"
	"github.com/braedonsaunders/ether/internal/tmdb"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// The local-files wiring map:
//
//	owner API (localmedia.Handler) --Scanner/Identifier--> localmedia.Runner
//	Runner --scan.Scanner--> filesystem (watch on local disks, poll else)
//	Runner --identify + localTMDBSearch--> TMDB search + season data
//	Runner --ArrForRoot--> stored Arr snapshots, via the path mapping
//	Runner --Materialize--> catalog.Get by TMDB key (title, show, season)
//
// Playback reads the store through localMediaService (see
// extend_sources.go); scanning pauses behind playback through the
// gate below.

var localRunnerMu sync.Mutex

// localRunner builds the shared Runner on first use, like the
// service beside it, so partial Apps in tests simply have no scans.
func (a *App) localRunner() *localmedia.Runner {
	svc := a.localMediaService()
	if svc == nil {
		return nil
	}
	localRunnerMu.Lock()
	defer localRunnerMu.Unlock()
	if a.localFilesRunner != nil {
		return a.localFilesRunner
	}
	search := newLocalTMDBSearch(a.tmdb)
	r := localmedia.NewRunner(svc, localmedia.RunnerOptions{
		Searcher:        search,
		EpisodeChecker:  search.EpisodeExists,
		ArrForRoot:      a.localArrForRoot,
		ResolveNFO:      a.resolveLocalNFO,
		Materialize:     a.materializeLocalTitles,
		Gate:            &localPlaybackGate{app: a},
		ProbeFile:       a.probeLocalFile,
		ExpectedRuntime: search.ExpectedRuntime,
		OnScanFinished:  a.maybeMigrateArrFileReleases,
		OnPlayed:        a.warmLocalMarkers,
		Logger:          a.log,
	})
	a.localFilesRunner = r
	return r
}

var (
	localFFprobeMu   sync.Mutex
	localFFprobePath string
	localFFprobeErr  error
)

// probeLocalFile is the Runner's import prober: Ether's own ffprobe
// pass (the pinned ffmpeg's sibling ffprobe) over one file, bounded
// by a per-file timeout. The Runner owns device concurrency.
func (a *App) probeLocalFile(ctx context.Context, absPath string) (localmedia.Probe, error) {
	localFFprobeMu.Lock()
	if localFFprobePath == "" && localFFprobeErr == nil {
		var configured, ffmpeg string
		if a.cfg != nil {
			cfg := a.cfg.Read()
			configured, ffmpeg = cfg.Transcode.FFprobePath, cfg.Transcode.FFmpegPath
		}
		localFFprobePath, localFFprobeErr = transcode.FindFFprobe(configured, ffmpeg)
	}
	ffprobe, err := localFFprobePath, localFFprobeErr
	localFFprobeMu.Unlock()
	if err != nil {
		return localmedia.Probe{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	info, err := transcode.ProbeFile(ctx, ffprobe, absPath)
	if err != nil {
		return localmedia.Probe{}, err
	}
	return localmedia.NewProbe(*info), nil
}

// startLocalFiles runs the Runner for the lifetime of ctx (called
// from Run's background group).
func (a *App) startLocalFiles(ctx context.Context) {
	r := a.localRunner()
	if r == nil {
		return
	}
	a.importLocalFoldersPlugin(ctx)
	if err := r.Start(ctx); err != nil {
		if a.log != nil {
			a.log.Warn("local folders could not start", "err", err)
		}
		return
	}
	<-ctx.Done()
	r.Close()
}

// materializeLocalTitles fetches and stores newly matched titles by
// TMDB id, the way Arr sync resolves keys: a movie by its movie key,
// a show by its show key, and every season the files carry by its
// season key, which stores that season's episodes too. Without this,
// a title the catalogue has never seen stays invisible to browse,
// which joins the stored titles table. Errors are the scan job's to
// log, never the client's to see.
func (a *App) materializeLocalTitles(ctx context.Context, titles []localmedia.MatchedTitle) {
	if a.catalog == nil {
		return
	}
	seen := map[core.RatingKey]bool{}
	get := func(key core.RatingKey) {
		if key == 0 || seen[key] || ctx.Err() != nil {
			return
		}
		seen[key] = true
		if _, err := a.catalog.Get(ctx, key); err != nil && a.log != nil {
			a.log.DebugContext(ctx, "local title could not be added to the catalogue yet", "key", key, "err", err)
		}
	}
	for _, t := range titles {
		switch t.Kind {
		case "movie":
			get(core.MovieKey(t.TMDB))
		case "episode":
			get(core.ShowKey(t.TMDB))
			if t.Season >= 0 {
				get(core.SeasonKey(t.TMDB, t.Season))
			}
		}
	}
}

// resolveLocalNFO uses the same type-specific provider lookup as the old
// plugin when an NFO has an IMDb or TVDB ID but no TMDB ID for browsing.
func (a *App) resolveLocalNFO(ctx context.Context, ids identify.IDs, kind string) int64 {
	if a.catalog == nil {
		return 0
	}
	typ := core.TypeMovie
	if kind == "episode" {
		typ = core.TypeShow
	}
	ctx = tmdb.Background(ctx)
	for _, id := range []localNFOID{
		{provider: "imdb", id: ids.IMDB},
		{provider: "tvdb", id: strconv.FormatInt(ids.TVDB, 10)},
	} {
		if id.id == "" || id.id == "0" {
			continue
		}
		if title, err := a.catalog.ByExternalIDForType(ctx, id.provider, id.id, typ); err == nil &&
			title != nil && title.IDs.TMDB > 0 && !title.Adult && title.ManualType == "" {
			return title.IDs.TMDB
		}
	}
	return 0
}

// localArrForRoot returns Arr-asserted identities for the files an
// Arr manages under one local root, keyed by path relative to the
// root. It reads the stored Arr snapshots (no Arr round trips) and
// translates paths with the connection's mappings: the owner's
// manual mapping first, then the ones discovery worked out from
// real files (arr_local_roots). With no Arr configured, or no
// mapping, every file takes Ether's own matching path.
func (a *App) localArrForRoot(ctx context.Context, root localmedia.Root) (map[string]identify.ArrInfo, error) {
	if a.cfg == nil || a.db == nil || strings.TrimSpace(root.Path) == "" {
		return nil, nil
	}
	rootPath := filepath.Clean(root.Path)
	out := map[string]identify.ArrInfo{}
	for _, row := range a.cfg.Read().ArrIntegrations {
		if row.Disabled {
			continue
		}
		mappings := a.arrPathMappings(ctx, row)
		if len(mappings) == 0 {
			continue
		}
		source := core.CatalogueSourceStorageKey(core.ArrCatalogueSourcePrefix + row.ID)
		rows, err := a.db.QueryContext(ctx,
			`SELECT key, data FROM arr_titles WHERE source_id=? AND arr_url=?`, source, row.URL)
		if err != nil {
			return nil, err
		}
		type stored struct {
			key  int64
			data string
		}
		var items []stored
		for rows.Next() {
			var s stored
			if err := rows.Scan(&s.key, &s.data); err != nil {
				_ = rows.Close()
				return nil, err
			}
			items = append(items, s)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()

		for _, s := range items {
			var item collections.ArrItem
			if json.Unmarshal([]byte(s.data), &item) != nil {
				continue
			}
			ids := identify.IDs{TMDB: item.TMDB, IMDB: strings.TrimSpace(item.IMDB), TVDB: item.TVDB}
			if tmdb := core.RatingKey(s.key).TMDB(); ids.TMDB == 0 {
				ids.TMDB = tmdb
			}
			put := func(raw string, info identify.ArrInfo) {
				if raw == "" {
					return
				}
				for _, m := range mappings {
					rel, ok := relativeArrPath(m.ArrRoot, slashArrPath(raw))
					if !ok {
						continue
					}
					etherAbs := filepath.Join(m.EtherRoot, filepath.FromSlash(rel))
					rootRel, ok := folderRel(rootPath, etherAbs)
					if !ok || rootRel == "" {
						continue
					}
					normalized, err := localmedia.NormalizeRelPath(filepath.ToSlash(rootRel))
					if err == nil {
						out[normalized] = info
						return
					}
				}
			}
			if row.Kind == "sonarr" {
				byPath := map[string]*identify.ArrInfo{}
				var order []string
				for _, ep := range item.EpisodePaths {
					info, ok := byPath[ep.Path]
					if !ok {
						info = &identify.ArrInfo{IDs: ids, Kind: "episode", Season: ep.Season}
						byPath[ep.Path] = info
						order = append(order, ep.Path)
					}
					if ep.Episode > 0 {
						info.Episodes = append(info.Episodes, ep.Episode)
					}
				}
				for _, p := range order {
					info := byPath[p]
					sort.Ints(info.Episodes)
					put(p, *info)
				}
				continue
			}
			if raw := arrPlaybackPath(item, 0, 0); raw != "" {
				put(raw, identify.ArrInfo{IDs: ids, Kind: "movie"})
			}
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// localPlaybackGate pauses scanning on a device while a local file
// from that device is playing. A session counts when its resolved
// release is a native local file whose root sits on the device the
// scanner asked about. File-to-device answers are cached: a file's
// device never changes under a live root.
type localPlaybackGate struct {
	app *App

	mu      sync.Mutex
	devices map[int64]string // local file id -> scanner device id
}

func (g *localPlaybackGate) Busy(device string) bool {
	if device == "" || g.app == nil || g.app.playback == nil {
		return false
	}
	svc := g.app.localMediaService()
	if svc == nil {
		return false
	}
	for _, s := range g.app.playback.Sessions() {
		if s == nil || s.Resolution == nil {
			continue
		}
		fileID, ok := localmedia.ParseGUID(s.Resolution.Release.GUID)
		if !ok {
			continue
		}
		if g.deviceOf(svc, fileID) == device {
			return true
		}
	}
	return false
}

func (g *localPlaybackGate) deviceOf(svc *localmedia.Service, fileID int64) string {
	g.mu.Lock()
	if dev, ok := g.devices[fileID]; ok {
		g.mu.Unlock()
		return dev
	}
	g.mu.Unlock()

	ctx := context.Background()
	f, err := svc.GetFile(ctx, fileID)
	if err != nil {
		return ""
	}
	root, err := svc.GetRoot(ctx, f.RootID)
	if err != nil || root.DeviceID == "" {
		return ""
	}
	g.mu.Lock()
	if g.devices == nil {
		g.devices = map[int64]string{}
	}
	if len(g.devices) >= 1024 {
		g.devices = map[int64]string{}
	}
	g.devices[fileID] = root.DeviceID
	g.mu.Unlock()
	return root.DeviceID
}
