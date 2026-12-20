package catalog

import (
	"strconv"
	"strings"
)

// renderPostgresPostingRanks reads what renderRankedPostingRanks reads, row
// for row, in a statement that does not grow with the query: its text
// depends only on the media types and the viewer's rules.
//
// PostgreSQL plans every execution of a statement with parameters again
// (a generic plan cannot know a page's gram, and costs more), and planning
// grows with the statement: one subquery per arm and per tier took 13 to 16
// ms to plan on an idle server (75 to 150 ms on a loaded one) for a 1 ms
// read. Here the arms are rows of parameter arrays,
// and one LATERAL read of each shape (the whole list, the walk of its
// tiers) runs once per arm row. A franchise list is a list of its members'
// postings (projectStoredPostingsOf), read the same way. Each arm's filter is data too
// (storedArmFilter), so neither the terms of a query nor its corrections
// add to the statement. Each read is a subquery the planner cannot pull up
// (LIMIT, or OFFSET 0), so every arm row drives its own index range: pulled
// up, a whole-list read joins the arm rows to the posting table instead.
func (c *Catalog) renderPostgresPostingRanks(arms []storedPostingArm, visible string, visibleArgs []any, prefix int, count bool) storedLexemeRankSource {
	type block struct {
		kinds string
		arms  []storedPostingArm
	}
	var blocks []*block
	for _, arm := range arms {
		var into *block
		for _, b := range blocks {
			if b.kinds == arm.kinds {
				into = b
				break
			}
		}
		if into == nil {
			into = &block{kinds: arm.kinds}
			blocks = append(blocks, into)
		}
		into.arms = append(into.arms, arm)
	}
	var chunks []string
	var args []any
	for _, b := range blocks {
		sql, bind := c.renderPostgresPostingBlock(b.arms, b.kinds, visible, visibleArgs, prefix, count)
		chunks = append(chunks, sql)
		args = append(args, bind...)
	}
	if len(chunks) == 0 {
		return storedLexemeRankSource{}
	}
	return storedLexemeRankSource{sql: strings.Join(chunks, " UNION ALL "), args: args}
}

// postgresPostingArms is the arms of one block as parameter arrays, and the
// terms filters they name (by number, from 1) as rows of their own.
type postgresPostingArms struct {
	lo, hi, driver, words, notGram, infix             []string
	strict, ranged, name, base, tier, coverage, tiers []int64
	yearOp, year, terms, probe                        []int64
	termFilter, termIndex                             []int64
	rangeFilter, rangeTerm                            []int64
	rangeLo, rangeHi                                  []string
	probeFilter, probeTerm, needleFilter, needleTerm  []int64
	needle                                            []string
}

func newPostgresPostingArms(arms []storedPostingArm) *postgresPostingArms {
	a := &postgresPostingArms{}
	filters := map[*storedTermsFilter]int64{}
	for _, arm := range arms {
		lo, hi, strict, ranged := arm.gram, storedExactGramEnd(arm.gram), int64(0), int64(0)
		if arm.gramEnd != "" {
			hi, ranged = arm.gramEnd, 1
			if arm.gramStrict {
				strict = 1
			}
		}
		var tiers int64
		driver := storedPostingDriver(arm)
		if driver != "" {
			for _, tier := range storedPostingTiers(driver) {
				tiers |= 1 << tier
			}
		}
		coverage := int64(0)
		if arm.coverage {
			coverage = 1
		}
		f := arm.filter
		var terms, probe int64
		if f.terms != nil {
			id, ok := filters[f.terms]
			if !ok {
				id = int64(len(filters) + 1)
				filters[f.terms] = id
				for term := range f.terms.terms {
					a.termFilter = append(a.termFilter, id)
					a.termIndex = append(a.termIndex, int64(term))
				}
				for _, r := range f.terms.ranges {
					a.rangeFilter = append(a.rangeFilter, id)
					a.rangeTerm = append(a.rangeTerm, int64(r.term))
					a.rangeLo = append(a.rangeLo, r.lo)
					a.rangeHi = append(a.rangeHi, r.hi)
				}
				seen := map[int]bool{}
				for _, n := range f.terms.needles {
					if !seen[n.term] {
						seen[n.term] = true
						a.probeFilter = append(a.probeFilter, id)
						a.probeTerm = append(a.probeTerm, int64(n.term))
					}
					a.needleFilter = append(a.needleFilter, id)
					a.needleTerm = append(a.needleTerm, int64(n.term))
					a.needle = append(a.needle, n.needle)
				}
			}
			terms = id
			if f.terms.probe {
				probe = 1
			}
		}
		a.lo, a.hi, a.strict, a.ranged = append(a.lo, lo), append(a.hi, hi), append(a.strict, strict), append(a.ranged, ranged)
		a.name = append(a.name, int64(arm.nameRank))
		a.base = append(a.base, int64(storedPostingBase[min(arm.tier, len(storedPostingBase)-1)]))
		a.tier = append(a.tier, int64(arm.tier))
		a.coverage = append(a.coverage, coverage)
		a.driver, a.tiers = append(a.driver, driver), append(a.tiers, tiers)
		a.words, a.notGram, a.infix = append(a.words, f.words), append(a.notGram, f.notGram), append(a.infix, f.infix)
		a.yearOp, a.year = append(a.yearOp, int64(f.yearOp)), append(a.year, int64(f.year))
		a.terms, a.probe = append(a.terms, terms), append(a.probe, probe)
	}
	return a
}

// from is the arm rows.
func (a *postgresPostingArms) from() (string, []any) {
	return `unnest(?::text[],?::text[],?::bigint[],?::bigint[],?::bigint[],?::bigint[],?::bigint[],?::bigint[],?::text[],?::bigint[],` +
			`?::text[],?::bigint[],?::bigint[],?::text[],?::text[],?::bigint[],?::bigint[]) ` +
			`AS a(lo,hi,strict,ranged,name_rank,base,tier,coverage,driver,tiers,words,year_op,year,not_gram,infix,terms,probe)`,
		[]any{a.lo, a.hi, a.strict, a.ranged, a.name, a.base, a.tier, a.coverage, a.driver, a.tiers,
			a.words, a.yearOp, a.year, a.notGram, a.infix, a.terms, a.probe}
}

// filter is storedArmFilter.sql over the arm row a, for posting p.
func (a *postgresPostingArms) filter() (string, []any) {
	sql := `(a.infix='' OR EXISTS (SELECT 1 FROM catalog_search_lexemes n WHERE n.key=p.key AND n.field<4 AND strpos(replace(n.words,' ',''),a.infix)>0 LIMIT 1 OFFSET 0))` +
		` AND (a.words='' OR EXISTS (SELECT 1 FROM catalog_search_lexemes n WHERE n.key=p.key AND n.field<4 AND n.words=a.words LIMIT 1 OFFSET 0))` +
		` AND (a.year_op=0 OR (a.year_op=` + strconv.Itoa(storedYearEqual) + ` AND p.year=a.year) OR (a.year_op=` + strconv.Itoa(storedYearOther) + ` AND p.year<>a.year))` +
		` AND (a.not_gram='' OR NOT EXISTS (SELECT 1 FROM catalog_search_postings x WHERE x.key=p.key AND x.gram=a.not_gram LIMIT 1 OFFSET 0))` +
		// Every other term matches one of its gram ranges ...
		` AND (a.terms=0 OR (NOT EXISTS (SELECT 1 FROM unnest(?::bigint[],?::bigint[]) AS rt(f,term) WHERE rt.f=a.terms AND NOT EXISTS (` +
		`SELECT 1 FROM unnest(?::bigint[],?::bigint[],?::text[],?::text[]) AS rr(f,term,lo,hi) WHERE rr.f=a.terms AND rr.term=rt.term AND ` +
		`EXISTS (SELECT 1 FROM catalog_search_postings x WHERE x.key=p.key AND x.gram>=rr.lo AND x.gram<rr.hi LIMIT 1 OFFSET 0)))` +
		// ... and, with more than one term, one name holds them all.
		` AND (a.probe=0 OR EXISTS (SELECT 1 FROM catalog_search_lexemes n WHERE n.key=p.key AND n.field<4 AND NOT EXISTS (` +
		`SELECT 1 FROM unnest(?::bigint[],?::bigint[]) AS pt(f,term) WHERE pt.f=a.terms AND NOT EXISTS (` +
		`SELECT 1 FROM unnest(?::bigint[],?::bigint[],?::text[]) AS pn(f,term,needle) WHERE pn.f=a.terms AND pn.term=pt.term AND ` +
		`strpos(' '||n.words||' ',pn.needle)>0)) LIMIT 1 OFFSET 0))))`
	return sql, []any{a.termFilter, a.termIndex, a.rangeFilter, a.rangeTerm, a.rangeLo, a.rangeHi,
		a.probeFilter, a.probeTerm, a.needleFilter, a.needleTerm, a.needle}
}

// postgresArmGram is the arm row's gram range on alias's gram.
func postgresArmGram(alias string) string {
	return alias + ".gram>=a.lo AND " + alias + ".gram<a.hi AND (a.strict=0 OR " + alias + ".gram>a.lo)"
}

func (c *Catalog) renderPostgresPostingBlock(arms []storedPostingArm, kinds string, visible string, visibleArgs []any, prefix int, count bool) (string, []any) {
	rows := newPostgresPostingArms(arms)
	from, args := rows.from()
	tail := func(kind string) (string, []any) {
		where := []string{kind + " IN (" + kinds + ")"}
		var bind []any
		if !count && visible == "" {
			where = append(where, "t.adult=0", searchWithoutAlias("t.key"))
		}
		filter, filterArgs := rows.filter()
		where = append(where, filter)
		bind = append(bind, filterArgs...)
		if visible != "" {
			where = append(where, visible)
			bind = append(bind, visibleArgs...)
		}
		return strings.Join(where, " AND "), bind
	}
	name := "CASE WHEN a.coverage=1 THEN CASE p.tier WHEN 0 THEN 2 WHEN 1 THEN 1 ELSE 0 END ELSE a.name_rank END"
	base := "CASE WHEN a.coverage=1 THEN CASE p.tier WHEN 0 THEN 1000 WHEN 1 THEN 960 WHEN 2 THEN 840 WHEN 3 THEN 720 ELSE 570 END ELSE a.base END"
	score := "(" + base + "+p.impact)/1000.0"
	if count {
		score = "CASE WHEN a.coverage=1 THEN CASE WHEN p.tier<=2 THEN 1.0 ELSE 0.5 END WHEN a.tier<=" +
			strconv.Itoa(postingNameStart) + " THEN 1.0 ELSE 0.5 END"
	}
	// Rows are looked up per posting by key (OFFSET 0 keeps each lookup a
	// probe): the arm's gram is a parameter of the row, so the planner cannot
	// see how short its range is, and would otherwise join whole tables.
	join, key, kind := " CROSS JOIN LATERAL (SELECT * FROM catalog_titles WHERE key=p.key OFFSET 0) AS t", "t.key", "p.kind"
	if count {
		join, key = "", "p.key"
	}
	columns := "SELECT " + key + " AS key," + name + " AS name_rank," + score + " AS score"
	if count || prefix <= 0 {
		where, bind := tail(kind)
		args = append(args, bind...)
		return "SELECT r.key,r.name_rank,r.score FROM " + from + " CROSS JOIN LATERAL (" + columns +
			" FROM catalog_search_postings p" + join + " WHERE " + postgresArmGram("p") + " AND " + where + " OFFSET 0) AS r", args
	}
	// A list of at most read postings is read whole and ranked; a longer
	// one is walked tier by tier in stored rank order (the probe decides).
	read := max(storedPostingCompleteRead, prefix)
	completeWhere, completeArgs := tail(kind)
	walkWhere, walkArgs := tail(kind)
	args = append(args, read+1, read, read)
	args = append(args, completeArgs...)
	args = append(args, prefix, read)
	args = append(args, walkArgs...)
	args = append(args, prefix, prefix)
	return "SELECT r.key,r.name_rank,r.score FROM " + from +
		" CROSS JOIN LATERAL (SELECT COUNT(*) AS n FROM (SELECT 1 FROM catalog_search_postings c WHERE " + postgresArmGram("c") +
		" LIMIT ?) AS posting_probe) AS probe CROSS JOIN LATERAL (" +
		"SELECT * FROM (" + columns + " FROM (SELECT c.gram,c.key FROM catalog_search_postings c WHERE probe.n<=? AND " +
		postgresArmGram("c") + " LIMIT ?) AS posting_hits CROSS JOIN LATERAL (SELECT * FROM catalog_search_postings WHERE gram=posting_hits.gram AND key=posting_hits.key OFFSET 0) AS p" +
		join + " WHERE " + completeWhere + " GROUP BY 1,2,3 ORDER BY score DESC,key LIMIT ?) AS posting_complete" +
		" UNION ALL SELECT * FROM (SELECT w.key,w.name_rank,w.score FROM (SELECT tier FROM generate_series(0," +
		strconv.Itoa(len(storedPostingBase)-1) + ") AS tier WHERE probe.n>? AND a.driver<>'' AND (a.tiers>>tier)&1=1) AS tiers" +
		" CROSS JOIN LATERAL (" + columns + " FROM catalog_search_postings p" + join +
		" WHERE p.gram=a.driver AND p.tier=tiers.tier AND (a.ranged=0 OR EXISTS (SELECT 1 FROM catalog_search_postings x WHERE x.key=p.key AND " +
		postgresArmGram("x") + " LIMIT 1 OFFSET 0)) AND " + walkWhere +
		" ORDER BY p.impact DESC,p.key LIMIT ?) AS w ORDER BY w.score DESC,w.key LIMIT ?) AS posting_walk) AS r", args
}
