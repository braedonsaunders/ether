package pluginitems

import (
	"context"
	"database/sql"
	"math"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/plugins"
)

// Four-bit prefixes give a bounded exact cover for a range of signed keys.
// Each declared numeric field contributes up to sixteen order-index entries
// per value. The existing facet compiler still checks the full clause.
func shelfRangePrefixes(lo, hi int64, kind, field string) []shelfFacetSeek {
	const sign = uint64(1) << 63
	if lo > hi {
		return nil
	}
	start, end := uint64(lo)^sign, uint64(hi)^sign
	var seeks []shelfFacetSeek
	for {
		var shift uint
		for shift < 60 {
			size := uint64(1) << (shift + 4)
			if start&(size-1) != 0 || size-1 > end-start {
				break
			}
			shift += 4
		}
		value := strconv.FormatUint(uint64(shift), 10) + ":" + strconv.FormatInt(int64(start^sign)>>shift, 10)
		seeks = append(seeks, shelfFacetSeek{kind: "range-" + kind, field: field, value: value})
		step := uint64(1) << shift
		if end-start < step {
			return seeks
		}
		start += step
	}
}

func declaredShelfRangeKinds(decl plugins.MediaKindMeta) []string {
	var kinds []string
	for _, field := range decl.Fields {
		if field.Indexed && (field.Type == "int" || field.Type == "float") {
			kinds = append(kinds, field.Type+"\x00"+field.Key)
		}
	}
	for _, facet := range decl.Browse.Facets {
		if facet == "year" || facet == "rating" {
			kinds = append(kinds, facet+"\x00")
		}
	}
	return kinds
}

func shelfRangeSeeks(c browseFacetClause) []shelfFacetSeek {
	kind, field := c.ftype, c.key
	if c.kind == clauseEnvelope && (c.key == "year" || c.key == "rating") {
		kind, field = c.key, ""
	}
	var floating bool
	switch kind {
	case "int", "year":
	case "float", "rating":
		floating = true
	default:
		return nil
	}
	var seeks []shelfFacetSeek
	for _, v := range c.vals {
		lo, hi := int64(math.MinInt64), int64(math.MaxInt64)
		if floating {
			if r, ok := libraryfilter.ParseFloatRange(v); ok {
				if r.HasLo {
					value := r.Lo
					if !r.LoInc {
						value = math.Nextafter(value, math.Inf(1))
					}
					lo = facetFloatKey(value)
				}
				if r.HasHi {
					value := r.Hi
					if !r.HiInc {
						value = math.Nextafter(value, math.Inf(-1))
					}
					hi = facetFloatKey(value)
				}
			} else if value, err := strconv.ParseFloat(v, 64); err == nil && !math.IsNaN(value) && !math.IsInf(value, 0) {
				lo = facetFloatKey(value)
				hi = lo
			} else {
				return nil
			}
		} else if r, ok := libraryfilter.ParseIntRange(v); ok {
			if r.HasLo {
				lo = r.Lo
				if !r.LoInc {
					if lo == math.MaxInt64 {
						continue
					}
					lo++
				}
			}
			if r.HasHi {
				hi = r.Hi
				if !r.HiInc {
					if hi == math.MinInt64 {
						continue
					}
					hi--
				}
			}
		} else if value, err := strconv.ParseInt(v, 10, 64); err == nil {
			lo, hi = value, value
		} else {
			return nil
		}
		if kind == "year" && lo <= 0 || kind == "rating" && lo <= 0 {
			// Explicit zero may match an untallied envelope. Preserve the
			// normal exact predicate for such queries.
			return nil
		}
		seeks = append(seeks, shelfRangePrefixes(lo, hi, kind, field)...)
	}
	return seeks
}

func writeShelfRangePostings(ctx context.Context, tx *sql.Tx, library core.LibraryID, p shelfAdmissionProgram, dirty bool) error {
	if len(p.rangeKinds) == 0 {
		return nil
	}
	var filters []string
	var filterArgs []any
	for _, key := range p.rangeKinds {
		kind, field, _ := strings.Cut(key, "\x00")
		filters = append(filters, "(m.kind=? AND m.field=?)")
		filterArgs = append(filterArgs, kind, field)
	}
	query := `WITH RECURSIVE shifts(n) AS (SELECT 0 UNION ALL SELECT n+4 FROM shifts WHERE n<60)
	INSERT INTO plugin_shelf_admission_facet
	(library_id,policy_hash,collection_id,item_ref,source_ref,level,field,kind,value,released,added_at,rating,sort_title,year,idx,track_order,movie,visible,label_band)
	SELECT DISTINCT a.library_id,a.policy_hash,a.collection_id,a.item_ref,a.source_ref,a.level,m.field,'range-'||m.kind,
		CAST(shifts.n AS TEXT)||':'||CAST(m.bucket >> shifts.n AS TEXT),
		a.released,a.added_at,a.rating,a.sort_title,a.year,a.idx,a.track_order,a.movie,a.visible,a.label_band
	FROM ` + shelfFacetSource(p) + ` a JOIN plugin_facet_number_member m ON m.item_ref=a.source_ref
	CROSS JOIN shifts WHERE a.library_id=? AND a.policy_hash=? AND (` + strings.Join(filters, " OR ") + ")"
	args := append([]any{library, p.hash}, filterArgs...)
	if dirty {
		query += " AND a.source_ref IN (SELECT item_ref FROM plugin_shelf_admission_dirty WHERE library_id=?)"
		args = append(args, library)
	}
	_, err := tx.ExecContext(ctx, query, args...)
	return err
}
