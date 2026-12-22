package backup

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
)

const upgradeDBName = "ether.db" + store.PreMigrateSuffix

// Some owners kept a SQLite file alongside the live database before an
// update. Only this dated filename family and an Ether migration ledger
// identify those files; the current backup archives are listed separately.
var legacyUpgradeDBName = regexp.MustCompile(`^ether-backup-\d{4}-\d{2}-\d{2}-pre-[A-Za-z0-9][A-Za-z0-9.-]*\.db$`)

var errUpgradeCopyInUse = errors.New("database copy is protected by active work")

type upgradeCopy struct {
	ID         string    `json:"id"`
	Kind       string    `json:"kind"`
	Name       string    `json:"name"`
	SizeBytes  int64     `json:"sizeBytes"`
	CreatedAt  time.Time `json:"createdAt"`
	Protected  bool      `json:"protected"`
	file       fs.FileInfo
	companions []string
}

func (s *Service) upgradeCopies(ctx context.Context) ([]upgradeCopy, error) {
	dir := filepath.Dir(s.configPath)
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return nil, err
	}
	copies := []upgradeCopy{}
	names := []string{upgradeDBName}
	for _, entry := range entries {
		if entry.Type().IsRegular() && legacyUpgradeDBName.MatchString(entry.Name()) {
			names = append(names, entry.Name())
		}
	}
	for _, name := range names {
		copy, err := s.inspectUpgradeCopy(ctx, root, dir, name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		copies = append(copies, copy)
	}
	sort.SliceStable(copies, func(i, j int) bool { return copies[i].CreatedAt.After(copies[j].CreatedAt) })
	return copies, nil
}

func (s *Service) inspectUpgradeCopy(ctx context.Context, root *os.Root, dir, name string) (upgradeCopy, error) {
	c := upgradeCopy{ID: name, Name: name, Kind: "legacy"}
	if name != upgradeDBName && !legacyUpgradeDBName.MatchString(name) {
		return c, fs.ErrNotExist
	}
	info, err := root.Lstat(name)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return c, err
	}
	if info != nil && !info.Mode().IsRegular() {
		return c, fs.ErrNotExist
	}
	if info != nil {
		c.file, c.SizeBytes, c.CreatedAt = info, info.Size(), info.ModTime().UTC()
	}
	if name != upgradeDBName {
		if info == nil || !isLegacyEtherCopy(ctx, filepath.Join(dir, name)) {
			return c, fs.ErrNotExist
		}
		for _, suffix := range []string{"-wal", "-shm", "-journal"} {
			if _, err := root.Lstat(name + suffix); !errors.Is(err, fs.ErrNotExist) {
				c.Protected = true
			}
		}
		return c, nil
	}

	c.Kind = "pre_migrate"
	path := filepath.Join(dir, "ether.db")
	c.Protected = store.PreMigrateSnapshotProtected(path) || store.OnlineUpgrade(ctx, s.db).Pending()
	if !c.Protected && s.db != nil && store.DialectOf(s.db) == store.SQLite {
		ahead, err := store.SchemaAhead(ctx, s.db)
		c.Protected = err != nil || len(ahead) != 0
	}
	files := name + store.PreMigrateFilesSuffix
	st, err := root.Lstat(files)
	if errors.Is(err, fs.ErrNotExist) && info != nil {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	if !st.IsDir() {
		c.Protected = true
		if info == nil {
			return c, fs.ErrNotExist
		}
		return c, nil
	}
	if info == nil {
		c.CreatedAt = st.ModTime().UTC()
	}
	entries, err := fs.ReadDir(root.FS(), files)
	if err != nil {
		return c, err
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() || (entry.Name() != "config.json" && entry.Name() != config.CredentialKeyFile) {
			c.Protected = true
			continue
		}
		st, err := entry.Info()
		if err != nil {
			return c, err
		}
		c.SizeBytes += st.Size()
		c.companions = append(c.companions, filepath.Join(files, entry.Name()))
	}
	c.companions = append(c.companions, files)
	return c, nil
}

func isLegacyEtherCopy(ctx context.Context, path string) bool {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	db, err := openBackupSQLite(path, true)
	if err != nil {
		return false
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `PRAGMA trusted_schema=OFF`); err != nil {
		return false
	}
	var table bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pragma_table_list
		WHERE schema='main' AND name='schema_migrations' AND type='table')`).Scan(&table); err != nil || !table {
		return false
	}
	var components int
	err = db.QueryRowContext(ctx, `SELECT COUNT(DISTINCT component) FROM main.schema_migrations
		WHERE version=1 AND component IN ('auth','catalog','state')`).Scan(&components)
	return err == nil && components == 3
}

func (s *Service) deleteUpgradeCopy(ctx context.Context, id string) error {
	if !s.restoring.TryLock() {
		return errUpgradeCopyInUse
	}
	defer s.restoring.Unlock()
	dir := filepath.Dir(s.configPath)
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	c, err := s.inspectUpgradeCopy(ctx, root, dir, id)
	if err != nil {
		return err
	}
	if c.Protected {
		return errUpgradeCopyInUse
	}
	if c.file != nil {
		if st, err := root.Lstat(id); err != nil || !os.SameFile(c.file, st) {
			return errUpgradeCopyInUse
		}
		if err := root.Remove(id); err != nil {
			return err
		}
	}
	for _, name := range c.companions {
		if err := root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}
