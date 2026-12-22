package store

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"runtime"

	"github.com/braedonsaunders/ether/internal/datafs"
	"github.com/braedonsaunders/ether/internal/livestat"
)

// UpdateSpaceEstimate describes additional filesystem space at the time
// of a check, before downloading or applying the offered binary. Client
// writes, the package installer and later changes to free space are out
// of the database estimate.
type UpdateSpaceEstimate struct {
	State      string              `json:"state"`
	Volumes    []UpdateSpaceVolume `json:"volumes,omitempty"`
	SafetyCopy UpdateSafetyCopy    `json:"safetyCopy"`
}

type UpdateSpaceVolume struct {
	Kind           string `json:"kind"`
	RequiredBytes  int64  `json:"requiredBytes"`
	AvailableBytes int64  `json:"availableBytes"`
}

type UpdateSafetyCopy struct {
	State          string `json:"state"`
	Bytes          int64  `json:"bytes,omitempty"`
	ShortfallBytes int64  `json:"shortfallBytes,omitempty"`
}

func UnknownUpdateSpace() UpdateSpaceEstimate {
	return UpdateSpaceEstimate{State: "unknown", SafetyCopy: UpdateSafetyCopy{State: "unknown"}}
}

// EstimateSQLiteUpdateSpace compares the target release's receipts with
// this database. Incomplete work for the running release can change both
// the receipt set and allocation, so give no estimate until it settles.
func EstimateSQLiteUpdateSpace(ctx context.Context, db *sql.DB, path string, receipts map[string][]int) UpdateSpaceEstimate {
	unknown := UnknownUpdateSpace()
	if db == nil || DialectOf(db) != SQLite || len(receipts) == 0 || OnlineUpgrade(ctx, db).Pending() {
		return unknown
	}
	current, err := recordedMigrations(ctx, db)
	if err != nil {
		return unknown
	}
	missing := map[migrationVersion]bool{}
	for component, versions := range receipts {
		for _, version := range versions {
			key := migrationVersion{component, version}
			if !current[key] {
				missing[key] = true
			}
		}
	}
	if len(missing) == 0 {
		return UpdateSpaceEstimate{State: "estimated", SafetyCopy: UpdateSafetyCopy{State: "not_needed"}}
	}
	work, err := estimateSQLiteUpdateWork(ctx, db, func(key migrationVersion) bool { return missing[key] })
	if err != nil {
		return unknown
	}
	livePath, err := sqlitePath(ctx, db)
	if err != nil || livePath == "" {
		return unknown
	}
	mainBytes, err := livestat.Size(livePath)
	if err != nil {
		return unknown
	}
	wal := walFileOf(livePath)
	if gate := gateOfDB(ctx, db); gate != nil && gate.walPath() != "" {
		wal = gate.walPath()
	}
	walBytes, err := measureWAL(wal)
	if err != nil {
		return unknown
	}
	// The copy starts from a checkpointed WAL. Its current allocation is
	// already deducted from available space.
	needs := []updateVolumeNeed{
		{dir: filepath.Dir(livePath), kind: "database", bytes: work.database},
		{dir: filepath.Dir(wal), kind: "database", bytes: max(0, journalSizeLimit-walBytes)},
	}
	if work.temporary > 0 {
		tmp, err := sqliteUpdateTempDir(ctx, db)
		if err != nil {
			return unknown
		}
		needs = append(needs, updateVolumeNeed{dir: tmp, kind: "temporary", bytes: work.temporary})
	}
	copyDir := filepath.Dir(path)
	_, priorErr := os.Stat(path + PreMigrateSuffix)
	prior := priorErr == nil
	if priorErr != nil && !errors.Is(priorErr, fs.ErrNotExist) {
		return unknown
	}
	return measureUpdateSpace(needs, updateVolumeNeed{dir: copyDir, kind: "safety_copy", bytes: mainBytes},
		prior && PreMigrateSnapshotProtected(path), prior || !knownNoSnapshotClone(livePath, copyDir),
		datafs.Usage, datafs.SameVolumeChecked)
}

type sqliteUpdateWork struct{ database, temporary int64 }

// The lean fill on 463,844 titles used 853 MB of new main-file pages,
// 871 MB in the side database and 488 MB in SQLite's sorter. Reserve for
// each separately. Freelist pages offset only main-file growth.
func estimateSQLiteUpdateWork(ctx context.Context, db *sql.DB, pending func(migrationVersion) bool) (sqliteUpdateWork, error) {
	var work sqliteUpdateWork
	var titles, oldPostings bool
	err := db.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM pragma_table_list WHERE schema='main' AND name='catalog_titles'),
		EXISTS(SELECT 1 FROM pragma_table_list WHERE schema='main' AND name='catalog_search_postings' AND wr=0)`).Scan(&titles, &oldPostings)
	if err != nil || !titles {
		return work, err
	}
	lexicon := pending(migrationVersion{"catalog_stored_search_lexicon", 1})
	cover := pending(migrationVersion{"catalog_plex_client_cover", 2})
	var growth, side int64
	if lexicon || cover {
		var count int64
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM main.catalog_titles`).Scan(&count); err != nil {
			return work, err
		}
		if lexicon {
			growth, side, work.temporary = 2500*count, 2500*count, 1500*count
		}
		if cover {
			growth += 1000 * count
		}
	}
	if oldPostings && pending(migrationVersion{"catalog_search_rank_order", 1}) {
		// Consecutive rowids give the count in two seeks. Holes give a
		// conservative bound without scanning millions of postings.
		var first, last sql.NullInt64
		if err := db.QueryRowContext(ctx, `SELECT
			(SELECT MIN(rowid) FROM main.catalog_search_postings),
			(SELECT MAX(rowid) FROM main.catalog_search_postings)`).Scan(&first, &last); err != nil {
			return work, err
		}
		if first.Valid {
			span := uint64(last.Int64) - uint64(first.Int64) + 1
			if span == 0 || span > uint64((math.MaxInt64-growth-side)/100) {
				return work, errors.New("legacy search space cannot be estimated from rowids")
			}
			growth += int64(span) * 100
		}
	}
	if growth > 0 {
		var free, pageSize int64
		if err := db.QueryRowContext(ctx, `SELECT freelist_count, page_size FROM pragma_freelist_count(), pragma_page_size()`).Scan(&free, &pageSize); err != nil {
			return work, err
		}
		growth = max(0, growth-free*pageSize)
	}
	work.database = growth + side
	return work, nil
}

func sqliteUpdateTempDir(ctx context.Context, db *sql.DB) (string, error) {
	var configured sql.NullString
	err := db.QueryRowContext(ctx, `PRAGMA temp_store_directory`).Scan(&configured)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	return compactTempDir(configured.String)
}

// fencedUpgradeWorkReserve keeps a full copy from spending space the online
// upgrade will need on the same volume. If identity cannot be measured,
// conservatively assume the files share space. If the work cannot be
// measured, fall back to the usual snapshot and WAL reservation.
func fencedUpgradeWorkReserve(ctx context.Context, db *sql.DB, copyDir, databaseDir string) int64 {
	if db == nil {
		return 0
	}
	recorded, err := recordedMigrations(ctx, db)
	if err != nil {
		return 0
	}
	work, err := estimateSQLiteUpdateWork(ctx, db, func(key migrationVersion) bool { return !recorded[key] })
	if err != nil {
		return 0
	}
	var reserve int64
	if same, err := datafs.SameVolumeChecked(copyDir, databaseDir); same || err != nil {
		reserve = work.database
	}
	if work.temporary > 0 {
		if tmp, err := sqliteUpdateTempDir(ctx, db); err == nil {
			if same, err := datafs.SameVolumeChecked(copyDir, tmp); same || err != nil {
				reserve += work.temporary
			}
		}
	}
	return reserve
}

type updateVolumeNeed struct {
	dir, kind string
	bytes     int64
}

// measureUpdateSpace groups needs only when the volume identity proves
// they share free space. A copy is skipped for low space only when the
// migration fits and neither a clone nor an older copy can change that.
func measureUpdateSpace(needs []updateVolumeNeed, copy updateVolumeNeed, existing, copyUncertain bool,
	usage func(string) (int64, int64, error), sameVolume func(string, string) (bool, error)) UpdateSpaceEstimate {
	unknown := UnknownUpdateSpace()
	result := UpdateSpaceEstimate{State: "estimated", SafetyCopy: UpdateSafetyCopy{State: "planned", Bytes: copy.bytes}}
	var dirs []string
	findVolume := func(dir, kind string) (int, error) {
		for i, other := range dirs {
			if dir == other {
				return i, nil
			}
			same, err := sameVolume(dir, other)
			if err != nil || same {
				return i, err
			}
		}
		_, available, err := usage(dir)
		if err != nil {
			return 0, err
		}
		dirs = append(dirs, dir)
		result.Volumes = append(result.Volumes, UpdateSpaceVolume{Kind: kind, AvailableBytes: available})
		return len(dirs) - 1, nil
	}
	for _, need := range needs {
		idx, err := findVolume(need.dir, need.kind)
		if err != nil {
			return unknown
		}
		result.Volumes[idx].RequiredBytes += need.bytes
	}
	for _, volume := range result.Volumes {
		if volume.AvailableBytes < volume.RequiredBytes {
			result.State, result.SafetyCopy = "insufficient", unknown.SafetyCopy
			return result
		}
	}
	if existing {
		result.SafetyCopy = UpdateSafetyCopy{State: "existing"}
		return result
	}
	idx, err := findVolume(copy.dir, copy.kind)
	if err != nil {
		return unknown
	}
	volume := &result.Volumes[idx]
	required := volume.RequiredBytes + copy.bytes + snapshotFreeReserve
	if volume.AvailableBytes < required {
		if copyUncertain {
			result.SafetyCopy = unknown.SafetyCopy
			return result
		}
		result.SafetyCopy.State = "skipped_low_space"
		result.SafetyCopy.ShortfallBytes = required - volume.AvailableBytes
		return result
	}
	volume.RequiredBytes = required
	return result
}

func knownNoSnapshotClone(path, copyDir string) bool {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		return true // cloneUpgradeSnapshot is unsupported on these platforms.
	}
	same, err := datafs.SameVolumeChecked(filepath.Dir(path), copyDir)
	if err == nil && !same {
		return true
	}
	if runtime.GOOS == "linux" {
		if info, err := datafs.Inspect(copyDir); err == nil {
			switch info.Type {
			case "ext2", "ext3", "ext4", "tmpfs":
				return true
			}
		}
	}
	return false
}
