package libraries

import (
	"context"
	"database/sql"
	"errors"
	"reflect"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func (s *Service) SetOrderPolicyWriter(write func(context.Context, *sql.Tx, core.Library, core.Library) error) {
	s.orderPolicyWriter = write
}

func (s *Service) orderLibrary(ctx context.Context, tx *sql.Tx, id core.LibraryID, lock bool) (core.Library, error) {
	if s.orderPolicyWriter == nil {
		return core.Library{}, nil
	}
	query := `SELECT ` + libraryCols + ` FROM libraries WHERE id=? AND deleted=0`
	if lock && store.DialectOf(s.db) == store.Postgres {
		query += ` FOR UPDATE`
	}
	lib, err := s.scanLibrary(tx.QueryRowContext(ctx, query, id))
	if errors.Is(err, sql.ErrNoRows) {
		return core.Library{}, nil
	}
	return lib, err
}

func (s *Service) recordOrderLibrary(ctx context.Context, tx *sql.Tx, id core.LibraryID, old core.Library) error {
	if s.orderPolicyWriter == nil {
		return nil
	}
	next, err := s.orderLibrary(ctx, tx, id, false)
	if err != nil {
		return err
	}
	if old.ID == next.ID && old.MetadataSource == next.MetadataSource && old.Sort == next.Sort &&
		old.CollectionID == next.CollectionID && old.VisibilityDefault == next.VisibilityDefault &&
		reflect.DeepEqual(old.Sources, next.Sources) && reflect.DeepEqual(old.Rules, next.Rules) {
		return nil
	}
	return s.orderPolicyWriter(ctx, tx, old, next)
}

func (s *Service) writeOrderLibrary(ctx context.Context, id core.LibraryID, query string, args ...any) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	old, err := s.orderLibrary(ctx, tx, id, true)
	if err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return errors.Join(core.ErrNotFound, err)
	}
	if err := s.recordOrderLibrary(ctx, tx, id, old); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.changed()
	return nil
}

// LegacyEpisodeOrderLibraries is used by the one-time order queue backfill.
func LegacyEpisodeOrderLibraries(ctx context.Context, tx *sql.Tx) ([]core.Library, error) {
	rows, err := tx.QueryContext(ctx, `SELECT `+libraryCols+` FROM libraries
 WHERE deleted=0 AND source<>'plugin' AND media_type IN ('','show') AND metadata_source NOT IN ('','tmdb')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var libs []core.Library
	var service Service
	for rows.Next() {
		lib, err := service.scanLibrary(rows)
		if err != nil {
			return nil, err
		}
		libs = append(libs, lib)
	}
	return libs, rows.Err()
}
