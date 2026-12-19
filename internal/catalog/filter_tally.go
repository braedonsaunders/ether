package catalog

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// catalog_filter_tally keeps the filter-list counts the browse tally
// (browse_tally.go) and the facet tally (facet_tally.go) do not, so every
// facet a Jellyfin or Emby /Items/Filters, a Plex filter list or a Vela
// filter sheet counts is a few tally rows instead of a walk of the library:
//
//   - facets 'rating' (contentRating), 'language' and 'tag' (owner tags):
//     one row per value for every tally member (tallyMemberSQL), split by
//     the aired bit below;
//   - facets 'genre', 'country', 'studio', 'year' and 'first': only the
//     member series that have NOT aired (aired=0). Their full counts are the
//     browse and facet tallies' rows; a listing that hides series which
//     have not aired yet (core.Filter.GateShowAired) subtracts these.
//
// The aired bit is the clock-free part of the "series has aired" gate
// (showGateSQL with GateShowAired): a movie is always aired; a series is
// aired when it is owner-authored, has a stored last air date, has a regular
// season or episode with a known release (a witness), or claims leaves while
// no regular child is mirrored. For a series outside the correction set U
// (premiered inside the evidence window, a last air date or witness release
// inside the last hour or in the future, a playback pin) the gate holds
// exactly when the bit is 1, so
//
//	count = tally(value, aired) - |U ∩ member ∩ value| + |U ∩ where ∩ value|
//
// as tallyTotal reasons for the other tallies. catalog_show_air_proof keeps
// each series' witness and regular-child counts, so the bit never reads the
// episodes.
//
// Writers append signed deltas; the catalogue's fold (foldLibraryTallies)
// moves them into the tally. SQLite uses row triggers. PostgreSQL uses
// statement triggers with transition tables for inserts and deletes and for
// every write to the join tables, so a batch appends one aggregated delta
// per value. A title UPDATE stays a row trigger there: PostgreSQL refuses
// transition tables on a trigger with a column list, and without one every
// update of any catalogue column would materialize its rows. No trigger
// writes a table that has triggers of its own.
//
// PostgreSQL fires a statement's row triggers after the whole statement, so
// a series row and its children changed by one UPDATE are seen in no fixed
// order. A series' bit therefore moves in two steps there: a child's
// trigger moves the proof counts and notes the counts the tally last used
// (catalog_filter_tally_pending, keyed by transaction); every contribution
// written meanwhile takes the bit from those noted counts; and the
// statement's own trigger (catalog_filter_tally_settle) then moves each
// changed series' final row from the old bit to the new one. SQLite fires a
// row's triggers as the row is written and needs none of this.
//
// Upgrades: the migration creates the tables and triggers only. Existing
// titles are counted by an online backfill (store.SubmitOnlineWork), one
// bounded key range per transaction, its cursor (catalog_filter_tally_progress)
// committed with the chunk. The triggers count only titles at or below the
// cursor; the backfill counts the rest. Until it is done, reads take the
// exact live count instead (filterTallyReady).

const (
	filterTallyWork = "catalog_filter_tally"
	// filterTallyStart is the cursor before any key.
	filterTallyStart = "-9223372036854775807"
	// filterTallyLock is the PostgreSQL advisory lock a backfill chunk holds
	// exclusively and an unfinished backfill's triggers share.
	filterTallyLock = `hashtextextended('catalog-filter-tally-backfill',0)`
)

// filterTallyChunk is how many catalogue keys one backfill transaction
// covers; a series key range also reads those series' regular children.
var filterTallyChunk = 500

// filterArm is one facet a member title contributes to.
type filterArm struct {
	facet, value string
	join, joinOn string // a join table and its condition, "" for a title column
	cond         string
	unairedOnly  bool // full counts live in the browse or facet tally
}

func filterArms(a string) []filterArm {
	return []filterArm{
		{facet: "rating", value: a + "content_rating", cond: a + "content_rating<>''"},
		{facet: "language", value: a + "language", cond: a + "language<>''"},
		{facet: "tag", value: "ot.tag", join: "catalog_owner_tags ot", joinOn: "ot.key=" + a + "key"},
		{facet: "genre", value: "g.genre", join: "catalog_genres g", joinOn: "g.key=" + a + "key", cond: "g.genre<>''", unairedOnly: true},
		{facet: "country", value: "co.country", join: "catalog_countries co", joinOn: "co.key=" + a + "key", cond: "co.country<>''", unairedOnly: true},
		{facet: "studio", value: "st.studio", join: "catalog_studios st", joinOn: "st.key=" + a + "key", cond: "st.studio<>''", unairedOnly: true},
		{facet: "year", value: "CAST(" + a + "year AS TEXT)", cond: a + "year>0", unairedOnly: true},
		{facet: "first", value: jumpBucketSQL(a), unairedOnly: true},
	}
}

// airedBitSQL is a title's aired bit (1 or 0) given its series' witness and
// regular-child counts.
func airedBitSQL(a, witnesses, children string) string {
	return `CASE WHEN ` + a + `type<>'show' OR ` + a + `manual_type<>'' OR ` + a + `last_air_ts<>0 OR ` + witnesses + `>0 OR (` + a + `leaf_count>0 AND ` + children + `=0) THEN 1 ELSE 0 END`
}

// airedBitLookup reads the counts by primary key (a trigger row or a query
// alias).
func airedBitLookup(a string) string {
	return airedBitSQL(a,
		`COALESCE((SELECT ap.witnesses FROM catalog_show_air_proof ap WHERE ap.show_key=`+a+`key),0)`,
		`COALESCE((SELECT ap.children FROM catalog_show_air_proof ap WHERE ap.show_key=`+a+`key),0)`)
}

// pgAiredBitLookup is airedBitLookup on PostgreSQL inside a catalog_titles
// statement: a series whose counts moved earlier in the statement keeps the
// counts the tally last used until catalog_filter_tally_settle.
func pgAiredBitLookup(a string) string {
	pending := func(col string) string {
		return `COALESCE((SELECT q.` + col + ` FROM catalog_filter_tally_pending q WHERE q.tx=txid_current() AND q.show_key=` + a + `key),(SELECT ap.` + col + ` FROM catalog_show_air_proof ap WHERE ap.show_key=` + a + `key),0)`
	}
	return airedBitSQL(a, pending("witnesses"), pending("children"))
}

// airedBitJoined reads the counts from a joined proof row p.
func airedBitJoined(a, p string) string {
	return airedBitSQL(a, "COALESCE("+p+"witnesses,0)", "COALESCE("+p+"children,0)")
}

// airChildSQL is a regular season or episode: it decides whether its series
// claims leaves with nothing mirrored. airWitnessSQL is one whose release is
// known: once it has aired, so has its series.
func airChildSQL(c string) string {
	return c + "type IN ('season','episode') AND " + c + "season>0 AND " + c + "show_key<>0"
}

func airWitnessSQL(c string) string {
	return airChildSQL(c) + " AND " + c + "adult=0 AND " + c + "release_known=1"
}

// filterContrib is the statements adding sign times the contributions of
// member titles a to target (the tally, or its delta table). from is "" for
// a trigger row (a is "NEW." or "OLD."), or a FROM source naming a; where
// narrows the titles. bit is a's aired bit.
func filterContrib(target, from, a, bit, sign, where string) []string {
	col := "d"
	if target == "catalog_filter_tally" {
		col = "n"
	}
	out := make([]string, 0, 8)
	for _, arm := range filterArms(a) {
		aired, cond, group := "("+bit+")", where, "1,3,4,5"
		if arm.unairedOnly {
			cond += " AND " + a + "type='show' AND (" + bit + ")=0"
			aired, group = "0", "1,3,4"
		}
		if arm.cond != "" {
			cond += " AND " + arm.cond
		}
		q := "INSERT INTO " + target + "(type,facet,value,rating_rank,aired," + col + ") SELECT " +
			a + "type,'" + arm.facet + "'," + arm.value + "," + a + "content_rating_rank," + aired + ","
		switch {
		case from == "" && arm.join == "":
			q += sign + " WHERE " + cond
		case from == "":
			q += sign + " FROM " + arm.join + " WHERE " + arm.joinOn + " AND " + cond
		default:
			q += "SUM(" + sign + ") FROM " + from
			if arm.join != "" {
				q += " JOIN " + arm.join + " ON " + arm.joinOn
			}
			q += " WHERE " + cond + " GROUP BY " + group
		}
		out = append(out, q)
	}
	return out
}

func joinStatements(stmts []string) string {
	return strings.Join(stmts, ";\n ") + ";"
}

// sqliteFilterReady is a SQLite trigger's "this key is counted" test.
func sqliteFilterReady(key string) string {
	return "EXISTS (SELECT 1 FROM catalog_filter_tally_progress fp WHERE fp.id=1 AND (fp.done=1 OR fp.upto>=" + key + "))"
}

// sqliteFilterChild moves trigger row c's witness and child counts into its
// series' proof, moving the series' contributions when its bit flips.
func sqliteFilterChild(c, sign string) string {
	ready := sqliteFilterReady(c + "show_key")
	dw := "CASE WHEN " + airWitnessSQL(c) + " THEN " + sign + " ELSE 0 END"
	before := airedBitSQL("a.", "ap.witnesses", "ap.children")
	after := airedBitSQL("a.", "ap.witnesses+("+dw+")", "ap.children+("+sign+")")
	src := "catalog_titles a JOIN catalog_show_air_proof ap ON ap.show_key=a.key"
	flip := "a.key=" + c + "show_key AND " + airChildSQL(c) + " AND " + tallyMemberSQL("a.") + " AND " + ready + " AND (" + before + ")<>(" + after + ")"
	stmts := []string{
		"INSERT INTO catalog_show_air_proof(show_key,witnesses,children) SELECT " + c + "show_key,0,0 WHERE " + airChildSQL(c) + " AND " + ready + " ON CONFLICT(show_key) DO NOTHING",
	}
	stmts = append(stmts, filterContrib("catalog_filter_tally_delta", src, "a.", before, "-1", flip)...)
	stmts = append(stmts, filterContrib("catalog_filter_tally_delta", src, "a.", after, "1", flip)...)
	stmts = append(stmts, "UPDATE catalog_show_air_proof SET witnesses=witnesses+("+dw+"), children=children+("+sign+") WHERE show_key="+c+"show_key AND "+airChildSQL(c)+" AND "+ready)
	return joinStatements(stmts)
}

func sqliteFilterTitle(a, sign string) string {
	return joinStatements(filterContrib("catalog_filter_tally_delta", "", a, airedBitLookup(a), sign, tallyMemberSQL(a)+" AND "+sqliteFilterReady(a+"key")))
}

func sqliteFilterProofRow(a string) string {
	return "INSERT INTO catalog_show_air_proof(show_key,witnesses,children) SELECT " + a + "key,0,0 WHERE " + a + "type='show' AND " + sqliteFilterReady(a+"key") + " ON CONFLICT(show_key) DO NOTHING;"
}

// filterJoins are the join tables a member's facets come from.
var filterJoins = []struct {
	table, short, col, facet string
	unairedOnly, skipEmpty   bool
}{
	{"catalog_genres", "genre", "genre", "genre", true, true},
	{"catalog_countries", "country", "country", "country", true, true},
	{"catalog_studios", "studio", "studio", "studio", true, true},
	{"catalog_owner_tags", "tag", "tag", "tag", false, false},
}

// filterJoinRows adds sign for each join row x (a trigger row "NEW."/"OLD."
// or a transition table alias) of a counted member.
func filterJoinRows(x, from, col, facet, bit, ready, sign string, unairedOnly, skipEmpty bool) string {
	aired, group := "("+bit+")", "1,3,4,5"
	cond := tallyMemberSQL("t.") + " AND " + ready
	if unairedOnly {
		aired, group = "0", "1,3,4"
		cond += " AND t.type='show' AND (" + bit + ")=0"
	}
	if skipEmpty {
		cond += " AND " + x + col + "<>''"
	}
	q := "INSERT INTO catalog_filter_tally_delta(type,facet,value,rating_rank,aired,d) SELECT t.type,'" + facet + "'," + x + col + ",t.content_rating_rank," + aired + ","
	if from == "" {
		return q + sign + " FROM catalog_titles t WHERE t.key=" + x + "key AND " + cond + ";"
	}
	return q + "SUM(" + sign + ") FROM " + from + " JOIN catalog_titles t ON t.key=" + x + "key LEFT JOIN catalog_show_air_proof p ON p.show_key=t.key WHERE " + cond + " GROUP BY " + group + ";"
}

// filterTitleColumns are the title columns a member's contributions or a
// series' proof read.
const filterTitleColumns = "key,type,browsable,adult,released_ts,release_epoch,content_rating_rank,content_rating,language,year,sort_title,manual_type,last_air_ts,leaf_count,show_key,season"

func filterTitleChanged() string {
	member := `OLD.key IS NOT NEW.key OR OLD.type IS NOT NEW.type OR OLD.browsable IS NOT NEW.browsable OR OLD.adult IS NOT NEW.adult OR OLD.release_known IS NOT NEW.release_known OR OLD.content_rating_rank IS NOT NEW.content_rating_rank OR OLD.content_rating IS NOT NEW.content_rating OR OLD.language IS NOT NEW.language OR OLD.year IS NOT NEW.year OR (` + jumpBucketSQL("OLD.") + `) IS NOT (` + jumpBucketSQL("NEW.") + `) OR OLD.manual_type IS NOT NEW.manual_type OR (OLD.last_air_ts<>0) IS NOT (NEW.last_air_ts<>0) OR (OLD.leaf_count>0) IS NOT (NEW.leaf_count>0)`
	child := `(` + airChildSQL("OLD.") + `) IS NOT (` + airChildSQL("NEW.") + `) OR (` + airWitnessSQL("OLD.") + `) IS NOT (` + airWitnessSQL("NEW.") + `) OR ((` + airChildSQL("OLD.") + `) AND OLD.show_key IS NOT NEW.show_key)`
	return member + " OR " + child
}

const filterTallySchema = `CREATE TABLE catalog_filter_tally(type TEXT NOT NULL, facet TEXT NOT NULL, value TEXT NOT NULL, rating_rank BIGINT NOT NULL, aired BIGINT NOT NULL, n BIGINT NOT NULL, PRIMARY KEY(type,facet,value,rating_rank,aired));
CREATE TABLE catalog_show_air_proof(show_key BIGINT PRIMARY KEY, witnesses BIGINT NOT NULL, children BIGINT NOT NULL);
CREATE TABLE catalog_filter_tally_progress(id BIGINT PRIMARY KEY CHECK (id=1), upto BIGINT NOT NULL, done BIGINT NOT NULL);
CREATE TABLE catalog_filter_tally_pending(tx BIGINT NOT NULL, show_key BIGINT NOT NULL, witnesses BIGINT NOT NULL, children BIGINT NOT NULL, PRIMARY KEY(tx,show_key));
INSERT INTO catalog_filter_tally_progress(id,upto,done) SELECT 1,` + filterTallyStart + `,CASE WHEN EXISTS (SELECT 1 FROM catalog_titles) THEN 0 ELSE 1 END;
`

func sqliteFilterTallyMigration() string {
	var b strings.Builder
	b.WriteString(filterTallySchema)
	b.WriteString(`CREATE TABLE catalog_filter_tally_delta(id INTEGER PRIMARY KEY, type TEXT NOT NULL, facet TEXT NOT NULL, value TEXT NOT NULL, rating_rank INTEGER NOT NULL, aired INTEGER NOT NULL, d INTEGER NOT NULL);
CREATE INDEX catalog_filter_tally_delta_dims ON catalog_filter_tally_delta(type,facet,value,rating_rank,aired);
`)
	b.WriteString("CREATE TRIGGER catalog_filter_tally_title_insert AFTER INSERT ON catalog_titles BEGIN\n " +
		sqliteFilterProofRow("NEW.") + "\n " + sqliteFilterTitle("NEW.", "1") + "\n " + sqliteFilterChild("NEW.", "1") + "\nEND;\n")
	b.WriteString("CREATE TRIGGER catalog_filter_tally_title_delete AFTER DELETE ON catalog_titles BEGIN\n " +
		sqliteFilterTitle("OLD.", "-1") + "\n " + sqliteFilterChild("OLD.", "-1") + "\nEND;\n")
	b.WriteString("CREATE TRIGGER catalog_filter_tally_title_update AFTER UPDATE OF " + filterTitleColumns + " ON catalog_titles\nWHEN " + filterTitleChanged() + " BEGIN\n " +
		sqliteFilterTitle("OLD.", "-1") + "\n " + sqliteFilterChild("OLD.", "-1") + "\n " + sqliteFilterProofRow("NEW.") + "\n " +
		sqliteFilterChild("NEW.", "1") + "\n " + sqliteFilterTitle("NEW.", "1") + "\nEND;\n")
	for _, j := range filterJoins {
		rows := func(x, sign string) string {
			return filterJoinRows(x, "", j.col, j.facet, airedBitLookup("t."), sqliteFilterReady("t.key"), sign, j.unairedOnly, j.skipEmpty)
		}
		name := "catalog_filter_tally_" + j.short
		b.WriteString("CREATE TRIGGER " + name + "_insert AFTER INSERT ON " + j.table + " BEGIN " + rows("NEW.", "1") + " END;\n")
		b.WriteString("CREATE TRIGGER " + name + "_delete AFTER DELETE ON " + j.table + " BEGIN " + rows("OLD.", "-1") + " END;\n")
		b.WriteString("CREATE TRIGGER " + name + "_update AFTER UPDATE ON " + j.table + " WHEN OLD.key IS NOT NEW.key OR OLD." + j.col + " IS NOT NEW." + j.col +
			" BEGIN " + rows("OLD.", "-1") + " " + rows("NEW.", "1") + " END;\n")
	}
	return b.String()
}

func postgresFilterTallyMigration() string {
	var b strings.Builder
	// Old-version writers keep running while this commits; their writes
	// either finish before it (and the backfill reads them) or start after
	// it (and these triggers count them).
	b.WriteString(filterTallySchema)
	b.WriteString(`CREATE TABLE catalog_filter_tally_delta(id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY, type TEXT NOT NULL, facet TEXT NOT NULL, value TEXT NOT NULL, rating_rank BIGINT NOT NULL, aired BIGINT NOT NULL, d BIGINT NOT NULL);
CREATE INDEX catalog_filter_tally_delta_dims ON catalog_filter_tally_delta(type,facet,value,rating_rank,aired);
`)
	// The highest counted key. While the backfill runs, a writer shares its
	// lock, so a chunk never reads a title a writer has changed but not yet
	// counted, nor commits a cursor a writer read before it moved.
	b.WriteString(`CREATE FUNCTION catalog_filter_tally_upto() RETURNS BIGINT LANGUAGE plpgsql AS $$
DECLARE ft_upto BIGINT; ft_done BIGINT;
BEGIN
 SELECT p.upto, p.done INTO ft_upto, ft_done FROM catalog_filter_tally_progress p WHERE p.id=1;
 IF ft_done=1 THEN RETURN 9223372036854775807; END IF;
 PERFORM pg_advisory_xact_lock_shared(` + filterTallyLock + `);
 SELECT p.upto, p.done INTO ft_upto, ft_done FROM catalog_filter_tally_progress p WHERE p.id=1;
 IF ft_done=1 THEN RETURN 9223372036854775807; END IF;
 RETURN COALESCE(ft_upto, ` + filterTallyStart + `);
END $$;
`)
	// Move each series' counts, noting first the counts the tally used for
	// it (the proof rows are locked, so they are the latest), and settle the
	// flips once the statement's row triggers have all run. A join-table
	// writer holds a share lock on the proof row while it reads the bit, so
	// a flip and that writer serialize.
	b.WriteString(`CREATE FUNCTION catalog_filter_tally_children(ft_shows BIGINT[], ft_witnesses BIGINT[], ft_children BIGINT[]) RETURNS void LANGUAGE plpgsql AS $$
DECLARE s_key BIGINT[]; s_w BIGINT[]; s_c BIGINT[];
BEGIN
 SELECT array_agg(g.s ORDER BY g.s), array_agg(g.w ORDER BY g.s), array_agg(g.c ORDER BY g.s) INTO s_key, s_w, s_c
  FROM (SELECT x.s, CAST(SUM(x.w) AS BIGINT) AS w, CAST(SUM(x.c) AS BIGINT) AS c FROM unnest(ft_shows, ft_witnesses, ft_children) AS x(s,w,c)
   GROUP BY x.s HAVING SUM(x.w)<>0 OR SUM(x.c)<>0) g;
 IF s_key IS NULL THEN RETURN; END IF;
 INSERT INTO catalog_show_air_proof(show_key,witnesses,children) SELECT k.s,0,0 FROM unnest(s_key) AS k(s) ORDER BY k.s ON CONFLICT(show_key) DO NOTHING;
 PERFORM 1 FROM catalog_show_air_proof WHERE show_key=ANY(s_key) ORDER BY show_key FOR UPDATE;
 INSERT INTO catalog_filter_tally_pending(tx,show_key,witnesses,children)
  SELECT txid_current(), ap.show_key, ap.witnesses, ap.children FROM catalog_show_air_proof ap WHERE ap.show_key=ANY(s_key)
  ON CONFLICT(tx,show_key) DO NOTHING;
 UPDATE catalog_show_air_proof ap SET witnesses=ap.witnesses+d.w, children=ap.children+d.c FROM unnest(s_key,s_w,s_c) AS d(s,w,c) WHERE ap.show_key=d.s;
END $$;
`)
	before, after := airedBitSQL("a.", "f.ow", "f.oc"), airedBitSQL("a.", "f.nw", "f.nc")
	flipSrc := "unnest(f_key,f_ow,f_oc,f_nw,f_nc) AS f(show_key,ow,oc,nw,nc) JOIN catalog_titles a ON a.key=f.show_key"
	flipWhere := tallyMemberSQL("a.") + " AND (" + before + ")<>(" + after + ")"
	flips := append(filterContrib("catalog_filter_tally_delta", flipSrc, "a.", before, "-1", flipWhere),
		filterContrib("catalog_filter_tally_delta", flipSrc, "a.", after, "1", flipWhere)...)
	b.WriteString(`CREATE FUNCTION catalog_filter_tally_settle() RETURNS void LANGUAGE plpgsql AS $$
DECLARE f_key BIGINT[]; f_ow BIGINT[]; f_oc BIGINT[]; f_nw BIGINT[]; f_nc BIGINT[];
BEGIN
 WITH d AS (DELETE FROM catalog_filter_tally_pending q WHERE q.tx=txid_current() RETURNING q.show_key, q.witnesses, q.children)
 SELECT array_agg(d.show_key), array_agg(d.witnesses), array_agg(d.children), array_agg(ap.witnesses), array_agg(ap.children)
  INTO f_key, f_ow, f_oc, f_nw, f_nc
  FROM d JOIN catalog_show_air_proof ap ON ap.show_key=d.show_key
  WHERE (d.witnesses>0) <> (ap.witnesses>0) OR (d.children=0) <> (ap.children=0);
 IF f_key IS NULL THEN RETURN; END IF;
 ` + joinStatements(flips) + `
END $$;
CREATE FUNCTION catalog_filter_tally_titles_settled() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 PERFORM catalog_filter_tally_settle();
 RETURN NULL;
END $$;
`)
	childArrays := func(rel string) string {
		return `SELECT array_agg(x.show_key), array_agg(CAST(CASE WHEN ` + airWitnessSQL("x.") + ` THEN SIGN ELSE 0 END AS BIGINT)), array_agg(CAST(SIGN AS BIGINT))
  INTO c_keys, c_w, c_c FROM ` + rel + ` x WHERE ` + airChildSQL("x.") + ` AND x.show_key<=ft_upto;
 IF c_keys IS NOT NULL THEN PERFORM catalog_filter_tally_children(c_keys, c_w, c_c); END IF;`
	}
	memberSrc := func(rel string) string {
		return rel + " a LEFT JOIN catalog_show_air_proof p ON p.show_key=a.key LEFT JOIN catalog_filter_tally_pending q ON q.tx=txid_current() AND q.show_key=a.key"
	}
	memberBit := airedBitSQL("a.", "COALESCE(q.witnesses,p.witnesses,0)", "COALESCE(q.children,p.children,0)")
	memberWhere := tallyMemberSQL("a.") + " AND a.key<=ft_upto"
	added := filterContrib("catalog_filter_tally_delta", memberSrc("n"), "a.", memberBit, "1", memberWhere)
	removed := filterContrib("catalog_filter_tally_delta", memberSrc("o"), "a.", memberBit, "-1", memberWhere)
	b.WriteString(`CREATE FUNCTION catalog_filter_tally_titles_added() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE ft_upto BIGINT; c_keys BIGINT[]; c_w BIGINT[]; c_c BIGINT[];
BEGIN
 ft_upto := catalog_filter_tally_upto();
 INSERT INTO catalog_show_air_proof(show_key,witnesses,children) SELECT n.key,0,0 FROM n WHERE n.type='show' AND n.key<=ft_upto ORDER BY n.key ON CONFLICT(show_key) DO NOTHING;
 PERFORM 1 FROM catalog_show_air_proof WHERE show_key IN (SELECT n.key FROM n WHERE n.type='show' AND n.key<=ft_upto) ORDER BY show_key FOR SHARE;
 ` + joinStatements(added) + `
 ` + strings.ReplaceAll(childArrays("n"), "SIGN", "1") + `
 PERFORM catalog_filter_tally_settle();
 RETURN NULL;
END $$;
CREATE FUNCTION catalog_filter_tally_titles_removed() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE ft_upto BIGINT; c_keys BIGINT[]; c_w BIGINT[]; c_c BIGINT[];
BEGIN
 ft_upto := catalog_filter_tally_upto();
 PERFORM 1 FROM catalog_show_air_proof WHERE show_key IN (SELECT o.key FROM o WHERE o.type='show' AND o.key<=ft_upto) ORDER BY show_key FOR SHARE;
 ` + joinStatements(removed) + `
 ` + strings.ReplaceAll(childArrays("o"), "SIGN", "-1") + `
 PERFORM catalog_filter_tally_settle();
 RETURN NULL;
END $$;
`)
	rowDelta := func(c, sign string) string {
		return "CASE WHEN " + airChildSQL(c) + " AND " + c + "show_key<=ft_upto THEN " + sign + " ELSE 0 END"
	}
	rowWitness := func(c, sign string) string {
		return "CASE WHEN " + airWitnessSQL(c) + " AND " + c + "show_key<=ft_upto THEN " + sign + " ELSE 0 END"
	}
	oldRow := filterContrib("catalog_filter_tally_delta", "", "OLD.", pgAiredBitLookup("OLD."), "-1", tallyMemberSQL("OLD.")+" AND OLD.key<=ft_upto")
	newRow := filterContrib("catalog_filter_tally_delta", "", "NEW.", pgAiredBitLookup("NEW."), "1", tallyMemberSQL("NEW.")+" AND NEW.key<=ft_upto")
	b.WriteString(`CREATE FUNCTION catalog_filter_tally_title_changed() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE ft_upto BIGINT;
BEGIN
 ft_upto := catalog_filter_tally_upto();
 IF OLD.type='show' AND OLD.key<=ft_upto THEN PERFORM 1 FROM catalog_show_air_proof WHERE show_key=OLD.key FOR SHARE; END IF;
 ` + joinStatements(oldRow) + `
 IF (` + airChildSQL("OLD.") + `) OR (` + airChildSQL("NEW.") + `) THEN
  PERFORM catalog_filter_tally_children(ARRAY[OLD.show_key, NEW.show_key],
   ARRAY[` + rowWitness("OLD.", "-1") + `, ` + rowWitness("NEW.", "1") + `]::BIGINT[],
   ARRAY[` + rowDelta("OLD.", "-1") + `, ` + rowDelta("NEW.", "1") + `]::BIGINT[]);
 END IF;
 IF NEW.type='show' AND NEW.key<=ft_upto THEN
  INSERT INTO catalog_show_air_proof(show_key,witnesses,children) VALUES(NEW.key,0,0) ON CONFLICT(show_key) DO NOTHING;
  PERFORM 1 FROM catalog_show_air_proof WHERE show_key=NEW.key FOR SHARE;
 END IF;
 ` + joinStatements(newRow) + `
 RETURN NULL;
END $$;
CREATE TRIGGER catalog_filter_tally_titles_added AFTER INSERT ON catalog_titles
 REFERENCING NEW TABLE AS n FOR EACH STATEMENT EXECUTE FUNCTION catalog_filter_tally_titles_added();
CREATE TRIGGER catalog_filter_tally_titles_removed AFTER DELETE ON catalog_titles
 REFERENCING OLD TABLE AS o FOR EACH STATEMENT EXECUTE FUNCTION catalog_filter_tally_titles_removed();
CREATE TRIGGER catalog_filter_tally_title_changed AFTER UPDATE OF ` + filterTitleColumns + ` ON catalog_titles
 FOR EACH ROW WHEN (` + pgDistinct(filterTitleChanged()) + `) EXECUTE FUNCTION catalog_filter_tally_title_changed();
CREATE TRIGGER catalog_filter_tally_titles_settled AFTER UPDATE OF ` + filterTitleColumns + ` ON catalog_titles
 FOR EACH STATEMENT EXECUTE FUNCTION catalog_filter_tally_titles_settled();
`)
	for _, j := range filterJoins {
		name := "catalog_filter_tally_" + j.short
		rows := func(rel, sign string) string {
			return filterJoinRows("x.", rel+" x", j.col, j.facet, airedBitJoined("t.", "p."), "t.key<=ft_upto", sign, j.unairedOnly, j.skipEmpty)
		}
		// As the browse tally's genre trigger: wait for a title write in
		// flight and read the committed row, and hold the proof rows so a
		// series' bit cannot flip under this write.
		lock := func(rel string) string {
			return `PERFORM 1 FROM catalog_titles WHERE key IN (SELECT key FROM ` + rel + `) AND key<=ft_upto ORDER BY key FOR SHARE;
 PERFORM 1 FROM catalog_show_air_proof WHERE show_key IN (SELECT key FROM ` + rel + `) AND show_key<=ft_upto ORDER BY show_key FOR SHARE;`
		}
		fn := func(suffix, body string) string {
			return `CREATE FUNCTION ` + name + `_` + suffix + `() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE ft_upto BIGINT;
BEGIN
 ft_upto := catalog_filter_tally_upto();
 ` + body + `
 RETURN NULL;
END $$;
`
		}
		b.WriteString(fn("added", lock("n")+"\n "+rows("n", "1")))
		b.WriteString(fn("removed", lock("o")+"\n "+rows("o", "-1")))
		b.WriteString(fn("changed", lock("o")+"\n "+lock("n")+"\n "+rows("o", "-1")+"\n "+rows("n", "1")))
		b.WriteString(`CREATE TRIGGER ` + name + `_added AFTER INSERT ON ` + j.table + ` REFERENCING NEW TABLE AS n FOR EACH STATEMENT EXECUTE FUNCTION ` + name + `_added();
CREATE TRIGGER ` + name + `_removed AFTER DELETE ON ` + j.table + ` REFERENCING OLD TABLE AS o FOR EACH STATEMENT EXECUTE FUNCTION ` + name + `_removed();
CREATE TRIGGER ` + name + `_changed AFTER UPDATE ON ` + j.table + ` REFERENCING OLD TABLE AS o NEW TABLE AS n FOR EACH STATEMENT EXECUTE FUNCTION ` + name + `_changed();
`)
	}
	return b.String()
}

var filterTallyTables = []string{"catalog_filter_tally", "catalog_filter_tally_delta", "catalog_show_air_proof", "catalog_filter_tally_progress", "catalog_filter_tally_pending"}

func init() {
	store.Register("catalog", 110, sqliteFilterTallyMigration())
	store.RegisterDialect("catalog", 110, store.Postgres, postgresFilterTallyMigration())
	for _, table := range filterTallyTables {
		store.RegisterLocalTable(table)
	}
	// A logical restore is offline: count the restored titles in its
	// transaction, so the restored server starts with the tally ready.
	store.RegisterRestore("catalog_filter_tally", func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return func(ctx context.Context, tx *sql.Tx) error {
			if store.RestoreDialect(ctx) == store.Postgres {
				return store.RebuildPostgresRestoreTables(ctx, tx, filterTallyTables, filterTallyRebuild()...)
			}
			return rebuildFilterTally(ctx, tx)
		}, nil
	}, filterTallyTables...)
	store.RegisterOnlineSource(filterTallyWork, func(ctx context.Context, db *sql.DB) error {
		var done int
		err := db.QueryRowContext(ctx, `SELECT done FROM catalog_filter_tally_progress WHERE id=1`).Scan(&done)
		switch {
		case errors.Is(err, sql.ErrNoRows) || missingTable(err):
			// A database without the catalogue has nothing to count.
			return nil
		case err != nil:
			return err
		}
		if done == 0 {
			store.SubmitOnlineWork(db, filterTallyWork, filterTallyStep(store.DialectOf(db)))
		}
		return nil
	})
}

func missingTable(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no such table") || strings.Contains(msg, "does not exist")
}

// filterTallyProof counts the regular children of the series in a key
// range (or every series), and makes a proof row for every series.
func filterTallyProof(keyRange, showKeyRange string) string {
	return `INSERT INTO catalog_show_air_proof(show_key,witnesses,children)
 SELECT k, SUM(w), SUM(c) FROM (
  SELECT key AS k, 0 AS w, 0 AS c FROM catalog_titles WHERE type='show'` + keyRange + `
  UNION ALL SELECT show_key, CASE WHEN ` + airWitnessSQL("") + ` THEN 1 ELSE 0 END, 1 FROM catalog_titles WHERE ` + airChildSQL("") + showKeyRange + `
 ) x WHERE true GROUP BY k
 ON CONFLICT(show_key) DO UPDATE SET witnesses=excluded.witnesses, children=excluded.children`
}

const filterTallyMemberSource = "catalog_titles a LEFT JOIN catalog_show_air_proof p ON p.show_key=a.key"

// filterTallyRebuild counts every title from scratch and marks the tally
// ready: logical restores and offline fixture loads.
func filterTallyRebuild() []string {
	stmts := []string{
		`DELETE FROM catalog_filter_tally_delta`, `DELETE FROM catalog_filter_tally`, `DELETE FROM catalog_show_air_proof`,
		filterTallyProof("", ""),
	}
	stmts = append(stmts, filterContrib("catalog_filter_tally", filterTallyMemberSource, "a.", airedBitJoined("a.", "p."), "1", tallyMemberSQL("a."))...)
	return append(stmts, `INSERT INTO catalog_filter_tally_progress(id,upto,done) VALUES(1,9223372036854775807,1)
 ON CONFLICT(id) DO UPDATE SET upto=excluded.upto, done=1`)
}

func rebuildFilterTally(ctx context.Context, db execer) error {
	for _, q := range filterTallyRebuild() {
		if _, err := db.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	return nil
}

// resetFilterTally discards the counts and restarts the online backfill: a
// rewrite of catalog_titles that ran with the triggers aside (the tier
// swap). Reads take the live count until the backfill finishes again.
func resetFilterTally(ctx context.Context, tx *sql.Tx) error {
	for _, q := range []string{
		`DELETE FROM catalog_filter_tally_delta`, `DELETE FROM catalog_filter_tally`, `DELETE FROM catalog_show_air_proof`,
		`UPDATE catalog_filter_tally_progress SET upto=` + filterTallyStart + `, done=0 WHERE id=1`,
	} {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	return nil
}

// filterTallyStep counts one bounded key range and commits the cursor with
// it. It never waits for a writer: on PostgreSQL a writer in flight holds
// the shared lock, and the step retries after the online work's delay.
func filterTallyStep(d store.Dialect) store.OnlineStep {
	chunk := append([]string{filterTallyProof(" AND key>? AND key<=?", " AND show_key>? AND show_key<=?")},
		filterContrib("catalog_filter_tally_delta", filterTallyMemberSource, "a.", airedBitJoined("a.", "p."), "1", "a.key>? AND a.key<=? AND "+tallyMemberSQL("a."))...)
	return func(ctx context.Context, tx *sql.Tx) (bool, error) {
		if d == store.Postgres {
			var locked bool
			if err := tx.QueryRowContext(ctx, `SELECT pg_try_advisory_xact_lock(`+filterTallyLock+`)`).Scan(&locked); err != nil {
				return false, err
			}
			if !locked {
				return false, store.ErrWriteGateBusy
			}
		}
		var upto, done int64
		err := tx.QueryRowContext(ctx, `SELECT upto, done FROM catalog_filter_tally_progress WHERE id=1`).Scan(&upto, &done)
		if errors.Is(err, sql.ErrNoRows) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		if done == 1 {
			return true, nil
		}
		var hi sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT MAX(key) FROM (SELECT key FROM catalog_titles WHERE key>? ORDER BY key LIMIT ?) c`, upto, filterTallyChunk).Scan(&hi); err != nil {
			return false, err
		}
		if !hi.Valid {
			_, err := tx.ExecContext(ctx, `UPDATE catalog_filter_tally_progress SET done=1 WHERE id=1`)
			return err == nil, err
		}
		for i, q := range chunk {
			args := []any{upto, hi.Int64}
			if i == 0 {
				args = append(args, upto, hi.Int64)
			}
			if _, err := tx.ExecContext(ctx, q, args...); err != nil {
				return false, err
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE catalog_filter_tally_progress SET upto=? WHERE id=1`, hi.Int64)
		return false, err
	}
}

// filterTallyState caches the backfill's completion: once done it stays
// done (a reset comes with the Catalog's own write and clears it).
type filterTallyState struct {
	done    atomic.Bool
	recheck atomic.Int64 // unix nanoseconds of the next completion check
}

// filterTallyRecheck spaces the completion checks while the backfill runs.
const filterTallyRecheck = 5 * time.Second

// filterTallyReady reports whether catalog_filter_tally counts every title.
// Before it does, reads take the exact live count. One caller at a time
// checks; the others take the live count meanwhile.
func (c *Catalog) filterTallyReady(ctx context.Context) bool {
	st := &c.filterTally
	if st.done.Load() {
		return true
	}
	now := time.Now().UnixNano()
	next := st.recheck.Load()
	if now < next || !st.recheck.CompareAndSwap(next, now+int64(filterTallyRecheck)) {
		return false
	}
	var done int64
	if err := c.db.QueryRowContext(ctx, `SELECT done FROM catalog_filter_tally_progress WHERE id=1`).Scan(&done); err != nil {
		return false
	}
	if done == 1 {
		st.done.Store(true)
		return true
	}
	store.SubmitOnlineWork(c.db, filterTallyWork, filterTallyStep(store.DialectOf(c.db)))
	return false
}

// restartFilterTally follows resetFilterTally's commit.
func (c *Catalog) restartFilterTally() {
	c.filterTally.done.Store(false)
	c.filterTally.recheck.Store(0)
	store.SubmitOnlineWork(c.db, filterTallyWork, filterTallyStep(store.DialectOf(c.db)))
}

// facetTallyShape is tallyShape for a facet read, which also admits the
// listings that hide series not aired yet once catalog_filter_tally is
// ready: their counts subtract its unaired series.
func (c *Catalog) facetTallyShape(ctx context.Context, f core.Filter) (tallyShape, bool) {
	if !f.GateShowAired || f.Type == core.TypeMovie {
		return c.tallyShape(f)
	}
	if f.ShowGateCutoff == 0 {
		// showGateSQL adds nothing without a cutoff.
		g := f
		g.GateShowAired = false
		return c.tallyShape(g)
	}
	if !c.filterTallyReady(ctx) {
		return tallyShape{}, false
	}
	g := f
	g.GateShowAired = false
	s, ok := c.tallyShape(g)
	s.aired = ok
	return s, ok
}

// airedUnsettled is the series whose gate can disagree with their aired
// bit: premiered inside the evidence window, or with a last air date or a
// witness release in the last hour or still to come. Each is an index
// range over recent and coming releases.
func (c *Catalog) airedUnsettled(f core.Filter) (string, []any) {
	now := c.now().Unix()
	settled := min(gateNowTS(f, now), now) - int64(time.Hour/time.Second)
	return `SELECT key FROM catalog_titles WHERE type='show' AND released_ts>?
 UNION ALL SELECT key FROM catalog_titles WHERE type='show' AND adult=0 AND last_air_ts<>0 AND last_air_ts>?
 UNION ALL SELECT show_key FROM catalog_titles WHERE type='episode' AND release_known=1 AND released_ts>? AND season>0 AND show_key<>0 AND adult=0
 UNION ALL SELECT show_key FROM catalog_titles WHERE type='season' AND release_known=1 AND released_ts>? AND season>0 AND show_key<>0 AND adult=0`,
		[]any{f.ShowGateCutoff, settled, settled, settled}
}
