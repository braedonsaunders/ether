package localmedia

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/text/unicode/norm"

	"github.com/braedonsaunders/ether/internal/core"
)

// BatchSize bounds one write transaction in ApplyChanges/ApplyProposals, so
// playback and watch-state writes never wait behind a scan (spec item 8).
const BatchSize = 500

// Options configures the Service.
type Options struct {
	Logger *slog.Logger
	Now    func() time.Time
	// Yield runs between write batches. Nil sleeps briefly.
	Yield func(ctx context.Context) error
	// BatchSize overrides the default 500 (tests).
	BatchSize int
	// ExpandAllowedLibraries optionally expands a restricted viewer's allowed
	// library IDs for matched catalogue files ("movie" or "episode") stored
	// inside unpresented backing local-folders libraries. Personal items always
	// pass an empty matchKind and never expand.
	ExpandAllowedLibraries func(ctx context.Context, allowed []core.LibraryID, matchKind string) []core.LibraryID
	// OnMembershipChanged fires after local-file catalogue membership or
	// episode rows commit, so catalog browse/count caches invalidate.
	OnMembershipChanged func(core.LibraryID)
}

// Service is the local-files store. db must already be migrated.
type Service struct {
	db                     *sql.DB
	log                    *slog.Logger
	now                    func() time.Time
	yield                  func(ctx context.Context) error
	batch                  int
	expandAllowedLibraries func(ctx context.Context, allowed []core.LibraryID, matchKind string) []core.LibraryID
	onMembershipChanged    func(core.LibraryID)

	// countMu guards appliedSinceCount, the per-root count of bulk
	// rows applied since the root's health counts were last recounted
	// (see refreshCountsMaybe). A missing key means "unknown", which
	// recounts at the next apply.
	countMu           sync.Mutex
	appliedSinceCount map[int64]int64
}

func New(db *sql.DB, o Options) (*Service, error) {
	if db == nil {
		return nil, errors.New("localmedia: db required")
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Yield == nil {
		o.Yield = func(ctx context.Context) error {
			t := time.NewTimer(2 * time.Millisecond)
			defer t.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-t.C:
				return nil
			}
		}
	}
	b := o.BatchSize
	if b <= 0 {
		b = BatchSize
	}
	return &Service{
		db:                     db,
		log:                    o.Logger.With("component", "localmedia"),
		now:                    o.Now,
		yield:                  o.Yield,
		batch:                  b,
		expandAllowedLibraries: o.ExpandAllowedLibraries,
		onMembershipChanged:    o.OnMembershipChanged,
		appliedSinceCount:      map[int64]int64{},
	}, nil
}

func (s *Service) notifyMembershipChanged(id core.LibraryID) {
	if s != nil && s.onMembershipChanged != nil {
		s.onMembershipChanged(id)
	}
}

// NormalizeRelPath NFC-normalises a slash-separated relative path and
// rejects anything that escapes the root.
func NormalizeRelPath(p string) (string, error) {
	if strings.ContainsRune(p, 0) {
		return "", fmt.Errorf("%w: bad relative path %q", ErrInvalid, p)
	}
	p = norm.NFC.String(strings.ReplaceAll(strings.TrimSpace(p), "\\", "/"))
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return "", fmt.Errorf("%w: bad relative path %q", ErrInvalid, p)
		}
	}
	p = strings.TrimPrefix(p, "/")
	clean := path.Clean(p)
	if clean == "." || clean == "" || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("%w: bad relative path %q", ErrInvalid, p)
	}
	return clean, nil
}

// validateDiskRelPath checks an un-normalised on-disk relative path (preserving
// NFD bytes on macOS) and rejects absolute, traversal, or malformed paths.
func validateDiskRelPath(raw string) (string, error) {
	if raw == "" || strings.ContainsRune(raw, 0) || strings.ContainsRune(raw, '\\') || strings.HasPrefix(raw, "/") {
		return "", fmt.Errorf("%w: bad disk relative path %q", ErrInvalid, raw)
	}
	for _, seg := range strings.Split(raw, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("%w: bad disk relative path %q", ErrInvalid, raw)
		}
	}
	if !filepath.IsLocal(filepath.FromSlash(raw)) {
		return "", fmt.Errorf("%w: bad disk relative path %q", ErrInvalid, raw)
	}
	return raw, nil
}

// validateFolderPath checks an owner-entered folder path. It requires an
// absolute path with no NUL bytes, no Windows device-namespace prefix, and no
// ".." traversal segments.
func validateFolderPath(raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "", fmt.Errorf("%w: a folder path is required", ErrInvalid)
	}
	if strings.ContainsRune(p, 0) || isWindowsDevicePath(p) {
		return "", fmt.Errorf("%w: invalid folder path", ErrInvalid)
	}
	for _, seg := range strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return "", fmt.Errorf("%w: folder path cannot contain '..'", ErrInvalid)
		}
	}
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("%w: folder path must be absolute", ErrInvalid)
	}
	return p, nil
}

func isWindowsDevicePath(p string) bool {
	return strings.HasPrefix(p, `\\.\`) ||
		strings.HasPrefix(p, `\\?\`) ||
		strings.HasPrefix(p, `//./`) ||
		strings.HasPrefix(p, `//?/`) ||
		p == `\\.` || p == `\\?` || p == `//.` || p == `//?`
}

func normalizeDirPrefix(raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" || p == "." || p == "/" || p == `\` {
		return "", nil
	}
	p = strings.ReplaceAll(p, `\`, "/")
	p = strings.Trim(p, "/")
	if p == "" || p == "." {
		return "", nil
	}
	return NormalizeRelPath(p)
}

func dirOf(rel string) string {
	d := path.Dir(rel)
	if d == "." {
		return ""
	}
	return d
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func nextSeq(ctx context.Context, tx *sql.Tx, id int64) (int64, error) {
	if _, err := tx.ExecContext(ctx, `UPDATE local_seq SET next = next + 1 WHERE id = ?`, id); err != nil {
		return 0, err
	}
	var next int64
	if err := tx.QueryRowContext(ctx, `SELECT next FROM local_seq WHERE id = ?`, id).Scan(&next); err != nil {
		return 0, err
	}
	return next - 1, nil
}

const rootCols = `id, library_id, path, device_id, network, online, offline_reason,
	dir_times_unreliable, last_scan_started, last_scan_finished,
	file_count, needs_look_count, unreadable_count, created_at, updated_at`

func scanRoot(row interface{ Scan(...any) error }) (Root, error) {
	var r Root
	var network, online, dirUnrel int
	var started, finished, created, updated int64
	var libID int64
	err := row.Scan(&r.ID, &libID, &r.Path, &r.DeviceID, &network, &online, &r.OfflineReason,
		&dirUnrel, &started, &finished, &r.FileCount, &r.NeedsLookCount, &r.UnreadableCount, &created, &updated)
	if err != nil {
		return Root{}, err
	}
	r.LibraryID = core.LibraryID(libID)
	r.Network, r.Online, r.DirTimesUnreliable = network != 0, online != 0, dirUnrel != 0
	r.LastScanStarted = unixOrZero(started)
	r.LastScanFinished = unixOrZero(finished)
	r.CreatedAt, r.UpdatedAt = time.Unix(created, 0).UTC(), time.Unix(updated, 0).UTC()
	return r, nil
}

func unixOrZero(v int64) time.Time {
	if v <= 0 {
		return time.Time{}
	}
	return time.Unix(v, 0).UTC()
}

// File and directory mtimes are stored at nanosecond precision: the
// scanner compares them for equality against the filesystem, and
// whole seconds would report every file as changed on every scan.
func nanoOrZero(v int64) time.Time {
	if v <= 0 {
		return time.Time{}
	}
	return time.Unix(0, v).UTC()
}

func timeNano(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

// --- Roots ---

// CreateRoot adds a folder to a Local folders library. The path is stored
// as entered.
func (s *Service) CreateRoot(ctx context.Context, libraryID core.LibraryID, rootPath string) (Root, error) {
	if libraryID <= 0 {
		return Root{}, fmt.Errorf("%w: a root needs a library and a folder", ErrInvalid)
	}
	clean, err := validateFolderPath(rootPath)
	if err != nil {
		return Root{}, err
	}
	now := s.now().Unix()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Root{}, err
	}
	defer func() { _ = tx.Rollback() }()
	id, err := nextSeq(ctx, tx, 1)
	if err != nil {
		return Root{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO local_roots(id, library_id, path, created_at, updated_at)
		VALUES(?, ?, ?, ?, ?)`, id, int64(libraryID), clean, now, now); err != nil {
		return Root{}, err
	}
	if err := tx.Commit(); err != nil {
		return Root{}, err
	}
	return s.GetRoot(ctx, id)
}

func (s *Service) GetRoot(ctx context.Context, id int64) (Root, error) {
	r, err := scanRoot(s.db.QueryRowContext(ctx, `SELECT `+rootCols+` FROM local_roots WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Root{}, ErrNotFound
	}
	return r, err
}

// ListRoots lists roots, optionally for one library (0 = all).
func (s *Service) ListRoots(ctx context.Context, libraryID core.LibraryID) ([]Root, error) {
	q := `SELECT ` + rootCols + ` FROM local_roots`
	var args []any
	if libraryID != 0 {
		q += ` WHERE library_id=?`
		args = append(args, int64(libraryID))
	}
	q += ` ORDER BY id`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Root
	for rows.Next() {
		r, err := scanRoot(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// UpdateRootPath changes the folder a root points at. Files keep their
// rows; the next scan reconciles them. Changing the folder clears the old
// device identity and marks any prior scan interrupted so the next scan
// establishes the new mount before confirming removals.
func (s *Service) UpdateRootPath(ctx context.Context, id int64, rootPath string) error {
	clean, err := validateFolderPath(rootPath)
	if err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, `UPDATE local_roots
		SET path=?,
			device_id=CASE WHEN path<>? THEN '' ELSE device_id END,
			dir_times_unreliable=CASE WHEN path<>? THEN 0 ELSE dir_times_unreliable END,
			scan_interrupted=CASE WHEN path<>? THEN 1 ELSE scan_interrupted END,
			updated_at=?
		WHERE id=?`, clean, clean, clean, clean, s.now().Unix(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// RemoveRoot deletes Ether's rows for a root. It never touches files on
// disk. confirm must be true (the owner API passes ?confirm=1).
func (s *Service) RemoveRoot(ctx context.Context, id int64, confirm bool) error {
	if !confirm {
		return ErrConfirmNeeded
	}
	root, err := s.GetRoot(ctx, id)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmts := []string{
		`DELETE FROM local_candidates WHERE file_id IN (SELECT id FROM local_files WHERE root_id=?)`,
		`DELETE FROM local_sidecars WHERE file_id IN (SELECT id FROM local_files WHERE root_id=?)`,
		`DELETE FROM local_file_parts WHERE file_id IN (SELECT id FROM local_files WHERE root_id=?)`,
		`DELETE FROM local_file_episodes WHERE file_id IN (SELECT id FROM local_files WHERE root_id=?)`,
		`DELETE FROM local_personal WHERE file_id IN (SELECT id FROM local_files WHERE root_id=?)`,
		`DELETE FROM local_files WHERE root_id=?`,
		`DELETE FROM local_dirs WHERE root_id=?`,
		`DELETE FROM local_imported_matches WHERE root_id=?`,
		`DELETE FROM local_roots WHERE id=?`,
	}
	for _, q := range stmts {
		if _, err := tx.ExecContext(ctx, q, id); err != nil {
			return err
		}
	}
	if err := s.prunePersonalFoldersTx(ctx, tx, root.LibraryID); err != nil {
		return err
	}
	// Drop catalogue membership this root was the last local source for.
	src := core.CatalogueSourceStorageKey(core.LocalCatalogueSource(root.LibraryID))
	if _, err := tx.ExecContext(ctx, `DELETE FROM libraries_catalogue_members
		WHERE source_id=? AND key NOT IN (
			SELECT f.title_key FROM local_files f JOIN local_roots r ON r.id=f.root_id
			WHERE r.library_id=? AND f.match_state='matched' AND f.title_key<>0)`,
		src, int64(root.LibraryID)); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.notifyMembershipChanged(root.LibraryID)
	return nil
}

// ApplyRootStatus records a scanner status report. Going offline changes
// nothing but the root's online state (preserving device_id, network, and
// dir_times_unreliable) and marks any in-flight scan interrupted so a later
// ConfirmMissing cannot delete files before a fresh online scan completes
// (spec item 5).
func (s *Service) ApplyRootStatus(ctx context.Context, st RootStatus) error {
	id, err := parseRootID(st.RootID)
	if err != nil {
		return fmt.Errorf("%w: bad root id %q", ErrInvalid, st.RootID)
	}
	now := s.now().Unix()
	var res sql.Result
	if !st.Online {
		res, err = s.db.ExecContext(ctx, `UPDATE local_roots
			SET online=0, offline_reason=?, scan_interrupted=1, updated_at=?
			WHERE id=?`,
			st.Reason, now, id)
	} else {
		res, err = s.db.ExecContext(ctx, `UPDATE local_roots
			SET online=1, offline_reason='',
				device_id=CASE WHEN ?<>'' THEN ? ELSE device_id END,
				network=?,
				dir_times_unreliable=CASE WHEN ?<>0 THEN 1 ELSE dir_times_unreliable END,
				updated_at=?
			WHERE id=?`,
			st.Device, st.Device, b2i(st.Network), b2i(st.DirTimesUnreliable), now, id)
	}
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// MarkScanStarted marks the start of an online scan. It is a no-op while the
// root is offline, and clears scan_interrupted only when online.
func (s *Service) MarkScanStarted(ctx context.Context, rootID int64) error {
	now := s.now().Unix()
	_, err := s.db.ExecContext(ctx, `UPDATE local_roots
		SET last_scan_started=?, scan_interrupted=0, updated_at=?
		WHERE id=? AND online<>0`,
		now, now, rootID)
	return err
}

// MarkScanFinished ends a full-root scan: it first confirms removals for
// files struck before this scan that did not reappear (ConfirmMissing),
// then stamps the finish (if still online and uninterrupted) and refreshes
// counts.
func (s *Service) MarkScanFinished(ctx context.Context, rootID int64) error {
	if _, err := s.ConfirmMissing(ctx, rootID, ""); err != nil {
		return err
	}
	now := s.now().Unix()
	if _, err := s.db.ExecContext(ctx, `UPDATE local_roots
		SET last_scan_finished=?, updated_at=?
		WHERE id=? AND online<>0 AND scan_interrupted=0`,
		now, now, rootID); err != nil {
		return err
	}
	return s.refreshCounts(ctx, rootID)
}

// refreshCounts recomputes a root's health counts from indexed reads. It
// runs off the client path only (end of a scan, owner actions). Each
// count walks the root's index entries, so the bulk apply paths must
// not call it per batch: at a million files that made a first scan
// quadratic (2000 recounts over a growing root). They use
// refreshCountsMaybe instead.
func (s *Service) refreshCounts(ctx context.Context, rootID int64) error {
	// Count as a read, then store with a short update: counting
	// inside the UPDATE would hold the database writer for the
	// whole index walk (about 200 ms at a million files), and
	// playback and watch-state writes would wait behind it. Health
	// counts a moment stale are fine; scan finish recounts anyway.
	var files, needsLook, unreadable int64
	if err := s.db.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM local_files WHERE root_id=?),
		(SELECT COUNT(*) FROM local_files WHERE root_id=? AND match_state='needs_look'),
		(SELECT COUNT(*) FROM local_files WHERE root_id=? AND unreadable<>0)`,
		rootID, rootID, rootID).Scan(&files, &needsLook, &unreadable); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE local_roots SET
		file_count=?, needs_look_count=?, unreadable_count=?, updated_at=? WHERE id=?`,
		files, needsLook, unreadable, s.now().Unix(), rootID)
	if err == nil {
		s.countMu.Lock()
		s.appliedSinceCount[rootID] = 0
		s.countMu.Unlock()
	}
	return err
}

// countRefreshEvery bounds how stale a root's health counts may get
// during a bulk apply: at most this many applied rows between
// recounts, so a million-file scan recounts about twenty times in
// all instead of once per 500-row batch.
const countRefreshEvery = 50_000

// refreshCountsMaybe recounts a root's health counts at most once per
// countRefreshEvery bulk-applied rows. The first apply after the
// counts were last known always recounts, so file_count latches
// above zero as soon as any file is stored: ScanStateRootRecord's
// offline check ("empty but held files") reads it.
func (s *Service) refreshCountsMaybe(ctx context.Context, rootID int64, applied int) error {
	s.countMu.Lock()
	pending, known := s.appliedSinceCount[rootID]
	pending += int64(applied)
	s.appliedSinceCount[rootID] = pending
	s.countMu.Unlock()
	if known && pending < countRefreshEvery {
		return nil
	}
	return s.refreshCounts(ctx, rootID)
}

// Health returns one row per root (spec item 10).
func (s *Service) Health(ctx context.Context, libraryID core.LibraryID) ([]RootHealth, error) {
	roots, err := s.ListRoots(ctx, libraryID)
	if err != nil {
		return nil, err
	}
	out := make([]RootHealth, 0, len(roots))
	for _, r := range roots {
		out = append(out, RootHealth{
			RootID: r.ID, LibraryID: r.LibraryID, Path: r.Path, Online: r.Online,
			OfflineReason: r.OfflineReason, LastScanStarted: r.LastScanStarted,
			LastScanFinished: r.LastScanFinished, FileCount: r.FileCount,
			NeedsLookCount: r.NeedsLookCount, UnreadableCount: r.UnreadableCount,
		})
	}
	return out, nil
}

// --- Directory fingerprints ---

func (s *Service) UpsertDirs(ctx context.Context, rootID int64, dirs []DirFingerprint) error {
	return s.inBatches(ctx, len(dirs), func(ctx context.Context, lo, hi int) error {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		for _, d := range dirs[lo:hi] {
			rel, err := normalizeDirPrefix(d.RelPath)
			if err != nil {
				return err
			}
			parent := ""
			if rel != "" {
				parent = dirOf(rel)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO local_dirs(root_id, relpath, parent, mtime, entry_count)
				VALUES(?,?,?,?,?) ON CONFLICT(root_id, relpath) DO UPDATE SET parent=excluded.parent, mtime=excluded.mtime, entry_count=excluded.entry_count`,
				rootID, rel, parent, timeNano(d.ModTime), d.EntryCount); err != nil {
				return err
			}
		}
		return tx.Commit()
	})
}

func (s *Service) ListDirs(ctx context.Context, rootID int64) ([]DirFingerprint, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT relpath, mtime, entry_count FROM local_dirs WHERE root_id=? ORDER BY relpath`, rootID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []DirFingerprint
	for rows.Next() {
		var d DirFingerprint
		var mt int64
		if err := rows.Scan(&d.RelPath, &mt, &d.EntryCount); err != nil {
			return nil, err
		}
		d.ModTime = nanoOrZero(mt)
		out = append(out, d)
	}
	return out, rows.Err()
}

// inBatches runs fn over [0,n) in BatchSize chunks, yielding between them.
func (s *Service) inBatches(ctx context.Context, n int, fn func(ctx context.Context, lo, hi int) error) error {
	for lo := 0; lo < n; lo += s.batch {
		hi := min(lo+s.batch, n)
		if err := fn(ctx, lo, hi); err != nil {
			return err
		}
		if hi < n {
			if err := s.yield(ctx); err != nil {
				return err
			}
		}
	}
	return nil
}
