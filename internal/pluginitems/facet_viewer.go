package pluginitems

import (
	"cmp"
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A viewer who has rules or limits of their own gets the values of a filter by looking at
// the items, since what the store counts is everybody's. In a library of up to
// smallPluginLibraryMax items all are looked at. Above it viewerFacetBudget of them are,
// shared by the values, the largest viewerFacetValues of them: all items of a small value,
// and of a larger one as many as it has a share, from all over the library, since what a
// viewer may see can lie together. They are the same ones every time. A value without an
// item to see among those is left out, never offered on suspicion.
const (
	viewerFacetBudget = 6000
	viewerFacetValues = 400
)

// viewerFacetValue is a value the viewer may see: count of its items, more when atLeast,
// and one of them.
type viewerFacetValue struct {
	text    string
	person  int64 // of a people field
	count   int
	atLeast bool
	ref     string
}

func (v viewerFacetValue) byName(w viewerFacetValue) int {
	return cmp.Or(cmp.Compare(strings.ToLower(v.text), strings.ToLower(w.text)), cmp.Compare(v.text, w.text), cmp.Compare(v.person, w.person))
}

// viewerFacet is what limitedFacet looks for.
type viewerFacet struct {
	kept         bool
	level, field string
	people       bool
	only         []string // the values a plugin declared for its picker
	terms        []string // of a query for the names
}

// limitedFacet are the values of a field for a viewer with rules or limits. ok is false
// when that is not asked for, or when the library is small enough to look at everything.
func (s *Service) limitedFacet(ctx context.Context, rec KindRecord, q viewerFacet, scoped bool, where string, args []any) (out []viewerFacetValue, ok bool, err error) {
	if q.kept {
		sql, bind, err := s.groupKept(ctx, BrowseQuery{LibraryID: rec.LibraryID, Level: q.level, AnyLevel: q.level == "", ProjectedVisibility: where, ProjectedVisibilityArgs: args}, q.field, &q)
		if err != nil {
			return nil, true, err
		}
		rows, err := s.catalogueReader(ctx).QueryContext(ctx, sql, bind...)
		if err != nil {
			return nil, true, err
		}
		defer rows.Close()
		for rows.Next() {
			var v viewerFacetValue
			if err = rows.Scan(&v.text, &v.count, &v.ref, &v.person); err != nil {
				return nil, true, err
			}
			if len(q.terms) == 0 || foldedWordsMatch(v.text, q.terms) {
				out = append(out, v)
			}
		}
		return out, true, rows.Err()
	}
	if !scoped {
		return nil, false, nil
	}
	tally, err := s.libraryTally(ctx, rec.LibraryID)
	if err != nil || !tally.active || tally.countFor(q.level) <= smallPluginLibraryMax {
		return nil, false, err
	}
	pg := store.DialectOf(s.db) == store.Postgres
	table, value, label, fold := "plugin_item_field_tally", "v_text", "v_text", "v_fold"
	if q.people {
		if err := s.requirePersonTallies(ctx, rec.LibraryID); err != nil {
			return nil, false, err
		}
		table, value, label, fold = "plugin_item_person_tally", "v_int", "label", "label_fold"
	}
	var stored strings.Builder
	stored.WriteString(`SELECT ` + value + `,` + label + `,cnt FROM ` + table + ` WHERE library_id=? AND level=? AND field=? AND cnt>0`)
	bind := []any{int64(rec.LibraryID), q.level, q.field}
	if !q.people {
		stored.WriteString(` AND v_text<>''` + facetPickerPredicate("v_text", q.only, &bind))
	}
	appendFoldedWordPrefixCol(&stored, &bind, fold, q.terms)
	lower := map[bool]string{true: "label_lower", false: "v_lower"}[q.people]
	order := lower
	if pg {
		order = `left(` + lower + `,256),` + lower
	}
	stored.WriteString(` ORDER BY cnt DESC,` + order + `,` + value + ` LIMIT ?`)
	rows, err := s.catalogueReader(ctx).QueryContext(ctx, stored.String(), append(bind, viewerFacetValues)...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	var counts []int
	for rows.Next() {
		var v viewerFacetValue
		var n int
		into := any(new(string))
		if q.people {
			into = &v.person
		}
		if err := rows.Scan(into, &v.text, &n); err != nil {
			return nil, false, err
		}
		v.text = strings.TrimSpace(v.text)
		out, counts = append(out, v), append(counts, n)
	}
	if err := rows.Err(); err != nil || len(out) == 0 {
		return nil, true, err
	}
	rows.Close()

	each := facetShare(counts, viewerFacetBudget)
	large := 0 // the first ones, of which not all items are looked at
	for large < len(counts) && counts[large] > each {
		large++
	}
	r := limitedFacetRead{Service: s, rec: rec, q: q, pg: pg, where: where, args: args, levels: len(tally.levelCounts)}
	if err := r.all(ctx, out[large:], each); err != nil {
		return nil, false, err
	}
	if err := r.spread(ctx, out[:large], each); err != nil {
		return nil, false, err
	}
	for i := range out[:large] {
		out[i].atLeast = true
	}
	return slices.DeleteFunc(out, func(v viewerFacetValue) bool { return v.count == 0 || v.text == "" }), true, nil
}

// limitedFacetRead looks at items of values, and sets the count and the ref of those.
type limitedFacetRead struct {
	*Service
	rec    KindRecord
	q      viewerFacet
	pg     bool
	where  string // of plugin_items i, with args
	args   []any
	levels int
}

// given are values as the table g(n,val), and the condition that a row f of the fields is
// of g.val and of an item of this kind: those are beside each other in the index of the
// values, from the ref first on.
func (r limitedFacetRead) given(values []viewerFacetValue) (table string, bind []any, is string, isBind []any, first string) {
	typ, is := `TEXT`, `f.v_text=g.val`
	switch {
	case r.q.people:
		typ, is = `BIGINT`, `f.v_int<>0 AND f.v_int=g.val`
	case r.pg:
		is = `left(f.v_text,256)=left(g.val,256) AND f.v_text=g.val`
	}
	rows := make([]string, len(values))
	for i, v := range values {
		rows[i] = `(CAST(? AS INTEGER),CAST(? AS ` + typ + `))`
		if bind = append(bind, i, v.text); r.q.people {
			bind[len(bind)-1] = v.person
		}
	}
	first = string(core.NewItemRef(r.rec.PluginID, r.rec.KindKey, ""))
	return `g(n,val) AS (VALUES ` + strings.Join(rows, ",") + `)`, bind, `f.field=? AND ` + is + ` AND f.item_ref<?`, []any{r.q.field, first[:len(first)-1] + ";"}, first
}

// all looks at every item of values, which are at most each of one. The items of other
// levels are between them, so what is passed over has an end too.
func (r limitedFacetRead) all(ctx context.Context, values []viewerFacetValue, each int) error {
	if len(values) == 0 {
		return nil
	}
	table, bind, is, isBind, first := r.given(values)
	end := 8 * each
	bind = append(append(append(append(bind, r.q.level), r.args...), isBind...), first, end)
	return r.read(ctx, values, end, `WITH `+table+`
SELECT g.n,(SELECT CAST(COUNT(DISTINCT v.ref) AS TEXT)||' '||CAST(COUNT(*) AS TEXT)||' '||COALESCE(MIN(v.ref),'') FROM (
	SELECT CASE WHEN i.level=? AND `+r.where+` THEN i.item_ref END AS ref FROM (
		SELECT f.item_ref FROM plugin_item_fields f WHERE `+is+` AND f.item_ref>=? ORDER BY f.item_ref LIMIT ?
	) c JOIN plugin_items i ON i.item_ref=c.item_ref
) v) FROM g`, bind)
}

// spread looks at one item of each value behind each of so many places, which are as far
// from each other as the library is long.
func (r limitedFacetRead) spread(ctx context.Context, values []viewerFacetValue, places int) error {
	if len(values) == 0 {
		return nil
	}
	var from, to int64
	if err := r.catalogueReader(ctx).QueryRowContext(ctx, `SELECT COALESCE((SELECT seq FROM plugin_items WHERE library_id=? ORDER BY seq LIMIT 1),0),
 COALESCE((SELECT seq FROM plugin_items WHERE library_id=? ORDER BY seq DESC LIMIT 1),0)`, int64(r.rec.LibraryID), int64(r.rec.LibraryID)).Scan(&from, &to); err != nil {
		return err
	}
	table, bind, is, isBind, _ := r.given(values)
	last := max(places-1, 1)
	bind = append(bind, last, from, to-from, last, int64(r.rec.LibraryID))
	// The next item of the value, or of the few next ones the first of the level.
	next := `SELECT f.item_ref FROM plugin_item_fields f WHERE ` + is + ` AND f.item_ref>=p.ref ORDER BY f.item_ref LIMIT 1`
	bind = append(bind, isBind...)
	if r.levels > 1 {
		next = `SELECT o.item_ref FROM (` + strings.TrimSuffix(next, `1`) + `8) o JOIN plugin_items l ON l.item_ref=o.item_ref WHERE l.level=? ORDER BY o.item_ref LIMIT 1`
		bind = append(bind, r.q.level)
	}
	bind = append(append(bind, r.q.level), r.args...)
	return r.read(ctx, values, 0, `WITH RECURSIVE `+table+`,place(k) AS (SELECT 0 UNION ALL SELECT k+1 FROM place WHERE k<?),
p(ref) AS MATERIALIZED (SELECT DISTINCT (SELECT i.item_ref FROM plugin_items i WHERE i.seq>=CAST(? AS BIGINT)+CAST(? AS BIGINT)*k/? AND i.library_id=? ORDER BY i.seq LIMIT 1) FROM place),
c(n,ref) AS MATERIALIZED (SELECT DISTINCT g.n,(`+next+`) FROM g CROSS JOIN p WHERE p.ref IS NOT NULL)
SELECT c.n,CAST(COUNT(*) AS TEXT)||' 0 '||MIN(i.item_ref) FROM c JOIN plugin_items i ON i.item_ref=c.ref WHERE i.level=? AND `+r.where+` GROUP BY c.n`, bind)
}

// read takes "count looked-at ref" for each number of a value. When as many as end were
// looked at there can be more.
func (r limitedFacetRead) read(ctx context.Context, values []viewerFacetValue, end int, query string, bind []any) error {
	rows, err := r.catalogueReader(ctx).QueryContext(ctx, query, bind...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var n int
		var found string
		if err := rows.Scan(&n, &found); err != nil {
			return err
		}
		count, rest, _ := strings.Cut(found, " ")
		looked, ref, _ := strings.Cut(rest, " ")
		all, _ := strconv.Atoi(looked)
		values[n].count, _ = strconv.Atoi(count)
		values[n].ref, values[n].atLeast = ref, end > 0 && all >= end
	}
	return rows.Err()
}

// facetShare is how many items of each value can be looked at when all together are to be
// at most budget: what a small value doesn't need is for the larger ones.
func facetShare(counts []int, budget int) int {
	counts = slices.Sorted(slices.Values(counts))
	for i, n := range counts {
		share := budget / (len(counts) - i)
		if n > share {
			return max(share, 1)
		}
		budget -= n
	}
	return counts[len(counts)-1] // all of them
}
