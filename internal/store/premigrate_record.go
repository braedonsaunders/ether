package store

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/braedonsaunders/ether/internal/atomicfile"
	"github.com/braedonsaunders/ether/internal/datafs"
)

// Which update a pre-migrate snapshot is from before stands in a file beside it, in its
// directory of files, and moves into place with it. An update that could keep none leaves
// a note next to the database instead, until the next one keeps one.
const (
	preMigrateUpdateFile = "update.json"
	preMigrateMissing    = PreMigrateSuffix + ".missing"
)

// NoSnapshotSpace is the reason of an update without a snapshot when there was no room.
const NoSnapshotSpace = "space"

var errSnapshotSpace = errors.New("not enough space")

type snapshotUpdate struct {
	Version string `json:"version"`
	Reason  string `json:"reason,omitempty"` // why there is no snapshot
}

// UpgradeSnapshot is the copy of a database from before an update.
type UpgradeSnapshot struct {
	Version string // the update that made it, when that is known
	Taken   time.Time
	Bytes   int64 // 0: there is none
	// Missing is a later update that could not keep a copy, and why (NoSnapshotSpace).
	Missing, Reason string
}

// ReadUpgradeSnapshot says which copy from before an update lies beside the database at
// path.
func ReadUpgradeSnapshot(path string) (out UpgradeSnapshot) {
	dst := path + PreMigrateSuffix
	if st, err := os.Stat(dst); err == nil && st.Size() > 0 {
		out.Bytes, out.Taken = st.Size(), st.ModTime()
		out.Version = readSnapshotUpdate(filepath.Join(dst+PreMigrateFilesSuffix, preMigrateUpdateFile)).Version
	}
	missing := readSnapshotUpdate(path + preMigrateMissing)
	out.Missing, out.Reason = missing.Version, missing.Reason
	return out
}

func readSnapshotUpdate(name string) (u snapshotUpdate) {
	if data, err := os.ReadFile(name); err == nil {
		_ = json.Unmarshal(data, &u)
	}
	return u
}

// withSnapshotUpdate adds the file that names the update.
func withSnapshotUpdate(files []SnapshotFile, version string) []SnapshotFile {
	if version == "" {
		return files
	}
	data, _ := json.Marshal(snapshotUpdate{Version: version})
	return append(files[:len(files):len(files)], SnapshotFile{Name: preMigrateUpdateFile, Data: data})
}

func snapshotVersion(files []SnapshotFile) string {
	for _, f := range files {
		if f.Name == preMigrateUpdateFile {
			var u snapshotUpdate
			_ = json.Unmarshal(f.Data, &u)
			return u.Version
		}
	}
	return ""
}

// snapshotMissing is called when the update to version could not keep a snapshot. An
// older one stays, with marker for what is still to be done with it.
func snapshotMissing(path, version string, cause error, marker []byte) {
	dst := path + PreMigrateSuffix
	if version != "" {
		note := snapshotUpdate{Version: version}
		if noSpaceLeft(cause) {
			note.Reason = NoSnapshotSpace
		}
		data, _ := json.Marshal(note)
		_ = atomicfile.Write(path+preMigrateMissing, data, 0o600)
	}
	if _, err := os.Stat(dst); errors.Is(err, fs.ErrNotExist) {
		_ = os.Remove(dst + preMigrateIncomplete)
		return
	}
	_ = atomicfile.Write(dst+preMigrateIncomplete, marker, 0o600)
}

func noSpaceLeft(err error) bool {
	var full *sqlite.Error
	return errors.Is(err, errSnapshotSpace) || errors.Is(err, syscall.ENOSPC) ||
		errors.As(err, &full) && full.Code()&0xff == sqlite3.SQLITE_FULL
}

// removeOlderSnapshot makes room for the snapshot of this update. Until that is whole there
// is none.
func removeOlderSnapshot(dst string) {
	if st, err := os.Stat(dst); err == nil {
		storeLog().Info("store: removed the older pre-migrate snapshot first, there is not enough space for both; until the new one is complete the database file itself is the state from before this update",
			"path", dst, "taken", st.ModTime(), "bytes", st.Size())
	}
	_ = os.Remove(dst)
	_ = os.RemoveAll(dst + PreMigrateFilesSuffix)
}

// withoutOlder is the usage of a volume once the snapshot at dst is gone. An older one goes
// before the new one is whole only when that makes room for it: until then the file of the
// database is still the one from before the update. On a disk that shares blocks between
// files it can free less than its size, but there the new one hardly needs room.
func withoutOlder(dst string) func(string) (int64, int64, error) {
	return func(dir string) (int64, int64, error) {
		total, free, err := datafs.Usage(dir)
		if st, statErr := os.Stat(dst); statErr == nil && dir == filepath.Dir(dst) {
			free += st.Size()
		}
		return total, free, err
	}
}
