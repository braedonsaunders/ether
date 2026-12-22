package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/atomicfile"
	"github.com/braedonsaunders/ether/internal/datafs"
)

type sqliteUpgradeSpace struct {
	// Only live database growth can use pages already free inside SQLite.
	main, side, temporary, wal int64
}

// estimateSQLiteUpgradeSpace is based on the measured lean upgrade of
// 464,000 titles: 853 MB of database growth, 871 MB in the side database,
// and 488 MB in SQLite's sorter. The reservations leave headroom over each
// measured peak. Receipts and the current posting shape exclude work an
// earlier release has already finished.
func estimateSQLiteUpgradeSpace(ctx context.Context, db *sql.DB) (space sqliteUpgradeSpace, err error) {
	var ledger, titles, oldPostings bool
	if err := db.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM pragma_table_list WHERE schema='main' AND name='schema_migrations'),
		EXISTS(SELECT 1 FROM pragma_table_list WHERE schema='main' AND name='catalog_titles'),
		EXISTS(SELECT 1 FROM pragma_table_list WHERE schema='main' AND name='catalog_search_postings' AND wr=0)`).Scan(&ledger, &titles, &oldPostings); err != nil || !ledger || !titles {
		return space, err
	}
	lexicon, err := Applied(ctx, db, "catalog_stored_search_lexicon", 1)
	if err != nil {
		return space, err
	}
	cover, err := Applied(ctx, db, "catalog_plex_client_cover", 2)
	if err != nil {
		return space, err
	}
	if !lexicon || !cover {
		var rows int64
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM main.catalog_titles`).Scan(&rows); err != nil {
			return space, err
		}
		if !lexicon {
			space.main = 2_500 * rows
			space.side = 2_500 * rows
			space.temporary = 1_500 * rows
		}
		if !cover {
			space.main += 1_000 * rows
		}
	}
	if oldPostings {
		rows, err := legacyPostingRowBound(ctx, db, (math.MaxInt64-space.main)/100)
		if err != nil {
			return space, err
		}
		space.main += 100 * rows
	}
	if space.main > 0 {
		var pages, size int64
		if err := db.QueryRowContext(ctx, `SELECT freelist_count,page_size FROM pragma_freelist_count(),pragma_page_size()`).Scan(&pages, &size); err != nil {
			return space, err
		}
		space.main = max(0, space.main-pages*size)
	}
	return space, nil
}

// A legacy postings table uses unique rowids. The two endpoints bound its
// row count even with holes, and avoid reading the whole table before listen.
func legacyPostingRowBound(ctx context.Context, db *sql.DB, limit int64) (int64, error) {
	var first, last sql.NullInt64
	err := db.QueryRowContext(ctx, `SELECT
		(SELECT MIN(rowid) FROM main.catalog_search_postings),
		(SELECT MAX(rowid) FROM main.catalog_search_postings)`).Scan(&first, &last)
	if err != nil || !first.Valid {
		return 0, err
	}
	span := uint64(last.Int64) - uint64(first.Int64) + 1
	if span != 0 && span <= uint64(limit) {
		return int64(span), nil
	}
	// A manually assigned extreme rowid can make the range overflow.
	var count int64
	err = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM main.catalog_search_postings`).Scan(&count)
	return count, err
}

// upgradeDiskReserve checks the work itself before taking a safety copy or
// running migrations. The returned bytes also belong in the copy's space
// check so the copy cannot spend room the upgrade still needs.
func upgradeDiskReserve(path, snapshotPath string, space sqliteUpgradeSpace, usage func(string) (int64, int64, error), sameVolume func(string, string) (bool, error), tempDir func(string) (string, error)) (int64, error) {
	dir, snapshotDir := filepath.Dir(path), filepath.Dir(snapshotPath)
	sharesSpace := func(a, b string) bool {
		if a == b {
			return true
		}
		same, err := sameVolume(a, b)
		return same || err != nil
	}
	database := space.main + space.side
	var snapshotReserve int64
	if space.temporary > 0 {
		if tmp, err := tempDir(""); err == nil {
			if sharesSpace(dir, tmp) {
				database += space.temporary
			} else {
				if _, free, err := usage(tmp); err == nil && free < space.temporary {
					return 0, fmt.Errorf("the database update needs %d more bytes on SQLite's temporary volume (%s)", space.temporary-free, tmp)
				}
				if sharesSpace(snapshotDir, tmp) {
					snapshotReserve += space.temporary
				}
			}
		}
	}
	if required := database + space.wal; required > 0 {
		if _, free, err := usage(dir); err == nil && free < required {
			return 0, fmt.Errorf("the database update needs %d more bytes on the database volume (%s)", required-free, dir)
		}
	}
	if sharesSpace(dir, snapshotDir) {
		snapshotReserve += database
	}
	return snapshotReserve, nil
}

func sqliteUpgradeDiskReserve(ctx context.Context, db *sql.DB, path string) (int64, error) {
	space, err := estimateSQLiteUpgradeSpace(ctx, db)
	if err != nil {
		return 0, err
	}
	if space == (sqliteUpgradeSpace{}) {
		return 0, nil
	}
	workPath := path
	if gate := gateOfDB(ctx, db); gate != nil {
		wal := gate.walPath()
		if wal != "" {
			workPath = strings.TrimSuffix(wal, "-wal")
		} else {
			wal = walFileOf(path)
		}
		if written, err := measureWAL(wal); err == nil {
			space.wal = max(0, gate.walBudget.Load()-written)
		}
	}
	return upgradeDiskReserve(workPath, path, space, datafs.Usage, datafs.SameVolumeChecked, compactTempDir)
}

const safetyCopySpaceSuffix = ".space-shortfall"

func loadSafetyCopySpace(gate *writeGate, path string) {
	if gate == nil {
		return
	}
	data, err := os.ReadFile(path + PreMigrateSuffix + safetyCopySpaceSuffix)
	var missing int64
	if err == nil {
		if n, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64); err == nil {
			missing = n
		}
	}
	gate.safetyCopyShortfall.Store(max(0, missing))
}

// recordSafetyCopySpace keeps a confirmed refusal across restart. Only a
// successful copy supersedes it; an unmeasurable volume or a different
// copy error must not appear as a low-space refusal.
func recordSafetyCopySpace(gate *writeGate, path string, copyErr error) {
	if gate == nil {
		return
	}
	marker := path + PreMigrateSuffix + safetyCopySpaceSuffix
	var err error
	if copyErr == nil {
		gate.safetyCopyShortfall.Store(0)
		if err = os.Remove(marker); err == nil {
			err = atomicfile.SyncDir(filepath.Dir(marker))
		} else if errors.Is(err, fs.ErrNotExist) {
			err = nil
		}
	} else {
		var short *safetyCopySpaceError
		if !errors.As(copyErr, &short) {
			return
		}
		gate.safetyCopyShortfall.Store(short.missing)
		err = atomicfile.Write(marker, []byte(strconv.FormatInt(short.missing, 10)), 0o600)
	}
	if err != nil {
		storeLog().Warn("store: could not save the upgrade safety-copy status", "err", err)
	}
}

// SafetyCopyShortfall reports how many bytes were missing when the latest
// attempt skipped a SQLite upgrade safety copy. Zero omits the notice.
func SafetyCopyShortfall(ctx context.Context, db *sql.DB) int64 {
	if gate := gateOfDB(ctx, db); gate != nil {
		return gate.safetyCopyShortfall.Load()
	}
	return 0
}

// ClearSafetyCopyShortfall records that a complete backup is now available.
func ClearSafetyCopyShortfall(ctx context.Context, db *sql.DB) {
	if gate := gateOfDB(ctx, db); gate != nil && gate.safetyCopyShortfall.Load() > 0 {
		recordSafetyCopySpace(gate, gate.path, nil)
	}
}
