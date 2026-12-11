package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/localmedia"
)

// Arr root discovery (0.4, spec item 9): Ether reads each Arr's root
// folders, works out which folder Ether sees them as by checking known
// files (existence and size), and adds each folder it can read as a
// native Local folders root. Files then scan and play as local-file:
// releases, with Arr identity supplied through localArrForRoot.
//
// Discovery runs when a connection is saved or tested and at the end
// of the existing Arr catalogue sync. It never runs on a client path.

// ArrPathMapping says which folder Ether sees one Arr root folder as.
type ArrPathMapping struct {
	ArrRoot   string `json:"arrRoot"`
	EtherRoot string `json:"etherRoot"`
	Manual    bool   `json:"manual,omitempty"`
}

// ArrRootDiscovery is the outcome for one connection. Unseen lists
// Arr root folders Ether could not find a readable folder for.
type ArrRootDiscovery struct {
	ConnectionID string           `json:"connectionId"`
	Mappings     []ArrPathMapping `json:"mappings"`
	Unseen       []string         `json:"unseen,omitempty"`
}

// arrStatSize reports a regular file's size; ok is false when the
// path is missing or not a regular file.
type arrStatSize func(absPath string) (size int64, ok bool)

func osArrStatSize(absPath string) (int64, bool) {
	fi, err := os.Stat(absPath)
	if err != nil || !fi.Mode().IsRegular() {
		return 0, false
	}
	return fi.Size(), true
}

const maxArrDiscoveryChecks = 8

// DiscoverArrMappings works out the Arr root -> Ether root mapping
// for one connection. It is pure apart from stat, so tests can drive
// it with a fake filesystem. The owner's manual mapping (row.ArrPath
// -> row.EtherPath) always wins. A discovered mapping is accepted
// only when real files check out: at least one known file present
// with the size the Arr recorded, no present file with a different
// size, and at least half of the sampled files present.
func DiscoverArrMappings(row config.ArrIntegration, arrRoots []string, known []collections.ArrKnownFile, localRoots []string, stat arrStatSize) ArrRootDiscovery {
	out := ArrRootDiscovery{ConnectionID: row.ID}
	if stat == nil {
		stat = osArrStatSize
	}
	// Normalize and deduplicate Arr roots up front so Windows backslashes
	// and trailing slashes match when grouping samples and mapping.
	normRoots := make([]string, 0, len(arrRoots))
	for _, root := range arrRoots {
		norm := normalizeArrPath(root)
		if norm == "" {
			continue
		}
		dup := false
		for _, have := range normRoots {
			if sameArrPath(have, norm) {
				dup = true
				break
			}
		}
		if !dup {
			normRoots = append(normRoots, norm)
		}
	}
	// Group sampled known files (with recorded sizes) by the deepest Arr
	// root that contains them.
	samples := map[string][]collections.ArrKnownFile{}
	for _, f := range known {
		if f.Size <= 0 {
			continue
		}
		raw := slashArrPath(f.Path)
		best := ""
		for _, root := range normRoots {
			if _, ok := relativeArrPath(root, raw); ok && len(root) > len(best) {
				best = root
			}
		}
		if best != "" && len(samples[best]) < maxArrDiscoveryChecks {
			samples[best] = append(samples[best], f)
		}
	}
	for _, arrRoot := range normRoots {
		// The owner's manual mapping wins, checked only for
		// readability by the caller before it becomes a root.
		if ether := manualEtherRoot(row, arrRoot); ether != "" {
			out.Mappings = append(out.Mappings, ArrPathMapping{ArrRoot: arrRoot, EtherRoot: ether, Manual: true})
			continue
		}
		files := samples[arrRoot]
		if len(files) == 0 {
			// Nothing with a recorded size to check against: no evidence, no mapping.
			out.Unseen = append(out.Unseen, arrRoot)
			continue
		}
		found := ""
		for _, candidate := range arrCandidateRoots(arrRoot, localRoots) {
			if mappingChecksOut(arrRoot, candidate, files, stat) {
				found = candidate
				break
			}
		}
		if found == "" {
			out.Unseen = append(out.Unseen, arrRoot)
			continue
		}
		out.Mappings = append(out.Mappings, ArrPathMapping{ArrRoot: arrRoot, EtherRoot: found})
	}
	sort.Slice(out.Mappings, func(i, j int) bool { return out.Mappings[i].ArrRoot < out.Mappings[j].ArrRoot })
	sort.Strings(out.Unseen)
	return out
}

// manualEtherRoot maps one Arr root through the owner's saved
// ArrPath -> EtherPath mapping, or "" when it does not apply.
func manualEtherRoot(row config.ArrIntegration, arrRoot string) string {
	if row.ArrPath == "" || row.EtherPath == "" {
		return ""
	}
	from := normalizeArrPath(row.ArrPath)
	root := normalizeArrPath(arrRoot)
	if sameArrPath(root, from) {
		return filepath.Clean(row.EtherPath)
	}
	if rel, ok := relativeArrPath(from, root); ok {
		return filepath.Join(row.EtherPath, filepath.FromSlash(rel))
	}
	return ""
}

// arrCandidateRoots lists the Ether folders worth trying for one Arr
// root: the same path, each existing Local folders root, children of
// existing roots sharing a path anchor or the Arr root's last segment
// (e.g. local root /mnt/media with Arr root /data/media/movies ->
// /mnt/media/movies), siblings under a local root's parent, and the
// local root's parent itself. Every candidate is still verified against
// real files and sizes by mappingChecksOut.
func arrCandidateRoots(arrRoot string, localRoots []string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(p string) {
		p = filepath.Clean(p)
		if p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	// Try the Arr path directly only if it already names an absolute path
	// on this host. On Windows, /movies would resolve on the current drive.
	if filepath.IsAbs(arrRoot) {
		add(arrRoot)
	}
	trimmed := strings.Trim(arrRoot, "/")
	var arrSegs []string
	if trimmed != "" {
		arrSegs = strings.Split(trimmed, "/")
	}
	for _, local := range localRoots {
		add(local)
		localTrim := strings.Trim(filepath.ToSlash(local), "/")
		var localSegs []string
		if localTrim != "" {
			localSegs = strings.Split(localTrim, "/")
		}
		// If the local root ends with an earlier segment of arrRoot
		// (e.g. /mnt/media vs /data/media/movies), try appending the
		// remaining tail (/mnt/media/movies).
		if len(localSegs) > 0 && len(arrSegs) > 1 {
			localLast := localSegs[len(localSegs)-1]
			for i := len(arrSegs) - 2; i >= 0; i-- {
				if strings.EqualFold(arrSegs[i], localLast) {
					tail := filepath.Join(arrSegs[i+1:]...)
					add(filepath.Join(local, tail))
					break
				}
			}
		}
		if len(arrSegs) > 0 {
			last := arrSegs[len(arrSegs)-1]
			// Child of an existing parent root (/mnt/media -> /mnt/media/movies).
			add(filepath.Join(local, last))
			// Sibling under an existing root's parent (/mnt/media/tv -> /mnt/media/movies).
			add(filepath.Join(filepath.Dir(local), last))
		}
		// Parent of an existing narrower root (/mnt/media/movies/4k -> /mnt/media/movies).
		add(filepath.Dir(local))
	}
	return out
}

func mappingChecksOut(arrRoot, etherRoot string, files []collections.ArrKnownFile, stat arrStatSize) bool {
	verified, present := 0, 0
	for _, f := range files {
		rel, ok := relativeArrPath(arrRoot, slashArrPath(f.Path))
		if !ok {
			continue
		}
		size, exists := stat(filepath.Join(etherRoot, filepath.FromSlash(rel)))
		if !exists {
			continue
		}
		present++
		if f.Size > 0 {
			if size != f.Size {
				return false // a real file of the wrong size: wrong folder
			}
			verified++
		}
	}
	return verified > 0 && present*2 >= len(files)
}

// readableDir reports whether Ether can list a folder.
func readableDir(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil || !fi.IsDir() {
		return false
	}
	_, err = f.Readdirnames(1)
	return err == nil || err == io.EOF
}

// storedArrKnownFiles samples known files from the stored snapshot
// for one connection. It reads stored rows only; no Arr round trips.
func (a *App) storedArrKnownFiles(ctx context.Context, row config.ArrIntegration, limit int) ([]collections.ArrKnownFile, error) {
	source := core.CatalogueSourceStorageKey(core.ArrCatalogueSourcePrefix + row.ID)
	rows, err := a.db.QueryContext(ctx, `SELECT data FROM arr_titles WHERE source_id=? AND arr_url=?`, source, row.URL)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []collections.ArrKnownFile
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		var item collections.ArrItem
		if json.Unmarshal([]byte(data), &item) != nil {
			continue
		}
		out = append(out, item.KnownFiles()...)
		if len(out) >= limit {
			break
		}
	}
	return out, rows.Err()
}

// computeArrDiscovery works out the mappings for one connection
// without storing anything or creating roots (the Test button's
// view of a connection that may never be saved).
func (a *App) computeArrDiscovery(ctx context.Context, row config.ArrIntegration) (ArrRootDiscovery, error) {
	if a.db == nil || row.Disabled {
		return ArrRootDiscovery{ConnectionID: row.ID}, nil
	}
	folders, err := collections.ReadArrRootFolders(ctx, row)
	if err != nil {
		return ArrRootDiscovery{}, err
	}
	arrRoots := make([]string, 0, len(folders))
	for _, f := range folders {
		arrRoots = append(arrRoots, f.Path)
	}
	known, err := a.storedArrKnownFiles(ctx, row, 512)
	if err != nil {
		return ArrRootDiscovery{}, err
	}
	var localRoots []string
	svc := a.localMediaService()
	if svc != nil {
		roots, err := svc.ListRoots(ctx, 0)
		if err != nil {
			return ArrRootDiscovery{}, err
		}
		for _, r := range roots {
			localRoots = append(localRoots, r.Path)
		}
	}
	disc := DiscoverArrMappings(row, arrRoots, known, localRoots, nil)
	// A mapping only becomes a root when Ether can read the folder.
	kept := disc.Mappings[:0]
	for _, m := range disc.Mappings {
		if readableDir(m.EtherRoot) {
			kept = append(kept, m)
		} else {
			disc.Unseen = append(disc.Unseen, m.ArrRoot)
		}
	}
	disc.Mappings = kept
	sort.Strings(disc.Unseen)
	return disc, nil
}

// discoverArrLocalRoots runs discovery for one connection, stores
// the result, and makes every readable Ether folder a Local folders
// root. Best effort by design: callers log and move on.
func (a *App) discoverArrLocalRoots(ctx context.Context, row config.ArrIntegration) (ArrRootDiscovery, error) {
	disc, err := a.computeArrDiscovery(ctx, row)
	if err != nil {
		return disc, err
	}
	if err := a.storeArrLocalRoots(ctx, disc); err != nil {
		return disc, err
	}
	if svc := a.localMediaService(); svc != nil {
		existing, err := svc.ListRoots(ctx, 0)
		if err != nil {
			return disc, err
		}
		// Create parent roots before any nested child mappings.
		ordered := append([]ArrPathMapping(nil), disc.Mappings...)
		sort.Slice(ordered, func(i, j int) bool {
			ci, cj := filepath.Clean(ordered[i].EtherRoot), filepath.Clean(ordered[j].EtherRoot)
			if len(ci) != len(cj) {
				return len(ci) < len(cj)
			}
			return ci < cj
		})
		for _, m := range ordered {
			if err := a.ensureArrLocalRoot(ctx, svc, row, m); err != nil && a.log != nil {
				a.log.Warn("could not add the Arr folder as a local folder", "connection", row.ID, "folder", m.EtherRoot, "err", err)
			}
		}
		// Existing roots (including those imported from the old plugin)
		// may have scanned before this Arr snapshot or mapping was ready.
		// New roots are kicked by ensureArrLocalRoot.
		if len(disc.Mappings) > 0 && len(existing) > 0 {
			runner := a.localRunner()
			for _, root := range existing {
				for _, m := range disc.Mappings {
					if folderCovers(root.Path, m.EtherRoot) || folderCovers(m.EtherRoot, root.Path) {
						runner.Kick(fmt.Sprint(root.ID))
						break
					}
				}
			}
		}
	}
	if moved, remaining, merr := a.migrateArrFileReleasesCount(ctx); merr != nil {
		if a.log != nil {
			a.log.Warn("could not move saved Arr file choices yet", "err", merr)
		}
	} else {
		if remaining == 0 {
			a.arrFileMigrationDone.Store(true)
		}
		if moved > 0 && a.resolver != nil {
			a.resolver.ReloadStoredChoices(ctx)
		}
	}
	return disc, nil
}

// maybeMigrateArrFileReleases runs as a Runner OnScanFinished hook so
// pre-0.4 arr-file: pins, viewer choices, and resume rows migrate as
// soon as the first local scan populates local_files (rather than
// waiting for another Arr sync). Once zero arr-file: rows remain, the
// atomic gate makes subsequent scans a zero-query no-op.
func (a *App) maybeMigrateArrFileReleases(ctx context.Context, _ localmedia.Root) {
	if a.arrFileMigrationDone.Load() {
		return
	}
	moved, remaining, err := a.migrateArrFileReleasesCount(ctx)
	if err != nil {
		if a.log != nil {
			a.log.Warn("could not move saved Arr file choices after scan", "err", err)
		}
		return
	}
	if remaining == 0 {
		a.arrFileMigrationDone.Store(true)
	}
	if moved > 0 && a.resolver != nil {
		a.resolver.ReloadStoredChoices(ctx)
	}
}

// migrateArrFileReleases moves stored release references from the
// retired arr-file: releases onto the matching local-file: release
// (0.4). It covers owner pins (resolver_pins), remembered viewer
// choices (resolver_viewer_choices) and resume rows
// (playback_resume). Watch state and history are keyed by title,
// not by release, so they need no move. A row whose file has not
// been scanned yet is left untouched and retried after the next scan;
// nothing is deleted on uncertainty. It returns how many rows were
// rewritten.
func (a *App) migrateArrFileReleases(ctx context.Context) (int, error) {
	moved, _, err := a.migrateArrFileReleasesCount(ctx)
	return moved, err
}

func (a *App) migrateArrFileReleasesCount(ctx context.Context) (int, int, error) {
	svc := a.localMediaService()
	if svc == nil || a.db == nil {
		return 0, 0, nil
	}
	moved, remaining := 0, 0
	for _, table := range []string{"resolver_pins", "resolver_viewer_choices", "playback_resume"} {
		n, rem, err := a.migrateArrFileTable(ctx, svc, table)
		if err != nil {
			if strings.Contains(err.Error(), "no such table") || strings.Contains(err.Error(), "does not exist") {
				continue
			}
			return moved, remaining, err
		}
		moved += n
		remaining += rem
	}
	return moved, remaining, nil
}

func (a *App) migrateArrFileTable(ctx context.Context, svc *localmedia.Service, table string) (int, int, error) {
	rows, err := a.db.QueryContext(ctx, `SELECT rating_key, release_id, release_json FROM `+table+` WHERE release_json LIKE '%arr-file:%'`)
	if err != nil {
		return 0, 0, err
	}
	type pendingKey struct {
		key       core.RatingKey
		releaseID string
	}
	type pending struct {
		key       core.RatingKey
		releaseID string
		rel       core.Release
	}
	seen := map[pendingKey]bool{}
	var todo []pending
	for rows.Next() {
		var keyInt int64
		var id, data string
		if err := rows.Scan(&keyInt, &id, &data); err != nil {
			_ = rows.Close()
			return 0, 0, err
		}
		var rel core.Release
		if json.Unmarshal([]byte(data), &rel) != nil || !strings.HasPrefix(rel.GUID, "arr-file:") {
			continue
		}
		pk := pendingKey{key: core.RatingKey(keyInt), releaseID: id}
		if seen[pk] {
			continue
		}
		seen[pk] = true
		todo = append(todo, pending{key: pk.key, releaseID: id, rel: rel})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, 0, err
	}
	_ = rows.Close()

	moved, remaining := 0, 0
	for _, p := range todo {
		replacement, ok := a.localReplacementForArrRelease(ctx, svc, p.key, p.rel)
		if !ok {
			remaining++
			continue
		}
		data, err := json.Marshal(replacement)
		if err != nil {
			return moved, remaining, err
		}
		res, err := a.db.ExecContext(ctx, `UPDATE `+table+` SET release_id=?, release_json=? WHERE rating_key=? AND release_id=?`,
			replacement.ID, string(data), int64(p.key), p.releaseID)
		if err != nil {
			return moved, remaining, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			moved += int(n)
		}
	}
	return moved, remaining, nil
}

// localReplacementForArrRelease finds the local-file release for
// the same title and file: same file name wins (including retired
// .strm names that dropped the .strm suffix), then same size,
// then a single candidate. Anything ambiguous is left alone.
func (a *App) localReplacementForArrRelease(ctx context.Context, svc *localmedia.Service, key core.RatingKey, old core.Release) (core.Release, bool) {
	ids := old.TitleIDs
	if tmdb := key.TMDB(); tmdb > 0 {
		ids.TMDB = tmdb
	}
	if ids.TMDB == 0 && ids.IMDB == "" && ids.TVDB == 0 {
		return core.Release{}, false
	}
	var id localmedia.TitleIdentity
	season, episode := -1, 0
	switch key.Kind() {
	case core.KindMovie:
		id = localmedia.IdentityFromIDs(ids, "movie")
	case core.KindEpisode:
		id = localmedia.IdentityFromIDs(ids, "episode")
		season, episode = key.Season(), key.Episode()
	default:
		return core.Release{}, false
	}
	candidates, err := svc.LocalReleases(ctx, id, season, episode)
	if err != nil || len(candidates) == 0 {
		return core.Release{}, false
	}
	for _, c := range candidates {
		if c.Name == old.Name {
			return c, true
		}
	}
	// Retired arr-file .strm releases stored the stem without ".strm"
	// and Size 0, while native local .strm releases keep ".strm".
	if old.Size == 0 && old.Name != "" {
		var byStem []core.Release
		for _, c := range candidates {
			if strings.HasSuffix(strings.ToLower(c.Name), ".strm") &&
				strings.TrimSuffix(c.Name, filepath.Ext(c.Name)) == old.Name {
				byStem = append(byStem, c)
			}
		}
		if len(byStem) == 1 {
			return byStem[0], true
		}
	}
	if old.Size > 0 {
		var bySize []core.Release
		for _, c := range candidates {
			if c.Size == old.Size {
				bySize = append(bySize, c)
			}
		}
		if len(bySize) == 1 {
			return bySize[0], true
		}
	}
	if len(candidates) == 1 {
		return candidates[0], true
	}
	return core.Release{}, false
}

func (a *App) storeArrLocalRoots(ctx context.Context, disc ArrRootDiscovery) error {
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	// Load existing non-manual mappings so a temporarily offline NAS
	// folder during an Arr sync does not wipe out a previously verified
	// mapping. If the previous folder IS readable and failed checks, it
	// is replaced with unseen (ether_root='').
	prevDiscovered := map[string]string{}
	if rows, qerr := tx.QueryContext(ctx, `SELECT arr_root, ether_root FROM arr_local_roots WHERE connection_id=? AND manual=0 AND ether_root<>''`, disc.ConnectionID); qerr == nil {
		for rows.Next() {
			var ar, er string
			if rows.Scan(&ar, &er) == nil {
				prevDiscovered[ar] = er
			}
		}
		_ = rows.Close()
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM arr_local_roots WHERE connection_id=?`, disc.ConnectionID); err != nil {
		return err
	}
	now := time.Now().Unix()
	for _, m := range disc.Mappings {
		manual := 0
		if m.Manual {
			manual = 1
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO arr_local_roots(connection_id,arr_root,ether_root,manual,updated_at) VALUES(?,?,?,?,?)`,
			disc.ConnectionID, m.ArrRoot, m.EtherRoot, manual, now); err != nil {
			return err
		}
	}
	for _, unseen := range disc.Unseen {
		preserved := ""
		for prevArr, prevEther := range prevDiscovered {
			if sameArrPath(prevArr, unseen) && !readableDir(prevEther) {
				preserved = prevEther
				break
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO arr_local_roots(connection_id,arr_root,ether_root,manual,updated_at) VALUES(?,?,?,0,?) ON CONFLICT DO NOTHING`,
			disc.ConnectionID, unseen, preserved, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// arrPathMappings returns the mappings localArrForRoot translates
// with: the owner's manual mapping first, then stored discoveries.
func (a *App) arrPathMappings(ctx context.Context, row config.ArrIntegration) []ArrPathMapping {
	var out []ArrPathMapping
	if row.ArrPath != "" && row.EtherPath != "" {
		out = append(out, ArrPathMapping{
			ArrRoot:   normalizeArrPath(row.ArrPath),
			EtherRoot: filepath.Clean(row.EtherPath), Manual: true,
		})
	}
	if a.db == nil {
		return out
	}
	rows, err := a.db.QueryContext(ctx, `SELECT arr_root,ether_root,manual FROM arr_local_roots WHERE connection_id=? AND ether_root<>'' ORDER BY manual DESC, LENGTH(arr_root) DESC`, row.ID)
	if err != nil {
		return out
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var m ArrPathMapping
		var manual int
		if err := rows.Scan(&m.ArrRoot, &m.EtherRoot, &manual); err != nil {
			return out
		}
		m.Manual = manual != 0
		duplicate := false
		for _, have := range out {
			if sameArrPath(have.ArrRoot, m.ArrRoot) && have.EtherRoot == m.EtherRoot {
				duplicate = true
			}
		}
		if !duplicate {
			out = append(out, m)
		}
	}
	return out
}

// arrFolderError is the plain-words connection status for root
// folders Ether cannot see, e.g. "Ether can't see Radarr's folder
// /movies". Empty when every folder is mapped or none are known.
func (a *App) arrFolderError(ctx context.Context, row config.ArrIntegration) string {
	if a.db == nil || row.Disabled {
		return ""
	}
	rows, err := a.db.QueryContext(ctx, `SELECT arr_root FROM arr_local_roots WHERE connection_id=? AND ether_root='' ORDER BY arr_root`, row.ID)
	if err != nil {
		return ""
	}
	defer func() { _ = rows.Close() }()
	var unseen []string
	for rows.Next() {
		var root string
		if err := rows.Scan(&root); err != nil {
			return ""
		}
		unseen = append(unseen, root)
	}
	if len(unseen) == 0 {
		return ""
	}
	return fmt.Sprintf("Ether can't see %s's folder %s", row.Brand(), strings.Join(unseen, ", "))
}

// ensureArrLocalRoot makes one mapped Ether folder a Local folders
// root: an existing root covering the folder is used as-is, an
// overlapping ancestor over an existing child root is skipped to avoid
// double-scanning, and otherwise the folder joins the "Movies on disk"
// / "Shows on disk" library for its kind.
func (a *App) ensureArrLocalRoot(ctx context.Context, svc *localmedia.Service, row config.ArrIntegration, m ArrPathMapping) error {
	if !readableDir(m.EtherRoot) {
		return nil
	}
	a.localRootMu.Lock()
	defer a.localRootMu.Unlock()

	roots, err := svc.ListRoots(ctx, 0)
	if err != nil {
		return err
	}
	for _, r := range roots {
		if folderCovers(r.Path, m.EtherRoot) {
			return nil
		}
	}
	for _, r := range roots {
		if folderCovers(m.EtherRoot, r.Path) {
			if a.log != nil {
				a.log.Warn("skipping Arr folder that encloses an existing local root", "connection", row.ID, "folder", m.EtherRoot, "existing", r.Path)
			}
			return nil
		}
	}
	if a.libraries == nil {
		return fmt.Errorf("libraries unavailable")
	}
	name := "Movies on disk"
	if row.Kind == "sonarr" {
		name = "Shows on disk"
	}
	libs, err := a.libraries.List(ctx)
	if err != nil {
		return err
	}
	var libID core.LibraryID
	for _, lib := range libs {
		if lib.Source == core.LibraryLocalFolders && lib.Name == name {
			libID = lib.ID
			break
		}
	}
	if libID == 0 {
		lib, err := a.libraries.CreateLocalFolders(ctx, name, core.Presentations{}, libraries.WithoutClientPresentations())
		if err != nil {
			return err
		}
		libID = lib.ID
	}
	root, err := svc.CreateRoot(ctx, libID, m.EtherRoot)
	if err != nil {
		return err
	}
	if runner := a.localRunner(); runner != nil {
		runner.AddRoot(localmedia.RootRef{ID: fmt.Sprint(root.ID), Path: root.Path})
		runner.Kick(fmt.Sprint(root.ID))
	}
	return nil
}

// localTitleFileIssue reports, for the Arr title facts, whether a
// title the Arr has on disk is playable as a native local file:
// "" when a matched local file is on an online root, "mapping"
// when Ether cannot see one of the connection's folders, and
// "unknown" while no local file has been matched yet (the first
// scan may still be running, so it never claims "unreachable").
func (a *App) localTitleFileIssue(ctx context.Context, row config.ArrIntegration, title *core.Title) string {
	svc := a.localMediaService()
	if svc == nil || title == nil {
		return "unknown"
	}
	id := localmedia.IdentityFromIDs(title.IDs, string(title.Type))
	if title.Type == core.TypeMovie {
		if svc.HasLocalFile(ctx, id, -1, 0) {
			return ""
		}
	} else if title.Type == core.TypeShow {
		if svc.HasLocalFile(ctx, id, 1, 1) || a.hasAnyLocalEpisode(ctx, id) {
			return ""
		}
	}
	if a.arrFolderError(ctx, row) != "" {
		return "mapping"
	}
	return "unknown"
}

// hasAnyLocalEpisode reports whether any readable episode file on an
// online root is matched to a show identity, without naming a season
// or episode.
func (a *App) hasAnyLocalEpisode(ctx context.Context, id localmedia.TitleIdentity) bool {
	if a.db == nil || id.TMDB == 0 {
		return false
	}
	var one int
	err := a.db.QueryRowContext(ctx, `SELECT 1 FROM local_files f
		JOIN local_roots r ON r.id=f.root_id
		WHERE f.match_state='matched' AND f.match_kind='episode' AND f.tmdb=?
		AND f.missing_since=0 AND f.unreadable=0 AND r.online<>0
		LIMIT 1`, id.TMDB).Scan(&one)
	return err == nil && one == 1
}

// arrEventDirs translates the Arr paths a webhook named into
// targeted rescans: (root id, directory relative to the root)
// pairs, deduplicated. An existing folder or a vanished folder already
// recorded in local_dirs rescans itself (avoiding a full root walk on
// MovieDelete/SeriesDelete); anything else rescans its parent folder.
func (a *App) arrEventDirs(ctx context.Context, row config.ArrIntegration, paths []string) [][2]string {
	svc := a.localMediaService()
	if svc == nil || len(paths) == 0 {
		return nil
	}
	mappings := a.arrPathMappings(ctx, row)
	if len(mappings) == 0 {
		return nil
	}
	roots, err := svc.ListRoots(ctx, 0)
	if err != nil {
		return nil
	}
	seen := map[[2]string]bool{}
	var out [][2]string
	for _, raw := range paths {
		var etherAbs string
		for _, m := range mappings {
			if rel, ok := relativeArrPath(m.ArrRoot, slashArrPath(raw)); ok {
				etherAbs = filepath.Join(m.EtherRoot, filepath.FromSlash(rel))
				break
			}
			if sameArrPath(raw, m.ArrRoot) {
				etherAbs = m.EtherRoot
				break
			}
		}
		if etherAbs == "" {
			continue
		}
		dir := etherAbs
		if fi, err := os.Stat(etherAbs); err != nil || !fi.IsDir() {
			if !a.isKnownLocalDir(ctx, roots, etherAbs) {
				dir = filepath.Dir(etherAbs)
			}
		}
		for _, root := range roots {
			rel, ok := folderRel(root.Path, dir)
			if !ok {
				continue
			}
			pair := [2]string{fmt.Sprint(root.ID), rel}
			if !seen[pair] {
				seen[pair] = true
				out = append(out, pair)
			}
			break
		}
	}
	return out
}

func (a *App) isKnownLocalDir(ctx context.Context, roots []localmedia.Root, abs string) bool {
	if a.db == nil {
		return false
	}
	for _, root := range roots {
		rel, ok := folderRel(root.Path, abs)
		if !ok || rel == "" {
			continue
		}
		var one int
		if a.db.QueryRowContext(ctx, `SELECT 1 FROM local_dirs WHERE root_id=? AND relpath=?`, root.ID, rel).Scan(&one) == nil && one == 1 {
			return true
		}
	}
	return false
}

// rescanArrEventFolders turns one Arr webhook into targeted
// rescans of the folders it named, never a full scan.
func (a *App) rescanArrEventFolders(ctx context.Context, row config.ArrIntegration, paths []string) {
	runner := a.localRunner()
	if runner == nil {
		return
	}
	for _, pair := range a.arrEventDirs(ctx, row, paths) {
		runner.KickDir(pair[0], pair[1])
	}
}

// canonicalFolder resolves symlinks on p (or on its deepest existing
// ancestor when p itself has been deleted) and cleans the path.
func canonicalFolder(p string) string {
	clean := filepath.Clean(p)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return filepath.Clean(resolved)
	}
	var tail []string
	cur := clean
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := make([]string, 0, len(tail)+1)
			parts = append(parts, resolved)
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Clean(filepath.Join(parts...))
		}
	}
}

// folderRel returns the slash-separated path of child relative to
// parent when parent equals ("") or encloses child (resolving symlinks
// on both sides).
func folderRel(parent, child string) (string, bool) {
	rel, err := filepath.Rel(canonicalFolder(parent), canonicalFolder(child))
	if err != nil {
		return "", false
	}
	if rel == "." {
		return "", true
	}
	if !filepath.IsLocal(rel) {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

func folderCovers(parent, child string) bool {
	_, ok := folderRel(parent, child)
	return ok
}
