package app

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/networkindex"
	"github.com/braedonsaunders/ether/internal/store"
)

// The networks hold copies of a series' popularity that are left while they are near
// enough. A small move writes none. And whatever a library's rule asks for, at least, at
// most, between or alone, alone or beside another condition, saved before, saved since or
// only tried out: a network has exactly the series whose own popularity fits.
func TestRulesOnPopularityAreExactWhileTheNetworksCopyRests(t *testing.T) {
	ctx, db := t.Context(), store.OpenTest(t)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	cat, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cat.Close)
	const saved = `[{"action":"show","mediaType":"show","match":"all","rules":[{"field":"popularity","op":"gte","value":5},{"field":"votes","op":"gte","value":1}]}]`
	exec(`INSERT INTO libraries(id,key,name,source,media_type,rules,visibility_default,created_at,updated_at) VALUES(1234,'fixture','Fixture','custom','show',?,'hide',1,1)`, saved)
	r := rand.New(rand.NewPCG(26, 12))
	const series = 120
	popularity, genre := make([]float64, series), make([]bool, series)
	names := make([]string, series)
	for i := range series {
		key := core.ShowKey(int64(i + 1))
		popularity[i] = []float64{0, r.Float64() * 3, r.Float64() * 12, 5 + r.Float64()*60}[r.IntN(4)]
		names[i] = fmt.Sprint("network ", i)
		exec(`INSERT INTO catalog_titles(key,type,title,sort_title,browsable,detail,released_ts,content_rating_rank,rating,popularity,vote_count) VALUES(?,'show','Fixture','Fixture',1,1,100,1,5,?,10)`, key, popularity[i])
		exec(`INSERT INTO catalog_studios(key,studio) VALUES(?,?),(?,'all of them')`, key, names[i], key)
		if genre[i] = r.IntN(5) == 0; genre[i] {
			exec(`INSERT INTO catalog_genres(key,genre) VALUES(?,'Drama')`, key)
		}
	}
	type rule struct {
		match string
		rules []string
		fits  func(i int) bool
	}
	number := func(v float64) string { b, _ := json.Marshal(v); return string(b) }
	at := func(op, value string) string {
		return fmt.Sprintf(`{"field":"popularity","op":%q,"value":%s}`, op, value)
	}
	rules := func() []rule {
		one := popularity[r.IntN(series)] // where a comparison is decided by the last digit
		limits := []float64{5, 1, 10, 0.4 + r.Float64()*30}
		if one > 0 {
			limits = append(limits, one)
		}
		var out []rule
		for _, x := range limits {
			out = append(out,
				rule{"all", []string{at("gte", number(x))}, func(i int) bool { return popularity[i] > 0 && popularity[i] >= x }},
				rule{"all", []string{at("lte", number(x))}, func(i int) bool { return popularity[i] > 0 && popularity[i] <= x }},
				rule{"all", []string{at("between", "["+number(x)+","+number(x*1.5)+"]")}, func(i int) bool { return popularity[i] > 0 && popularity[i] >= x && popularity[i] <= x*1.5 }},
				rule{"any", []string{at("gte", number(x)), `{"field":"genre","op":"is","value":"Drama"}`}, func(i int) bool { return popularity[i] > 0 && popularity[i] >= x || genre[i] }},
				rule{"all", []string{at("gte", number(x)), `{"field":"genre","op":"is","value":"Drama"}`}, func(i int) bool { return popularity[i] > 0 && popularity[i] >= x && genre[i] }})
		}
		return append(out,
			rule{"all", []string{`{"field":"popularity","op":"known"}`}, func(i int) bool { return popularity[i] > 0 }},
			rule{"all", []string{`{"field":"popularity","op":"unknown"}`}, func(i int) bool { return popularity[i] <= 0 }})
	}
	check := func(when string) {
		t.Helper()
		for _, rule := range rules() {
			var conditions []core.CollectionRule
			for _, raw := range rule.rules {
				var c core.CollectionRule
				if err := json.Unmarshal([]byte(raw), &c); err != nil {
					t.Fatal(err)
				}
				conditions = append(conditions, c)
			}
			filter := core.Filter{Type: core.TypeShow, LocalOnly: true, ExtraFallback: "hide", ExtraRules: []core.LibraryExclusion{{Action: "show", MediaType: "show", Match: rule.match, Rules: conditions}}}
			found, err := cat.HomeNetworkPresence(ctx, []core.Filter{filter}, names)
			if err != nil {
				t.Fatal(err)
			}
			page, err := cat.HomeNetworkFacet(ctx, filter, "All of Them", series)
			if err != nil {
				t.Fatal(err)
			}
			// The page is in the order of the titles' own popularities.
			for i := 1; i < len(page); i++ {
				if a, b := page[i-1], page[i]; a.Popularity < b.Popularity || a.Popularity == b.Popularity && a.Key > b.Key {
					t.Errorf("%s: %s: %v of %v stands before %v of %v", when, strings.Join(rule.rules, " "+rule.match+" "), a.Key, a.Popularity, b.Key, b.Popularity)
					break
				}
			}
			for i := range series {
				key := core.ShowKey(int64(i + 1))
				onPage := slices.ContainsFunc(page, func(title core.Title) bool { return title.Key == key })
				if want := rule.fits(i); found[names[i]] != 0 != want || onPage != want {
					t.Fatalf("%s: %s: a series of %v: its network is there %t, it is on the page %t, want %t", when, strings.Join(rule.rules, " "+rule.match+" "), popularity[i], found[names[i]] != 0, onPage, want)
				}
			}
		}
	}
	set := func(i int, p float64) {
		popularity[i] = p
		exec(`UPDATE catalog_titles SET popularity=? WHERE key=?`, p, core.ShowKey(int64(i+1)))
	}
	check("at first")

	// A few of the same popularity.
	for i := 1; i < 9; i++ {
		set(i, 12.5)
	}
	check("with ties")
	var facts int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM network_index_rule_facts WHERE field='popularity'`).Scan(&facts); err != nil || facts != 0 {
		t.Errorf("%d popularities stand among the facts, %v", facts, err)
	}
	exec(`INSERT INTO network_index_rule_facts(field,scope,studio,eligible,rating_rank,number,text_value,key) SELECT 'popularity',scope,studio,eligible,rating_rank,99,'',key FROM network_index_members`)
	check("beside a beta's old facts")
	if n, err := networkindex.PruneFacts(ctx, db); err != nil || n < series {
		t.Errorf("%d old facts taken away, %v", n, err)
	}

	exec(`CREATE TABLE test_writes (name TEXT NOT NULL)`)
	for _, table := range []string{"network_index_rule_facts", "network_index_members"} {
		if store.DialectOf(db) == store.Postgres {
			exec(`CREATE FUNCTION test_` + table + `() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN INSERT INTO test_writes VALUES('` + table + `'); RETURN NULL; END $$`)
			exec(`CREATE TRIGGER test_` + table + ` AFTER INSERT OR DELETE OR UPDATE ON ` + table + ` FOR EACH ROW EXECUTE FUNCTION test_` + table + `()`)
			continue
		}
		for _, event := range []string{"INSERT", "DELETE", "UPDATE"} {
			exec(`CREATE TRIGGER test_` + table + `_` + event + ` AFTER ` + event + ` ON ` + table + ` BEGIN INSERT INTO test_writes VALUES('` + table + `'); END`)
		}
	}
	written := func() (n int) {
		t.Helper()
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM test_writes`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		exec(`DELETE FROM test_writes`)
		return n
	}
	for i := range series {
		if popularity[i] > 0 {
			set(i, popularity[i]*(1.01+0.05*r.Float64()))
		}
	}
	// Each has two memberships. One day in thirty is a
	// title's own.
	if n := written(); n > series/4*2 {
		t.Errorf("%d writes for %d series that moved by a few hundredths", n, series)
	}
	check("after a small move")

	for round := range 12 {
		for i := range series {
			switch r.IntN(6) {
			case 0:
				set(i, popularity[i]*(0.55+r.Float64())) // up to 45 % down and 55 % up
			case 1:
				set(i, popularity[i]*(0.72+0.56*r.Float64()))
			case 2:
				set(i, max(0, popularity[i]+4*r.Float64()-2))
			case 3:
				set(i, max(0, popularity[i]+1.2*r.Float64()-0.6))
			case 4:
				if r.IntN(8) == 0 {
					set(i, 0)
				}
			}
		}
		if round == 5 { // through a batch of whole titles, as a sync writes them
			var titles []core.Title
			for i := range series {
				key := core.ShowKey(int64(i + 1))
				title, err := cat.Get(ctx, key)
				if err != nil {
					t.Fatal(err)
				}
				popularity[i] *= 0.7 + 0.6*r.Float64()
				title.Popularity = popularity[i]
				titles = append(titles, *title)
			}
			if err := cat.UpsertDetailedTitles(ctx, titles); err != nil {
				t.Fatal(err)
			}
		}
		if round == 8 { // a rule saved while copies rest
			exec(`UPDATE libraries SET rules=? WHERE id=1234`, strings.Replace(saved, `"value":5`, `"value":2.5`, 1))
		}
		check(fmt.Sprint("round ", round))
	}

	// A small network whose series all lie below ten still begins with its best known one.
	for i := range series {
		set(i, 0.5+2*r.Float64())
	}
	set(7, 9)
	for i := range series {
		if i != 7 {
			set(i, popularity[i]+1.9*r.Float64())
		}
	}
	page, err := cat.HomeNetworkFacet(ctx, core.Filter{Type: core.TypeShow, LocalOnly: true}, "All of Them", 3)
	if err != nil || len(page) != 3 || page[0].Key != core.ShowKey(8) {
		t.Errorf("the best known series isn't the first of its network: %v, %v", page, err)
	}
}
