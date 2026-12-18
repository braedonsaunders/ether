package pluginitems

import (
	"context"
	"database/sql"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins"
)

type shelfCustomSort struct {
	Field, Column string
}

func declaredShelfSorts(decl plugins.MediaKindMeta) []shelfCustomSort {
	var sorts []shelfCustomSort
	for _, offered := range decl.Browse.Sorts {
		field, _, ok := plugins.ParseKindFieldSort(offered)
		if !ok {
			continue
		}
		declared, ok := decl.IndexedSortField(field)
		if !ok {
			continue
		}
		column := "v_int"
		if declared.Type == "float" {
			column = "v_real"
		}
		sorts = append(sorts, shelfCustomSort{field, column})
	}
	return sorts
}

func writeShelfCustomSorts(ctx context.Context, tx *sql.Tx, library core.LibraryID, p shelfAdmissionProgram, dirty bool) error {
	for _, sort := range p.sorts {
		number := "f.v_int"
		if sort.Column == "v_real" {
			number = "ether_facet_float_key(f.v_real)"
		}
		for _, scope := range append([]shelfDeclaredScope{{}}, p.scopes...) {
			query := `INSERT INTO plugin_shelf_admission_facet
				(library_id,policy_hash,collection_id,item_ref,source_ref,level,field,kind,value,released,added_at,rating,sort_title,year,idx,track_order,movie,visible,label_band,order_num)
				SELECT DISTINCT a.library_id,a.policy_hash,a.collection_id,a.item_ref,a.source_ref,a.level,CAST(? AS TEXT),
					CASE WHEN f.item_ref IS NULL THEN 'sort-missing' ELSE 'sort' END,CAST(? AS TEXT),
					a.released,a.added_at,a.rating,a.sort_title,a.year,a.idx,a.track_order,a.movie,a.visible,a.label_band,COALESCE(` + number + `,0)
				FROM ` + shelfFacetSource(p) + ` a JOIN plugin_items i ON i.item_ref=a.source_ref
				LEFT JOIN plugin_item_fields f ON f.item_ref=a.item_ref AND f.field=? AND f.v_text=''
				WHERE a.library_id=? AND a.policy_hash=?`
			args := []any{sort.Field, scope.Key, sort.Field, library, p.hash}
			if scope.Predicate != "" {
				query += " AND (" + scope.Predicate + ")"
				args = append(args, scope.Args...)
			}
			if dirty {
				query += " AND a.source_ref IN (SELECT item_ref FROM plugin_shelf_admission_dirty WHERE library_id=?)"
				args = append(args, library)
			}
			if _, err := tx.ExecContext(ctx, query, args...); err != nil {
				return err
			}
		}
	}
	return nil
}

func (p browseQueryPlan) shelfFieldValuePage(pg bool, field indexedBrowseSort, cur browseCursor, desc bool, limit int) (string, []any) {
	scope := p.shelfAdmission.scope
	p.shelfAdmission.scope = ""
	p.shelfFacet = []shelfFacetSeek{{kind: "sort", field: field.key, value: scope}}
	dir, op := "ASC", ">"
	if desc {
		dir, op = "DESC", "<"
	}
	where, args := p.baseWhere, append([]any(nil), p.baseArgs...)
	if cur.ItemRef != "" {
		key := cur.IntVal
		if field.column == "v_real" {
			key = facetFloatKey(cur.FloatVal)
		}
		where += " AND (a.order_num,a.item_ref) " + op + " (?,?)"
		args = append(args, key, cur.ItemRef)
	}
	return p.shelfAdmissionPage(pg, prefixedItemCols("i.")+",i.order_num", where, args,
		"i.order_num "+dir+",i.item_ref "+dir, limit)
}

func (p browseQueryPlan) shelfFieldMissingPlan(field string) browseQueryPlan {
	scope := p.shelfAdmission.scope
	p.shelfAdmission.scope = ""
	p.shelfFacet = []shelfFacetSeek{{kind: "sort-missing", field: field, value: scope}}
	return p
}

func shelfFacetIndexForOrder(field, dir string) string {
	if field == "order_num" {
		return "plugin_shelf_admission_field_order"
	}
	return shelfAdmissionFacetIndex(field, strings.ToUpper(dir))
}
