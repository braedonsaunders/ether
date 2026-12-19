package pluginitems

import (
	"context"
	"database/sql"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/store"
)

// SpokenChildScope groups parent references with the same child predicate.
type SpokenChildScope struct {
	Parents []core.ItemRef
	Library core.LibraryID
	Levels  []string
	Policy  *libraryfilter.Filter
	Members bool
	Parts   bool
}

type SpokenChildren struct {
	Items []core.KindItem
	Parts []StoredPart
}

// ReadSpokenChildren reads stored tracks, list membership and parts in one
// statement. Explicit members keep list order.
func (s *Service) ReadSpokenChildren(ctx context.Context, scopes []SpokenChildScope) (map[core.ItemRef]SpokenChildren, error) {
	out := make(map[core.ItemRef]SpokenChildren)
	var queries []string
	var args []any
	postgres := store.DialectOf(s.db) == store.Postgres
	for _, scope := range scopes {
		if len(scope.Parents) == 0 {
			continue
		}
		set, arg := memberRefSource(postgres, scope.Parents)
		from, owner, position := "plugin_items i", "i.parent_ref", "-1"
		if scope.Members {
			from, owner, position = displayMembers, "m.item_ref", "m.position"
		}
		var q strings.Builder
		q.WriteString("SELECT " + owner + " AS owner, " + position + " AS position, i.item_ref AS child, CAST(NULL AS BIGINT) AS part_seq FROM " + from + " WHERE " + owner + " IN (" + set + ")")
		args = append(args, arg)
		if !scope.Members {
			q.WriteString(" AND i.library_id=?")
			args = append(args, scope.Library)
			if err := s.appendVisibility(ctx, &q, &args, scope.Library, scope.Policy, false); err != nil {
				return nil, err
			}
		}
		if len(scope.Levels) > 0 {
			q.WriteString(" AND i.level IN (" + store.Placeholders(len(scope.Levels)) + ")")
			for _, level := range scope.Levels {
				args = append(args, level)
			}
		}
		queries = append(queries, q.String())
		if scope.Parts {
			queries = append(queries, "SELECT item_ref, -1, item_ref, seq FROM plugin_item_parts WHERE item_ref IN ("+set+")")
			args = append(args, arg)
		}
	}
	if len(queries) == 0 {
		return out, nil
	}
	rows, err := s.catalogueReader(ctx).QueryContext(ctx, "WITH edges AS ("+strings.Join(queries, " UNION ALL ")+`)
 SELECT `+prefixedItemCols("i.")+`, e.owner, p.seq, p.part_index, p.name, p.mime, p.size, p.duration_sec, p.file_index, p.source, p.updated_at
 FROM edges e JOIN plugin_items i ON i.item_ref=e.child LEFT JOIN plugin_item_parts p ON p.seq=e.part_seq
 ORDER BY e.owner, e.position, i.idx, i.item_ref, p.part_index`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var owner string
		var seq, index, size, file, updated sql.NullInt64
		var name, mime, source sql.NullString
		var duration sql.NullFloat64
		item, _, _, err := scanItemRowExtra(rows, &owner, &seq, &index, &name, &mime, &size, &duration, &file, &source, &updated)
		if err != nil {
			return nil, err
		}
		ref := core.ItemRef(owner)
		children := out[ref]
		if seq.Valid {
			part := StoredPart{ItemRef: ref, Key: core.PluginKey(seq.Int64), Seq: seq.Int64, PartIndex: int(index.Int64),
				Name: name.String, MIME: mime.String, Size: size.Int64, DurationSec: duration.Float64, Source: source.String, UpdatedAt: updated.Int64}
			if file.Valid {
				i := int(file.Int64)
				part.FileIndex = &i
			}
			children.Parts = append(children.Parts, part)
		} else {
			children.Items = append(children.Items, item)
		}
		out[ref] = children
	}
	return out, rows.Err()
}
