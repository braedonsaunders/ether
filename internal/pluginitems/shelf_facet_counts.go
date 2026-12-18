package pluginitems

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const shelfFacetCountTable = "plugin_shelf_admission_facet_count"
const shelfFacetCountKey = "library_id,policy_hash,collection_id,level,label_band,field,kind,value_key"
const shelfFacetPosting = "plugin_shelf_admission_facet a"
const countedShelfFacets = "a.kind NOT IN ('declared','sort','sort-missing')"

func init() {
	const version = 83
	for _, d := range []store.Dialect{store.SQLite, store.Postgres} {
		levelType := "TEXT"
		if d == store.Postgres {
			levelType = `TEXT COLLATE "C"`
		}
		ddl := "CREATE TABLE " + shelfFacetCountTable + ` (
			library_id BIGINT NOT NULL, policy_hash TEXT NOT NULL, collection_id BIGINT NOT NULL,
			level ` + levelType + ` NOT NULL, label_band INTEGER NOT NULL,
			field TEXT NOT NULL, kind TEXT NOT NULL, value_key TEXT NOT NULL, total BIGINT NOT NULL,
			PRIMARY KEY (` + shelfFacetCountKey + `)
		); CREATE INDEX plugin_shelf_admission_facet_count_empty
			ON ` + shelfFacetCountTable + `(library_id) WHERE total=0;
		` + shelfFacetCountDelta(d, false, shelfFacetPosting, "TRUE") + ";"
		if d == store.SQLite {
			store.Register("pluginitems", version, ddl)
		} else {
			store.RegisterDialect("pluginitems", version, d, ddl)
		}
	}
	store.RegisterLocalTable(shelfFacetCountTable)
}

func shelfFacetCountValue(d store.Dialect, col string) string {
	if d == store.Postgres {
		// The posting seek still compares full values. This digest keeps the
		// selectivity key within PostgreSQL's index entry size limit.
		return "md5(" + col + ")"
	}
	return col
}

func shelfFacetCountDelta(d store.Dialect, remove bool, source, where string) string {
	key := "a.library_id,a.policy_hash,a.collection_id,a.level,a.label_band,a.field,a.kind," + shelfFacetCountValue(d, "a.value")
	count := "COUNT(*)"
	if remove {
		count = "-" + count
	}
	return "INSERT INTO " + shelfFacetCountTable + "(" + shelfFacetCountKey + ",total) " +
		"SELECT " + key + "," + count + " FROM " + source + " WHERE " + countedShelfFacets +
		" AND (" + where + ") GROUP BY " + key + " ORDER BY " + key +
		" ON CONFLICT(" + shelfFacetCountKey + ") DO UPDATE SET total=" + shelfFacetCountTable + ".total+excluded.total"
}

func dirtyShelfFacetCountSource(d store.Dialect, libraries string) string {
	dirty := "(SELECT DISTINCT library_id,item_ref FROM plugin_shelf_admission_dirty WHERE " + libraries + ") dirty"
	if d == store.Postgres {
		return dirty + " CROSS JOIN LATERAL (SELECT * FROM plugin_shelf_admission_facet " +
			"WHERE library_id=dirty.library_id AND source_ref=dirty.item_ref OFFSET 0) a"
	}
	return dirty + " CROSS JOIN " + shelfFacetPosting + " INDEXED BY plugin_shelf_admission_facet_item" +
		" ON a.library_id=dirty.library_id AND a.source_ref=dirty.item_ref"
}

func addShelfFacetCounts(ctx context.Context, tx *sql.Tx, d store.Dialect, lib core.LibraryID, p shelfAdmissionProgram, dirty bool) error {
	source := shelfFacetPosting
	where := "a.library_id=? AND a.policy_hash=?"
	args := []any{lib, p.hash}
	if dirty {
		source = dirtyShelfFacetCountSource(d, "library_id=?")
		where = "a.policy_hash=?"
	}
	_, err := tx.ExecContext(ctx, shelfFacetCountDelta(d, false, source, where), args...)
	return err
}

func subtractShelfFacetCounts(ctx context.Context, tx *sql.Tx, d store.Dialect, libraries, bind string) error {
	where := "library_id IN (" + libraries + ")"
	source := dirtyShelfFacetCountSource(d, where)
	if _, err := tx.ExecContext(ctx, shelfFacetCountDelta(d, true, source, "TRUE"), bind); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "DELETE FROM "+shelfFacetCountTable+" WHERE total=0 AND "+where, bind)
	return err
}

type shelfPostingCountRequest struct {
	Clause int    `json:"clause"`
	Level  string `json:"level"`
	Band   int    `json:"band"`
	Field  string `json:"field"`
	Kind   string `json:"kind"`
	Value  string `json:"value"`
}

func shelfSeeksSupported(seeks []shelfFacetSeek, kinds []string) bool {
	for _, seek := range seeks {
		if kind, ranged := strings.CutPrefix(seek.kind, "range-"); ranged && !slices.Contains(kinds, kind+"\x00"+seek.field) {
			return false
		}
	}
	return len(seeks) > 0
}

// Compare exact posting weights within the policy, collection, levels and
// active label bands. The winner drives the ordered query and the original
// SQL predicates probe the other clauses. The tally counts static admissions;
// viewer-state filters and the shifting date window still run in the page.
func (s *Service) pickShelfPosting(ctx context.Context, q BrowseQuery, read shelfAdmissionRead, options [][]shelfFacetSeek) ([]shelfFacetSeek, error) {
	var supported [][]shelfFacetSeek
	for _, seeks := range options {
		if shelfSeeksSupported(seeks, read.rangeKinds) {
			supported = append(supported, seeks)
		}
	}
	if len(supported) <= 1 || len(read.levels) == 0 || len(read.bands) == 0 {
		if len(supported) == 0 {
			return nil, nil
		}
		return supported[0], nil
	}
	var wanted []shelfPostingCountRequest
	for idx, seeks := range supported {
		for _, seek := range seeks {
			for _, level := range read.levels {
				for _, band := range read.bands {
					wanted = append(wanted, shelfPostingCountRequest{idx, level, band, seek.field, seek.kind, seek.value})
				}
			}
		}
	}
	raw, err := json.Marshal(wanted)
	if err != nil {
		return nil, err
	}
	d := store.DialectOf(s.db)
	source := `SELECT json_extract(value,'$.clause') AS clause,json_extract(value,'$.level') AS level,
		json_extract(value,'$.band') AS band,json_extract(value,'$.field') AS field,
		json_extract(value,'$.kind') AS kind,json_extract(value,'$.value') AS value FROM json_each(?)`
	if d == store.Postgres {
		source = `SELECT * FROM json_to_recordset(CAST(? AS JSON))
			AS w(clause INTEGER,level TEXT,band INTEGER,field TEXT,kind TEXT,value TEXT)`
	}
	value := shelfFacetCountValue(d, "(CASE WHEN w.kind='real' THEN CAST(CAST(w.value AS DOUBLE PRECISION) AS TEXT) ELSE w.value END)")
	where := "c.library_id=? AND c.policy_hash=? AND c.collection_id=? AND c.level=w.level AND c.label_band=w.band" +
		" AND c.field=w.field AND c.kind=w.kind AND c.value_key=" + value
	probe := " LEFT JOIN " + shelfFacetCountTable + " c ON " + where
	if d == store.Postgres {
		probe = " LEFT JOIN LATERAL (SELECT c.total FROM " + shelfFacetCountTable + " c WHERE " + where + " LIMIT 1) c ON TRUE"
	}
	query := "WITH wanted AS (" + source + ") SELECT w.clause FROM wanted w" + probe +
		" GROUP BY w.clause ORDER BY SUM(COALESCE(c.total,0)),w.clause LIMIT 1"
	var idx int
	if err := s.catalogueReader(ctx).QueryRowContext(ctx, query, string(raw), q.LibraryID, read.hash, q.CollectionID).Scan(&idx); err != nil {
		return nil, err
	}
	return supported[idx], nil
}
