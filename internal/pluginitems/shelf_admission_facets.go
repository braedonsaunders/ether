package pluginitems

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/store"
)

// A facet seek supplies an equality prefix to the admission order index.
type shelfFacetSeek struct {
	kind, field, value, cast string
}

func shelfFacetSeeks(c browseFacetClause) []shelfFacetSeek {
	if c.negate {
		return nil
	}
	if numeric := shelfNumberBucketSeeks(c); len(numeric) > 0 {
		return numeric
	}
	if c.isRange || c.kind == clauseEnvelope {
		return shelfRangeSeeks(c)
	}
	var out []shelfFacetSeek
	switch c.kind {
	case clauseText:
		for _, value := range c.vals {
			out = append(out, shelfFacetSeek{kind: "text", field: c.key, value: value})
		}
	case clausePeople:
		for _, id := range c.pids {
			out = append(out, shelfFacetSeek{kind: "int", field: c.key, value: strconv.FormatInt(id, 10)})
		}
	case clausePersonID:
		for _, field := range c.peopleFields {
			out = append(out, shelfFacetSeek{kind: "int", field: field, value: strconv.FormatInt(c.pids[0], 10)})
		}
	case clauseInt, clauseFloat:
		for _, d := range c.disjuncts {
			for _, arg := range d.args {
				switch n := arg.(type) {
				case int64:
					out = append(out, shelfFacetSeek{kind: "int", field: c.key, value: strconv.FormatInt(n, 10)})
				case float64:
					out = append(out, shelfFacetSeek{kind: "real", field: c.key, value: strconv.FormatFloat(n, 'g', -1, 64), cast: "DOUBLE PRECISION"})
				}
			}
		}
	case clauseDisjunction:
		for _, alt := range c.alternatives {
			seeks := shelfFacetSeeks(alt)
			if len(seeks) == 0 {
				return nil
			}
			out = append(out, seeks...)
		}
	}
	return out
}

// Use the same typed bucket IDs as the numeric tally. User-entered
// ranges that aren't bucket IDs continue through the full facet predicate.
func shelfNumberBucketSeeks(c browseFacetClause) []shelfFacetSeek {
	var kind, field string
	switch {
	case c.kind == clauseEnvelope && (c.key == "released" || c.key == "decade" && c.ftype == ""):
		kind = c.key
	case c.kind == clauseDateDecade:
		kind, field = "date-decade", c.key
	case c.kind == clauseInt && (c.ftype == "date" || c.ftype == "duration"):
		kind, field = c.ftype, c.key
	default:
		return nil
	}
	out := make([]shelfFacetSeek, 0, len(c.vals))
	for _, value := range c.vals {
		var bucket int64
		var ok bool
		switch kind {
		case "duration":
			for i, b := range libraryfilter.DurationBucketDefs {
				if b.ID == value {
					bucket, ok = int64(i), true
					break
				}
			}
		case "decade":
			start, _, valid := libraryfilter.ParseDecadeBucket(value)
			bucket, ok = int64(start), valid
		case "date-decade":
			start, _, valid := libraryfilter.ParseDateDecadeBucket(value)
			bucket, ok = int64(time.Unix(start, 0).UTC().Year()), valid
		default:
			start, _, valid := libraryfilter.ParseDateYearBucket(value)
			bucket, ok = int64(time.Unix(start, 0).UTC().Year()), valid
		}
		if !ok {
			return nil
		}
		out = append(out, shelfFacetSeek{kind: kind, field: field, value: strconv.FormatInt(bucket, 10)})
	}
	return out
}

func writeShelfNumberBuckets(ctx context.Context, tx *sql.Tx, library core.LibraryID, p shelfAdmissionProgram, dirty bool) error {
	query := `INSERT INTO plugin_shelf_admission_facet
	(library_id,policy_hash,collection_id,item_ref,source_ref,level,field,kind,value,released,added_at,rating,sort_title,year,idx,track_order,movie,visible,label_band)
	SELECT a.library_id,a.policy_hash,a.collection_id,a.item_ref,a.source_ref,a.level,m.field,m.kind,CAST(m.bucket AS TEXT),
	a.released,a.added_at,a.rating,a.sort_title,a.year,a.idx,a.track_order,a.movie,a.visible,a.label_band
	FROM ` + shelfFacetSource(p) + ` a JOIN plugin_facet_number_member m ON m.item_ref=a.source_ref
	WHERE a.library_id=? AND a.policy_hash=? AND m.kind IN ('date','duration','released','decade','date-decade')`
	args := []any{library, p.hash}
	if dirty {
		query += " AND a.source_ref IN (SELECT item_ref FROM plugin_shelf_admission_dirty WHERE library_id=?)"
		args = append(args, library)
	}
	_, err := tx.ExecContext(ctx, query, args...)
	return err
}

// Declared shelf filters are finite and known when a policy is published.
// Index the whole predicate so an intersection of common facets can be
// empty without scanning the postings of either facet.
type shelfDeclaredScope struct {
	Key, Predicate string
	Args           []any
}

func declaredShelfScopes(decl plugins.MediaKindMeta, pg bool) []shelfDeclaredScope {
	var shelves []plugins.KindLibraryShelf
	shelves = append(shelves, decl.Library.Shelves...)
	for _, tab := range decl.Library.Tabs {
		shelves = append(shelves, tab.Shelves...)
	}
	var scopes []shelfDeclaredScope
	seen := make(map[string]bool)
	for _, shelf := range shelves {
		q := BrowseQuery{Facets: shelf.EffectiveFilters()}
		if filter := shelf.EffectiveTabFilter(); filter != nil {
			specs, fallback := filter.ToPolicy("")
			policy, err := compileKindPolicy(decl, specs, fallback)
			if err != nil {
				continue // Browse reports validation failures through its normal path.
			}
			q.TabPolicy = policy
		}
		scope := declaredShelfScope(q, decl, pg)
		if scope.Key != "" && !seen[scope.Key] {
			scopes = append(scopes, scope)
			seen[scope.Key] = true
		}
	}
	slices.SortFunc(scopes, func(a, b shelfDeclaredScope) int { return strings.Compare(a.Key, b.Key) })
	return scopes
}

func declaredShelfScope(q BrowseQuery, decl plugins.MediaKindMeta, pg bool) shelfDeclaredScope {
	types := make(map[string]string, len(decl.Fields))
	for _, field := range decl.Fields {
		types[field.Key] = field.Type
	}
	clauses, impossible := collectBrowseFieldClauses(q, types, declaredPeopleFields(decl))
	dialect := store.SQLite
	if pg {
		dialect = store.Postgres
	}
	tab, tabArgs := compiledKindPolicySQL(decl, q.TabPolicy.PluginShelfStatic(), dialect, false, 0)
	if impossible || tab == "1=1" && (len(clauses) == 0 || len(clauses) == 1 && !clauses[0].isRange && clauses[0].kind != clauseEnvelope && len(shelfFacetSeeks(clauses[0])) > 0) {
		return shelfDeclaredScope{}
	}
	var where strings.Builder
	var args []any
	for _, clause := range clauses {
		appendBrowseClauseSQL(&where, &args, clause, types, pg)
	}
	if tab != "1=1" {
		where.WriteString(" AND (" + tab + ")")
		args = append(args, tabArgs...)
	}
	if where.Len() == 0 {
		return shelfDeclaredScope{}
	}
	predicate := strings.TrimPrefix(where.String(), " AND ")
	encoded, _ := json.Marshal(args)
	sum := sha256.Sum256(append([]byte(predicate+"\x00"), encoded...))
	return shelfDeclaredScope{hex.EncodeToString(sum[:]), predicate, args}
}

func writeDeclaredShelfScopes(ctx context.Context, tx *sql.Tx, library core.LibraryID, p shelfAdmissionProgram, dirty bool) error {
	const insert = `INSERT INTO plugin_shelf_admission_facet
	(library_id,policy_hash,collection_id,item_ref,source_ref,level,field,kind,value,released,added_at,rating,sort_title,year,idx,track_order,movie,visible,label_band)
	SELECT a.library_id,a.policy_hash,a.collection_id,a.item_ref,a.source_ref,a.level,'','declared',CAST(? AS TEXT),
	a.released,a.added_at,a.rating,a.sort_title,a.year,a.idx,a.track_order,a.movie,a.visible,a.label_band
	FROM %s a JOIN plugin_items i ON i.item_ref=a.source_ref
	WHERE a.library_id=? AND a.policy_hash=? AND (`
	for _, scope := range p.scopes {
		query := fmt.Sprintf(insert, shelfFacetSource(p)) + scope.Predicate + ")"
		args := append([]any{scope.Key, library, p.hash}, scope.Args...)
		if dirty {
			query += " AND a.source_ref IN (SELECT item_ref FROM plugin_shelf_admission_dirty WHERE library_id=?)"
			args = append(args, library)
		}
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			return err
		}
	}
	return nil
}
