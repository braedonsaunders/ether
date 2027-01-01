package pluginitems

import (
	"context"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// JumpCounts returns the number of items in each first-character bucket of
// the title order ('#', A-Z, '~'), filtered by the same level, viewer policy
// and projected visibility as Browse. It is the plugin item counterpart of
// the catalogue's maintained firstCharacter tally.
func (s *Service) JumpCounts(ctx context.Context, q BrowseQuery) ([]core.FacetValue, error) {
	if s == nil || s.db == nil || q.LibraryID <= 0 {
		return nil, nil
	}
	ctx, done, err := s.beginCatalogueRead(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	var where strings.Builder
	where.WriteString("i.library_id = ?")
	args := []any{int64(q.LibraryID)}
	switch {
	case len(q.Levels) > 0:
		where.WriteString(" AND i.level IN (" + store.Placeholders(len(q.Levels)) + ")")
		for _, level := range q.Levels {
			args = append(args, strings.TrimSpace(level))
		}
	case q.Level != "":
		where.WriteString(" AND i.level = ?")
		args = append(args, strings.TrimSpace(q.Level))
	case !q.AnyLevel:
		// Browse defaults to root items when no level is named.
		where.WriteString(" AND i.parent_ref = ''")
	}
	if q.ProjectedVisibility != "" {
		where.WriteString(" AND (" + q.ProjectedVisibility + ")")
		args = append(args, q.ProjectedVisibilityArgs...)
	}
	if !q.ProjectedReleaseOldest.IsZero() {
		releaseWhere, releaseArgs, err := s.projectedReleasePredicate(ctx, q)
		if err != nil {
			return nil, err
		}
		where.WriteString(" AND (" + releaseWhere + ")")
		args = append(args, releaseArgs...)
	}
	viewerID := q.ViewerID
	if viewerID <= 0 {
		viewerID = core.CatalogViewerID(ctx)
	}
	if err := s.appendVisibilityForViewer(ctx, &where, &args, q.LibraryID, q.Policy, false, viewerID); err != nil {
		return nil, err
	}
	if err := s.appendVisibilityForViewer(ctx, &where, &args, q.LibraryID, q.TabPolicy, false, viewerID); err != nil {
		return nil, err
	}
	sortTitle := "i.sort_title"
	if store.DialectOf(s.db) == store.Postgres {
		sortTitle += ` COLLATE "C"`
	}
	bucket := `CASE WHEN ` + sortTitle + ` < 'a' THEN '#' ` +
		`WHEN ` + sortTitle + ` >= 'a' AND ` + sortTitle + ` < '{' ` +
		`THEN UPPER(SUBSTR(` + sortTitle + `, 1, 1)) ELSE '~' END`
	rows, err := s.catalogueReader(ctx).QueryContext(ctx,
		`SELECT `+bucket+` AS bucket, COUNT(*) FROM plugin_items i WHERE `+where.String()+` GROUP BY 1 ORDER BY 1`,
		args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []core.FacetValue{}
	for rows.Next() {
		var key string
		var count int64
		if err := rows.Scan(&key, &count); err != nil {
			return nil, err
		}
		if count > 0 {
			out = append(out, core.FacetValue{Key: key, Count: int(count)})
		}
	}
	return out, rows.Err()
}
