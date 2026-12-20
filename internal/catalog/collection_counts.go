package catalog

import (
	"context"
	"encoding/json"

	"github.com/braedonsaunders/ether/internal/core"
)

// CollectionMemberCounts counts shared members under the same filter as
// Browse with CollectionMembers set, up to the display count limit.
func (c *Catalog) CollectionMemberCounts(ctx context.Context, f core.Filter, ids []int64) (map[int64]int, error) {
	out := make(map[int64]int, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	where, baseArgs, err := c.collectionMemberPredicate(ctx, f)
	if err != nil {
		return nil, err
	}
	encoded, _ := json.Marshal(ids)
	const collectionCountLimit = 1025
	args := append([]any{string(encoded)}, baseArgs...)
	args = append(args, collectionCountLimit)
	// Keep the member-first scan using each requested spec's index range.
	rows, err := c.db.QueryContext(ctx, `WITH requested(spec_id) AS (`+jsonIntegerRows(c.db)+`)
		SELECT r.spec_id, (SELECT COUNT(*) FROM (
			SELECT cm.key FROM collections_members cm
			CROSS JOIN catalog_titles t
			WHERE t.key=cm.key AND cm.spec_id=r.spec_id AND cm.shared=1 AND `+where+`
			GROUP BY cm.key LIMIT ?
		) matches) FROM requested r`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var count int
		if err := rows.Scan(&id, &count); err != nil {
			return nil, err
		}
		out[id] = count
	}
	return out, rows.Err()
}

// SharedCollectionMemberTypes returns the distinct types of shared members
// with a stored catalogue row, keyed by collection spec ID.
func (c *Catalog) SharedCollectionMemberTypes(ctx context.Context, ids []int64) (map[int64][]core.MediaType, error) {
	out := make(map[int64][]core.MediaType, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	encoded, _ := json.Marshal(ids)
	rows, err := c.db.QueryContext(ctx, `SELECT DISTINCT cm.spec_id, t.type
		FROM collections_members cm CROSS JOIN catalog_titles t
		WHERE t.key=cm.key AND cm.shared=1 AND cm.spec_id IN (`+jsonIntegerRows(c.db)+`)`, string(encoded))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var typ core.MediaType
		if err := rows.Scan(&id, &typ); err != nil {
			return nil, err
		}
		out[id] = append(out[id], typ)
	}
	return out, rows.Err()
}

// collectionMemberPredicate returns the same scope used by CollectionMemberCounts.
// The caller supplies the collections_members and catalog_titles aliases cm and t.
func (c *Catalog) collectionMemberPredicate(ctx context.Context, f core.Filter) (string, []any, error) {
	if err := c.ensureCatalogueSources(ctx, f); err != nil {
		return "", nil, err
	}
	return c.browseWhere(c.viewerPaging(ctx, normalizeConsoleFilter(f)))
}
