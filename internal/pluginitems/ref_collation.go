package pluginitems

import (
	"context"
	"database/sql"
	"regexp"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

// PostgreSQL keeps plugin_items.item_ref, and what was made like it, in the collation "C",
// and the references in some tables beside it in the default one. A comparison of the two is
// made in "C", so the index of the default one can't be used: a trigger that looks an item
// up there reads the table whole, for each item that changes. This step names the default
// collation in the triggers that do. It takes their functions as the server has them,
// whatever wrote them, and touches no table.
const refCollation = "plugin_ref_collation"

const defaultCollation = ` COLLATE "default"`

func init() {
	store.RegisterAfterVersion(refCollation, 1, "pluginitems", 93)
	store.Register(refCollation, 1, "")
	store.RegisterPostgresApply(refCollation, 1, nameRefCollations)
}

func nameRefCollations(ctx context.Context, tx *sql.Tx) error {
	functions, err := pluginTriggers(ctx, tx)
	if err != nil {
		return err
	}
	for _, f := range functions {
		if named, places := f.nameCollation(); places > 0 {
			if _, err := tx.ExecContext(ctx, named); err != nil {
				return err
			}
		}
	}
	return nil
}

// A pluginTrigger is a trigger function of a plugin table, and the collations of its columns.
type pluginTrigger struct {
	on, name, function string
	collation          map[string]string // by table.column
}

func pluginTriggers(ctx context.Context, db store.Querier) ([]pluginTrigger, error) {
	collation := map[string]string{}
	rows, err := db.QueryContext(ctx, `SELECT c.relname||'.'||a.attname, COALESCE(co.collname,'') FROM pg_attribute a JOIN pg_class c ON c.oid=a.attrelid
		LEFT JOIN pg_collation co ON co.oid=a.attcollation
		WHERE c.relkind IN ('r','p') AND c.relnamespace=current_schema()::regnamespace AND c.relname LIKE 'plugin%' AND a.attnum>0 AND NOT a.attisdropped`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var column, name string
		if err := rows.Scan(&column, &name); err != nil {
			rows.Close()
			return nil, err
		}
		collation[column] = name
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows, err = db.QueryContext(ctx, `SELECT MIN(c.relname),p.proname,pg_get_functiondef(p.oid) FROM pg_trigger t JOIN pg_proc p ON p.oid=t.tgfoid
		JOIN pg_language l ON l.oid=p.prolang JOIN pg_class c ON c.oid=t.tgrelid
		WHERE NOT t.tgisinternal AND l.lanname='plpgsql' AND c.relnamespace=current_schema()::regnamespace AND c.relname LIKE 'plugin%'
		GROUP BY p.oid,p.proname ORDER BY p.proname`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []pluginTrigger
	for rows.Next() {
		f := pluginTrigger{collation: collation}
		if err := rows.Scan(&f.on, &f.name, &f.function); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

var (
	triggerTable = regexp.MustCompile(`\b(?:FROM|UPDATE|JOIN)\s+(plugin\w+)(?:\s+(?:AS\s+)?([a-z]\w*))?`)
	triggerValue = regexp.MustCompile(`(?:\b(\w+)\.)?\b(\w+)\s*=\s*(?:NEW|OLD)\.(\w+)\b(\s+COLLATE\b)?`)
	// The picks of a collection's facets are named by the rows of the collection.
	triggerFacets = regexp.MustCompile(`(DELETE\s+FROM\s+plugin_collection_facets\s+WHERE\s+\(collection_id,\s*item_ref\)\s+IN\s+\(SELECT\s+collection_id,\s*item_ref)(\s+COLLATE\b)?`)
)

// A refLookup is a place where a trigger compares a value of its row with a column.
type refLookup struct {
	end    int  // of the comparison
	named  bool // it names a collation
	needed bool // the row's value is kept in "C" and the column isn't
	lost   bool // the column is kept in "C" and the comparison names another collation
}

// lookups finds the places in f that need the collation, or have one they must not have.
func (f pluginTrigger) lookups() (out []refLookup) {
	at := 0
	for _, statement := range strings.SplitAfter(f.function, ";") {
		tables := triggerTable.FindAllStringSubmatchIndex(statement, -1)
		for _, m := range triggerValue.FindAllStringSubmatchIndex(statement, -1) {
			alias, column := "", statement[m[4]:m[5]]
			if m[2] >= 0 {
				alias = statement[m[2]:m[3]]
			}
			// The nearest table before it that has the column, or the alias.
			table := ""
			for i := len(tables) - 1; i >= 0 && table == ""; i-- {
				t := tables[i]
				if t[0] > m[0] || !strings.Contains(statement[t[1]:m[0]], "WHERE") {
					continue
				}
				name := statement[t[2]:t[3]]
				if _, has := f.collation[name+"."+column]; !has || alias != "" && alias != name && (t[4] < 0 || statement[t[4]:t[5]] != alias) {
					continue
				}
				table = name
			}
			of := f.collation[table+"."+column]
			place := refLookup{end: at + m[7], named: m[8] >= 0}
			place.needed = of == "default" && f.collation[f.on+"."+statement[m[6]:m[7]]] == "C"
			place.lost = of == "C" && strings.HasPrefix(statement[m[7]:], defaultCollation)
			if place.needed || place.lost {
				out = append(out, place)
			}
		}
		for _, m := range triggerFacets.FindAllStringSubmatchIndex(statement, -1) {
			out = append(out, refLookup{end: at + m[3], named: m[4] >= 0, needed: true})
		}
		at += len(statement)
	}
	return out
}

// nameCollation is f's function with the collation named in each such place, and in how
// many it was missing.
func (f pluginTrigger) nameCollation() (function string, places int) {
	function = f.function
	for _, place := range slices.Backward(f.lookups()) {
		if place.needed && !place.named {
			function = function[:place.end] + defaultCollation + function[place.end:]
			places++
		}
	}
	return function, places
}

// TriggersWithoutCollation names the triggers of plugin tables that can't use an index to
// look a reference up, because a collation is missing or one is named that the column
// doesn't have. It counts the places that need one.
func TriggersWithoutCollation(ctx context.Context, db store.Querier) (functions []string, places int, err error) {
	triggers, err := pluginTriggers(ctx, db)
	for _, f := range triggers {
		wrong := false
		for _, place := range f.lookups() {
			if place.needed {
				places++
			}
			wrong = wrong || place.lost || place.needed && !place.named
		}
		if wrong {
			functions = append(functions, f.name)
		}
	}
	return functions, places, err
}
