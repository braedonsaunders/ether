package localmedia

import (
	"context"
	"slices"
	"strconv"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

// viewerMayOpen is the library rule of opening a file.
func (s *Service) viewerMayOpen(ctx context.Context, state, matchKind string, library core.LibraryID) bool {
	if state != StateMatched || matchKind != "movie" && matchKind != "episode" {
		matchKind = ""
	}
	allowed, restricted := s.effectiveAllowedLibraries(ctx, matchKind)
	return !restricted || slices.Contains(allowed, library)
}

// ClosedToViewer names, of the "local-file:" GUIDs, those whose file user may
// not open. It asks the database once for all it has not judged in this
// request, and a file it cannot judge is closed.
func (s *Service) ClosedToViewer(ctx context.Context, user *core.User, guids []string) map[string]bool {
	ctx = core.WithCatalogViewer(ctx, user)
	if _, restricted := core.CatalogViewerAllowedLibraries(ctx); !restricted {
		return nil
	}
	memo := func(guid string) string { return "localmedia:closed:" + strconv.FormatInt(user.ID, 10) + ":" + guid }
	closed := map[string]bool{}
	var ask []string
	var ids []int64
	for _, guid := range guids {
		if known, ok := reqmemo.Lookup[bool](ctx, memo(guid)); ok {
			if known {
				closed[guid] = true
			}
			continue
		}
		closed[guid] = true
		if id, ok := ParseGUID(guid); ok {
			ask = append(ask, guid)
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return closed
	}
	open, err := s.viewerOpenFiles(ctx, ids)
	if err != nil {
		s.log.Warn("read library access of local files failed", "err", err)
		return closed
	}
	for i, guid := range ask {
		if open[ids[i]] {
			delete(closed, guid)
		}
		refused := closed[guid]
		_, _ = reqmemo.Do(ctx, memo(guid), func() (bool, error) { return refused, nil })
	}
	return closed
}

func (s *Service) viewerOpenFiles(ctx context.Context, ids []int64) (map[int64]bool, error) {
	source, arg := store.IntegerKeyRows(store.DialectOf(s.db), ids)
	rows, err := s.db.QueryContext(ctx, `SELECT f.id, f.match_state, f.match_kind, r.library_id
		FROM local_files f JOIN local_roots r ON r.id=f.root_id WHERE f.id IN (`+source+`)`, arg)
	if err != nil {
		return nil, err
	}
	type file struct {
		id      int64
		state   string
		kind    string
		library core.LibraryID
	}
	var files []file
	for rows.Next() {
		var f file
		if err := rows.Scan(&f.id, &f.state, &f.kind, &f.library); err != nil {
			_ = rows.Close()
			return nil, err
		}
		files = append(files, f)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Judged after the rows are read: widening a viewer's libraries asks the database too.
	open := make(map[int64]bool, len(files))
	for _, f := range files {
		open[f.id] = s.viewerMayOpen(ctx, f.state, f.kind, f.library)
	}
	return open, nil
}
