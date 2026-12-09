package localmedia

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// GUIDPrefix namespaces native local-file releases: "local-file:<file id>".
const GUIDPrefix = "local-file:"

func GUIDFor(fileID int64) string { return GUIDPrefix + strconv.FormatInt(fileID, 10) }

// ReleaseIDFor returns the deterministic release ID for a local-file GUID.
func ReleaseIDFor(guid string) string {
	return fmt.Sprintf("local:%x", sha256.Sum256([]byte(guid)))
}

// ParseGUID extracts the file id from a local-file GUID.
func ParseGUID(guid string) (int64, bool) {
	rest, ok := strings.CutPrefix(guid, GUIDPrefix)
	if !ok {
		return 0, false
	}
	id, err := strconv.ParseInt(rest, 10, 64)
	return id, err == nil && id > 0
}

// identityMatchCTE builds a UNION CTE over only the non-zero identity keys
// present in id. Each branch repeats the partial-index predicate so SQLite
// and PostgreSQL use covering index searches rather than scanning local_files.
func identityMatchCTE(id TitleIdentity) (string, []any, bool) {
	var branches []string
	var args []any
	if id.Key != 0 {
		branches = append(branches, `SELECT id FROM local_files WHERE match_state='matched' AND title_key<>0 AND title_key=?`)
		args = append(args, int64(id.Key))
	}
	if id.TMDB != 0 {
		branches = append(branches, `SELECT id FROM local_files WHERE match_state='matched' AND tmdb<>0 AND tmdb=?`)
		args = append(args, id.TMDB)
	}
	if id.IMDB != "" {
		branches = append(branches, `SELECT id FROM local_files WHERE match_state='matched' AND imdb<>'' AND imdb=?`)
		args = append(args, id.IMDB)
	}
	if id.TVDB != 0 {
		branches = append(branches, `SELECT id FROM local_files WHERE match_state='matched' AND tvdb<>0 AND tvdb=?`)
		args = append(args, id.TVDB)
	}
	if id.AniDB != 0 {
		branches = append(branches, `SELECT id FROM local_files WHERE match_state='matched' AND anidb<>0 AND anidb=?`)
		args = append(args, id.AniDB)
	}
	if len(branches) == 0 {
		return "", nil, false
	}
	return `WITH matches(id) AS (` + strings.Join(branches, ` UNION `) + `) `, args, true
}

func appendAllowedLibrariesFilter(ctx context.Context, q string, args []any) (string, []any) {
	allowed, restricted := core.CatalogViewerAllowedLibraries(ctx)
	if !restricted {
		return q, args
	}
	placeholders := make([]string, len(allowed))
	for i, libID := range allowed {
		placeholders[i] = "?"
		args = append(args, int64(libID))
	}
	return q + ` AND r.library_id IN (` + strings.Join(placeholders, ",") + `)`, args
}

// LocalReleases offers the matched local files for one title as releases on
// the catalogue title (spec item 2). One indexed query; season<0 asks for a
// movie, otherwise the file must carry that season/episode. Files on an
// offline root, or marked missing, are not offered, so playback falls back
// to streaming without anyone noticing. Quality and HDR facts come from
// the import probe when one is stored, else from the file name.
func (s *Service) LocalReleases(ctx context.Context, id TitleIdentity, season, episode int) ([]core.Release, error) {
	cte, args, ok := identityMatchCTE(id)
	if !ok {
		return nil, nil
	}
	var q string
	if season < 0 {
		q = cte + `SELECT f.id, f.relpath, f.size, f.mtime, f.match_kind, f.season, f.edition, f.probe, f.kind, -1, 0
			FROM matches m
			JOIN local_files f ON f.id=m.id
			JOIN local_roots r ON r.id=f.root_id
			WHERE r.online<>0 AND f.match_state='matched' AND f.missing_since=0 AND f.unreadable=0 AND (f.size>0 OR f.kind=?)
			AND f.kind IN (?, ?, ?) AND f.match_kind='movie'`
		args = append(args, int(KindDisc), int(KindVideo), int(KindDisc), int(KindStrm))
		q, args = appendAllowedLibrariesFilter(ctx, q, args)
		q += ` ORDER BY f.size DESC, f.id`
	} else {
		q = cte + `SELECT f.id, f.relpath, f.size, f.mtime, f.match_kind, f.season, f.edition, f.probe, f.kind,
			COALESCE(ep.season, -1), COALESCE(ep.episode, 0)
			FROM matches m
			JOIN local_files f ON f.id=m.id
			JOIN local_roots r ON r.id=f.root_id
			LEFT JOIN local_file_episodes ep ON ep.file_id=f.id
			WHERE r.online<>0 AND f.match_state='matched' AND f.missing_since=0 AND f.unreadable=0 AND (f.size>0 OR f.kind=?)
			AND f.kind IN (?, ?, ?) AND f.match_kind='episode'
			AND EXISTS (SELECT 1 FROM local_file_episodes e WHERE e.file_id=f.id AND e.season=? AND e.episode=?)`
		args = append(args, int(KindDisc), int(KindVideo), int(KindDisc), int(KindStrm), season, episode)
		q, args = appendAllowedLibrariesFilter(ctx, q, args)
		q += ` ORDER BY f.size DESC, f.id, ep.season, ep.episode`
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	type hit struct {
		fileID, size, mt   int64
		rel, kind, edition string
		season             int
		episodes           []int
		probe              string
		strm               bool
	}
	var hits []hit
	for rows.Next() {
		var fileID, size, mt int64
		var rel, kind, edition string
		var fSeason, fileKind, epSeason, epNum int
		var probe *string
		if err := rows.Scan(&fileID, &rel, &size, &mt, &kind, &fSeason, &edition, &probe, &fileKind, &epSeason, &epNum); err != nil {
			return nil, err
		}
		if len(hits) == 0 || hits[len(hits)-1].fileID != fileID {
			hits = append(hits, hit{
				fileID: fileID, size: size, mt: mt,
				rel: rel, kind: kind, edition: edition, season: fSeason,
				strm: Kind(fileKind) == KindStrm,
			})
			if probe != nil {
				hits[len(hits)-1].probe = *probe
			}
		}
		if kind == "episode" && epSeason == fSeason && epNum > 0 {
			hits[len(hits)-1].episodes = append(hits[len(hits)-1].episodes, epNum)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	_ = rows.Close()
	var out []core.Release
	for _, h := range hits {
		name := path.Base(h.rel)
		info := releaseparse.Parse(name)
		if h.edition != "" {
			info.Edition = h.edition
		}
		size := h.size
		if h.strm {
			// A .strm is a link: its byte size says nothing about the
			// media, and a tiny size would read as a sample.
			size = 0
		}
		if p, ok := ParseProbe(h.probe); ok {
			p.ApplyTo(&info)
			if size <= 0 && p.Info.Size > 0 {
				size = p.Info.Size // disc folder: probed feature size
			}
		}
		if parts, perr := s.PartsOf(ctx, h.fileID); perr == nil && len(parts) > 1 {
			if total, terr := s.partsTotalSize(ctx, h.fileID, parts); terr == nil && total > size {
				size = total
			}
		}
		category := 2000
		if h.kind == "episode" {
			category = 5000
			info.Seasons = []int{h.season}
			info.Episodes = append([]int(nil), h.episodes...)
			if len(info.Episodes) == 0 && episode > 0 {
				info.Episodes = []int{episode}
			}
			info.FullSeason, info.AirDate = false, ""
		}
		guid := GUIDFor(h.fileID)
		out = append(out, core.Release{
			ID:   ReleaseIDFor(guid),
			GUID: guid, Name: name, Indexer: "Local files", Protocol: "direct",
			Size: size, Info: info, Category: category,
			TitleIDs: core.IDs{TMDB: id.TMDB, IMDB: id.IMDB, TVDB: id.TVDB}, TitleIDsEchoed: true,
			PubDate: nanoOrZero(h.mt), Grabs: 1_000_000,
		})
	}
	return out, nil
}

// partsTotalSize sums the stored sizes of a file's stacked parts in
// its own root (one indexed read per part; parts are few).
func (s *Service) partsTotalSize(ctx context.Context, fileID int64, parts []string) (int64, error) {
	f, err := s.GetFile(ctx, fileID)
	if err != nil {
		return 0, err
	}
	var total int64
	for _, rel := range parts {
		var size int64
		err := s.db.QueryRowContext(ctx, `SELECT size FROM local_files WHERE root_id=? AND relpath=? AND missing_since=0`,
			f.RootID, rel).Scan(&size)
		if err != nil {
			return total, err
		}
		total += size
	}
	return total, nil
}

// HasLocalFile is the presence check: one indexed query, no filesystem I/O.
func (s *Service) HasLocalFile(ctx context.Context, id TitleIdentity, season, episode int) bool {
	cte, args, ok := identityMatchCTE(id)
	if !ok {
		return false
	}
	q := cte + `SELECT 1
		FROM matches m
		JOIN local_files f ON f.id=m.id
		JOIN local_roots r ON r.id=f.root_id
		WHERE r.online<>0 AND f.match_state='matched' AND f.missing_since=0 AND f.unreadable=0 AND (f.size>0 OR f.kind=?)
		AND f.kind IN (?, ?, ?)`
	args = append(args, int(KindDisc), int(KindVideo), int(KindDisc), int(KindStrm))
	if season < 0 {
		q += ` AND f.match_kind='movie'`
	} else {
		q += ` AND f.match_kind='episode' AND EXISTS (SELECT 1 FROM local_file_episodes e
			WHERE e.file_id=f.id AND e.season=? AND e.episode=?)`
		args = append(args, season, episode)
	}
	q, args = appendAllowedLibrariesFilter(ctx, q, args)
	q += ` LIMIT 1`
	var one int
	err := s.db.QueryRowContext(ctx, q, args...).Scan(&one)
	return err == nil && one == 1
}

func identityForSearch(req core.SearchRequest) (TitleIdentity, int, int, bool) {
	switch req.Type {
	case core.TypeMovie:
		return IdentityFromIDs(req.IDs, "movie"), -1, 0, true
	case core.TypeEpisode:
		return IdentityFromIDs(req.IDs, "episode"), req.Season, req.Episode, true
	}
	return TitleIdentity{}, 0, 0, false
}

// ReleasesForSearch adapts LocalReleases to a resolver SearchRequest, the
// shape the Arr local-file lookup takes today (App.arrLocalReleases).
// Errors are swallowed to "no local files" so playback falls back.
func (s *Service) ReleasesForSearch(ctx context.Context, req core.SearchRequest) []core.Release {
	if s == nil || req.ReleaseAliasesOnly || ctx.Err() != nil {
		return nil
	}
	id, season, episode, ok := identityForSearch(req)
	if !ok {
		return nil
	}
	rels, err := s.LocalReleases(ctx, id, season, episode)
	if err != nil {
		s.log.DebugContext(ctx, "local releases lookup failed", "err", err)
		return nil
	}
	// Arr local releases carry the catalogue title/year; do the same so the
	// resolver's title checks see the title it asked for.
	for i := range rels {
		rels[i].Info.Title, rels[i].Info.Year = req.Title, req.Year
		rels[i].TitleIDs = req.IDs
	}
	return rels
}

// HasLocalFileForSearch is the SearchRequest presence adapter.
func (s *Service) HasLocalFileForSearch(ctx context.Context, req core.SearchRequest) bool {
	if s == nil || req.ReleaseAliasesOnly || ctx.Err() != nil {
		return false
	}
	id, season, episode, ok := identityForSearch(req)
	return ok && s.HasLocalFile(ctx, id, season, episode)
}

// AbsolutePath resolves a file id to the path Ether sees: the root path as
// entered, joined with the stored relative path. It enforces viewer library
// permissions, online root status, and lexical containment within the root.
func (s *Service) AbsolutePath(ctx context.Context, fileID int64) (string, Root, File, error) {
	f, err := s.GetFile(ctx, fileID)
	if err != nil {
		return "", Root{}, File{}, err
	}
	root, err := s.GetRoot(ctx, f.RootID)
	if err != nil {
		return "", Root{}, File{}, err
	}
	if allowed, restricted := core.CatalogViewerAllowedLibraries(ctx); restricted && !slices.Contains(allowed, root.LibraryID) {
		return "", Root{}, File{}, ErrNotFound
	}
	if !root.Online || !f.MissingSince.IsZero() {
		return "", root, f, ErrRootOffline
	}
	onDisk := f.DiskRelPath
	if onDisk == "" {
		onDisk = f.RelPath
	}
	onDisk, err = validateDiskRelPath(onDisk)
	if err != nil {
		return "", root, f, err
	}
	full := filepath.Join(root.Path, filepath.FromSlash(onDisk))
	return full, root, f, nil
}

// OpenFile opens a matched or personal local video/disc file by id for
// playback. Opening goes through os.OpenRoot so symlinks escaping the root
// cannot be followed. .strm files are refused here: use OpenSTRM at prepare
// time so links are never opened as raw media.
func (s *Service) OpenFile(ctx context.Context, fileID int64) (*os.File, error) {
	return s.openRootRegularFile(ctx, fileID, func(k Kind) bool {
		return k == KindVideo || k == KindDisc
	})
}

// OpenSTRM opens a matched or personal .strm link file by id for prepare-time
// URL resolution, enforcing viewer permissions, online root status, and
// symlink containment via os.OpenRoot.
func (s *Service) OpenSTRM(ctx context.Context, fileID int64) (*os.File, error) {
	return s.openRootRegularFile(ctx, fileID, func(k Kind) bool {
		return k == KindStrm
	})
}

func (s *Service) openRootRegularFile(ctx context.Context, fileID int64, allowKind func(Kind) bool) (*os.File, error) {
	_, root, f, err := s.AbsolutePath(ctx, fileID)
	if err != nil {
		return nil, err
	}
	if f.Unreadable || !allowKind(f.Kind) ||
		(f.MatchState != StateMatched && f.MatchState != StatePersonal) {
		return nil, core.ErrNotAvailable
	}
	onDisk := f.DiskRelPath
	if onDisk == "" {
		onDisk = f.RelPath
	}
	onDisk, err = validateDiskRelPath(onDisk)
	if err != nil {
		return nil, core.ErrNotAvailable
	}
	rootFS, err := os.OpenRoot(root.Path)
	if err != nil {
		return nil, core.ErrNotAvailable
	}
	defer func() { _ = rootFS.Close() }()
	osRel := filepath.FromSlash(onDisk)
	of, err := rootFS.Open(osRel)
	if err != nil {
		of, err = s.openAllowedSymlink(ctx, root.Path, osRel)
		if err != nil {
			return nil, core.ErrNotAvailable
		}
	}
	fi, err := of.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Size() <= 0 {
		_ = of.Close()
		return nil, core.ErrNotAvailable
	}
	return of, nil
}

// openAllowedSymlink opens a file whose path in rootPath resolves through a
// symlink into another registered root or configured AllowedSymlinkRoots,
// enforcing os.OpenRoot containment on the resolved target base.
func (s *Service) openAllowedSymlink(ctx context.Context, rootPath, osRel string) (*os.File, error) {
	if !filepath.IsLocal(osRel) {
		return nil, core.ErrNotAvailable
	}
	candidate := filepath.Join(rootPath, osRel)
	target, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return nil, err
	}
	target = filepath.Clean(target)
	var bases []string
	if roots, rerr := s.ListRoots(ctx, 0); rerr == nil {
		for _, r := range roots {
			if r.Path != "" {
				bases = append(bases, r.Path)
			}
		}
	}
	bases = append(bases, s.allowedSymlinkRoots...)
	for _, base := range bases {
		baseAbs, berr := filepath.EvalSymlinks(base)
		if berr != nil {
			baseAbs = base
		}
		baseAbs = filepath.Clean(baseAbs)
		rel, rerr := filepath.Rel(baseAbs, target)
		if rerr != nil || rel == "." || !filepath.IsLocal(rel) {
			continue
		}
		targetFS, oerr := os.OpenRoot(baseAbs)
		if oerr != nil {
			continue
		}
		f, ferr := targetFS.Open(rel)
		_ = targetFS.Close()
		if ferr == nil {
			return f, nil
		}
	}
	return nil, core.ErrNotAvailable
}

// OpenGUID opens the video/disc file named by a "local-file:<id>" GUID.
func (s *Service) OpenGUID(ctx context.Context, guid string) (*os.File, error) {
	id, ok := ParseGUID(guid)
	if !ok {
		return nil, core.ErrNotAvailable
	}
	return s.OpenFile(ctx, id)
}

// OpenSTRMGUID opens the .strm link file named by a "local-file:<id>" GUID.
func (s *Service) OpenSTRMGUID(ctx context.Context, guid string) (*os.File, error) {
	id, ok := ParseGUID(guid)
	if !ok {
		return nil, core.ErrNotAvailable
	}
	return s.OpenSTRM(ctx, id)
}

// SetProbe stores wave 2's probe JSON for a file.
func (s *Service) SetProbe(ctx context.Context, fileID int64, probe json.RawMessage) error {
	_, err := s.db.ExecContext(ctx, `UPDATE local_files SET probe=?, updated_at=? WHERE id=?`,
		string(probe), s.now().Unix(), fileID)
	return err
}

// --- Needs a look ---

// NeedsLook returns the queue, newest first, capped by limit (owner API).
func (s *Service) NeedsLook(ctx context.Context, libraryID core.LibraryID, limit int) ([]NeedsLookItem, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	q := `SELECT f.id, f.root_id, f.relpath, f.size, f.match_kind, f.match_source, f.confidence
		FROM local_files f JOIN local_roots r ON r.id=f.root_id
		WHERE f.match_state='needs_look'`
	var args []any
	if libraryID != 0 {
		q += ` AND r.library_id=?`
		args = append(args, int64(libraryID))
	}
	q += ` ORDER BY f.updated_at DESC, f.id LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []NeedsLookItem
	for rows.Next() {
		var it NeedsLookItem
		if err := rows.Scan(&it.FileID, &it.RootID, &it.RelPath, &it.Size, &it.MatchKind, &it.Source, &it.Confidence); err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		cands, err := s.candidatesOf(ctx, out[i].FileID)
		if err != nil {
			return nil, err
		}
		out[i].Candidates = cands
	}
	return out, nil
}

func (s *Service) candidatesOf(ctx context.Context, fileID int64) ([]Candidate, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT tmdb, imdb, tvdb, anidb, title, year, kind, score
		FROM local_candidates WHERE file_id=? ORDER BY rank`, fileID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []Candidate{}
	for rows.Next() {
		var c Candidate
		if err := rows.Scan(&c.TMDB, &c.IMDB, &c.TVDB, &c.AniDB, &c.Title, &c.Year, &c.Kind, &c.Score); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ManualMatch is an owner's own answer for a file: a candidate, bare IDs, or
// "personal"/"ignored". It sticks to the file row across moves.
type ManualMatch struct {
	Candidate *Candidate // pick one of the stored candidates' identities
	Kind      string     // "movie", "episode", "extra", "personal", "ignored"
	Season    int
	Episodes  []int
	Edition   string
}

// ResolveNeedsLook applies an owner's answer to one file.
func (s *Service) ResolveNeedsLook(ctx context.Context, fileID int64, m ManualMatch) error {
	f, err := s.GetFile(ctx, fileID)
	if err != nil {
		return err
	}
	root, err := s.GetRoot(ctx, f.RootID)
	if err != nil {
		return err
	}
	now := s.now().Unix()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var newKey core.RatingKey
	switch m.Kind {
	case "ignored":
		if _, err := tx.ExecContext(ctx, `UPDATE local_files SET match_state='ignored', match_source='manual',
			confidence=0, match_kind='', title_key=0, tmdb=0, imdb='', tvdb=0, anidb=0, season=-1,
			edition='', version_group='', extra_type='', extra_of='', manual=1, updated_at=? WHERE id=?`,
			now, fileID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM local_file_episodes WHERE file_id=?`, fileID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM local_personal WHERE file_id=?`, fileID); err != nil {
			return err
		}
	case "personal":
		chain, _ := json.Marshal(personalChain(f.RelPath))
		if _, err := tx.ExecContext(ctx, `UPDATE local_files SET match_state='personal', match_source='manual',
			confidence=0, match_kind='personal', title_key=0, tmdb=0, imdb='', tvdb=0, anidb=0, season=-1,
			edition='', version_group='', extra_type='', extra_of='', manual=1, updated_at=? WHERE id=?`,
			now, fileID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM local_file_episodes WHERE file_id=?`, fileID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO local_personal(file_id, folder_chain, title) VALUES(?,?,?)
			ON CONFLICT(file_id) DO UPDATE SET folder_chain=excluded.folder_chain, title=excluded.title`,
			fileID, string(chain), personalTitle(f.RelPath)); err != nil {
			return err
		}
	case "movie", "episode", "extra":
		if m.Candidate == nil || (m.Candidate.TMDB == 0 && m.Candidate.IMDB == "" && m.Candidate.TVDB == 0 && m.Candidate.AniDB == 0) {
			return fmt.Errorf("%w: a manual match needs a title id", ErrInvalid)
		}
		c := *m.Candidate
		newKey = titleKeyFor(c, m.Kind)
		season := -1
		if m.Kind != "movie" {
			season = m.Season
		}
		if _, err := tx.ExecContext(ctx, `UPDATE local_files SET match_state='matched', match_source='manual',
			confidence=1, match_kind=?, title_key=?, tmdb=?, imdb=?, tvdb=?, anidb=?, season=?, edition=?, manual=1, updated_at=? WHERE id=?`,
			m.Kind, int64(newKey), c.TMDB, c.IMDB, c.TVDB, c.AniDB, season, m.Edition, now, fileID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM local_personal WHERE file_id=?`, fileID); err != nil {
			return err
		}
		epProp := Proposal{Season: m.Season}
		if m.Kind != "movie" {
			epProp.Episodes = m.Episodes
		}
		if err := s.replaceEpisodesTx(ctx, tx, fileID, epProp); err != nil {
			return err
		}
		if err := s.addMembershipTx(ctx, tx, root.LibraryID, newKey); err != nil {
			return err
		}
	default:
		return fmt.Errorf("%w: unknown match kind %q", ErrInvalid, m.Kind)
	}
	if f.TitleKey != 0 && f.TitleKey != newKey {
		if err := s.dropMembershipIfLastTx(ctx, tx, root.LibraryID, f.TitleKey, fileID); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return s.refreshCounts(ctx, f.RootID)
}

// Unmatch clears a file's match back to unmatched (owner undo), including a
// manual match.
func (s *Service) Unmatch(ctx context.Context, fileID int64) error {
	f, err := s.GetFile(ctx, fileID)
	if err != nil {
		return err
	}
	root, err := s.GetRoot(ctx, f.RootID)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.clearMatchTx(ctx, tx, f, root.LibraryID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return s.refreshCounts(ctx, f.RootID)
}

// --- Personal items ---

// ListPersonal lists personal items for a library, folder by folder then
// by title. Wave 1's minimal list API: folder chain is returned whole so
// wave 2 can render the tree. The order lives on local_personal alone
// (local_personal_browse), so a page is an index walk of one page's rows
// at any library size; ordering by the file's relpath instead would sort
// every personal row to render page one.
func (s *Service) ListPersonal(ctx context.Context, libraryID core.LibraryID, limit, offset int) ([]PersonalItem, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	if offset < 0 {
		offset = 0
	}
	q := `SELECT f.id, f.root_id, r.library_id, f.relpath, p.folder_chain, p.title, f.size, f.mtime
		FROM local_personal p JOIN local_files f ON f.id=p.file_id JOIN local_roots r ON r.id=f.root_id
		WHERE f.match_state='personal'`
	var args []any
	if libraryID != 0 {
		q += ` AND r.library_id=?`
		args = append(args, int64(libraryID))
	}
	q, args = appendAllowedLibrariesFilter(ctx, q, args)
	q += ` ORDER BY p.folder_chain, p.title, p.file_id LIMIT ? OFFSET ?`
	args = append(args, limit, offset)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []PersonalItem
	for rows.Next() {
		var it PersonalItem
		var chain string
		var libID, mt int64
		if err := rows.Scan(&it.FileID, &it.RootID, &libID, &it.RelPath, &chain, &it.Title, &it.Size, &mt); err != nil {
			return nil, err
		}
		it.LibraryID = core.LibraryID(libID)
		_ = json.Unmarshal([]byte(chain), &it.FolderChain)
		it.ModTime = nanoOrZero(mt)
		out = append(out, it)
	}
	return out, rows.Err()
}
