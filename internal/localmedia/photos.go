package localmedia

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// photoRoot reports whether a folder belongs to a Photos library.
func (s *Service) photoRoot(ctx context.Context, rootID int64) (bool, error) {
	var mediaType string
	err := s.db.QueryRowContext(ctx, "SELECT l.media_type FROM local_roots r JOIN libraries l ON l.id=r.library_id WHERE r.id=?", rootID).Scan(&mediaType)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return mediaType == string(core.TypePhoto), err
}

// listPhotos lists the pictures in dirs as items under their own folders.
// Pictures have no title to look up, so nothing here is matched.
func (r *Runner) listPhotos(ctx context.Context, root Root, dirs map[string]bool, run *scanRunState) error {
	r.setScanProgress(run, "matching", 0, len(dirs))
	var batch []Proposal
	for i, dir := range slices.Sorted(maps.Keys(dirs)) {
		files, err := r.svc.filesNeedingIdentify(ctx, root.ID, dir)
		if err != nil {
			return err
		}
		for _, f := range files {
			if f.kind == KindImage && f.state == StateUnmatched && !f.manual {
				batch = append(batch, Proposal{RelPath: f.relPath, Kind: StatePersonal, Source: "folder", Confidence: 1,
					scannedID: f.id, scannedMtime: f.mtime, scannedSize: f.size})
			}
		}
		for len(batch) >= identifyBatch || len(batch) > 0 && i == len(dirs)-1 {
			n := min(len(batch), identifyBatch)
			if err := r.svc.ApplyProposals(ctx, root.ID, batch[:n]); err != nil {
				return err
			}
			batch = batch[n:]
		}
		r.setScanProgress(run, "matching", i+1, len(dirs))
	}
	return nil
}

// FolderCovers returns the first item at or below each folder, by path.
func (s *Service) FolderCovers(ctx context.Context, libraryID core.LibraryID, folders []string) (map[string]PersonalItem, error) {
	if s == nil || len(folders) == 0 || !libraryAllowed(ctx, libraryID) {
		return nil, nil
	}
	bind, err := json.Marshal(folders)
	if err != nil {
		return nil, err
	}
	scopes := "SELECT value AS scope FROM json_each(?)"
	if store.DialectOf(s.db) == store.Postgres {
		scopes = "SELECT value AS scope FROM json_array_elements_text(CAST(? AS JSON))"
	}
	rows, err := s.db.QueryContext(ctx, `SELECT w.scope, (SELECT e.entry_id FROM local_personal_entries e
		WHERE e.library_id=? AND e.scope=w.scope AND e.kind=1 ORDER BY e.title, e.entry_id LIMIT 1)
		FROM (`+scopes+`) w`, int64(libraryID), string(bind))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	folder := map[int64][]string{}
	for rows.Next() {
		var scope string
		var id sql.NullInt64
		if err := rows.Scan(&scope, &id); err != nil {
			return nil, err
		}
		if id.Valid {
			folder[id.Int64] = append(folder[id.Int64], scope)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	items, err := s.PersonalRecentByIDs(ctx, libraryID, slices.Collect(maps.Keys(folder)))
	if err != nil {
		return nil, err
	}
	covers := make(map[string]PersonalItem, len(folders))
	for _, item := range items {
		for _, scope := range folder[item.FileID] {
			covers[scope] = item
		}
	}
	return covers, nil
}
