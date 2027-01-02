package app

import (
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// What Ether keeps for the networks of a series is written when it changes, and not when
// the series is saved again as it was, or only takes another place in a list.
func TestNetworksAreWrittenOnlyWhenASeriesChanges(t *testing.T) {
	ctx, db := t.Context(), store.OpenTest(t)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO libraries(id,key,name,source,media_type,rules,visibility_default,created_at,updated_at) VALUES(1234,'fixture','Fixture','custom','show',?,'hide',1,1)`,
		`[{"action":"show","mediaType":"show","match":"all","rules":[{"field":"language","op":"is","value":"en"},{"field":"country","op":"is","value":"US"}]}]`)
	cat, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cat.Close)
	cols, err := collections.New(db, cat, nil)
	if err != nil {
		t.Fatal(err)
	}
	var shows []core.Title
	for i := range 40 {
		shows = append(shows, core.Title{Key: core.ShowKey(int64(i + 1)), Type: core.TypeShow, IDs: core.IDs{TMDB: int64(i + 1)}, Title: fmt.Sprint("Show ", i), Language: "en",
			Popularity: float64(i + 1), Rating: 7, VoteCount: 100, Released: time.Unix(1_500_000_000, 0), Studios: []string{"Harbor TV"}, Countries: []string{"US"}, Genres: []string{"Drama"}})
	}
	save := func() {
		t.Helper()
		if err := cat.UpsertDetailedTitles(ctx, shows); err != nil {
			t.Fatal(err)
		}
	}
	save()
	list, err := cols.CreateSpec(ctx, core.CollectionSpec{Name: "Series", MediaType: "show", Sort: "popularity", SortDesc: true, BrowseInApps: true, Match: "all", Sources: []core.CollectionSource{{Kind: "catalog"}}})
	if err != nil {
		t.Fatal(err)
	}
	rebuild := func() {
		t.Helper()
		if _, err := cols.Rebuild(ctx, list.ID); err != nil {
			t.Fatal(err)
		}
	}
	rebuild()

	exec(`CREATE TABLE test_writes (name TEXT NOT NULL)`)
	for _, table := range []string{"network_index_rule_facts", "network_index_links", "network_index_facets"} {
		if store.DialectOf(db) == store.Postgres {
			exec(`CREATE FUNCTION test_` + table + `() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN INSERT INTO test_writes VALUES('` + table + `'); RETURN NULL; END $$`)
			exec(`CREATE TRIGGER test_` + table + ` AFTER INSERT OR DELETE OR UPDATE ON ` + table + ` FOR EACH ROW EXECUTE FUNCTION test_` + table + `()`)
			continue
		}
		for _, event := range []string{"INSERT", "DELETE", "UPDATE"} {
			exec(`CREATE TRIGGER test_` + table + `_` + event + ` AFTER ` + event + ` ON ` + table + ` BEGIN INSERT INTO test_writes VALUES('` + table + `'); END`)
		}
	}
	count := func(query string) (n int) {
		t.Helper()
		if err := db.QueryRowContext(ctx, query).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	first := func() (key int64) {
		t.Helper()
		if err := db.QueryRowContext(ctx, `SELECT key FROM collections_members ORDER BY pos LIMIT 1`).Scan(&key); err != nil {
			t.Fatal(err)
		}
		return key
	}
	facts := count(`SELECT COUNT(*) FROM network_index_rule_facts`)
	if facts == 0 || count(`SELECT COUNT(*) FROM network_index_links WHERE scope LIKE 'collection:%'`) != len(shows) {
		t.Fatalf("%d facts, and the list is not among the networks", facts)
	}
	unwritten := func(what string) {
		t.Helper()
		if n := count(`SELECT COUNT(*) FROM test_writes`); n != 0 {
			t.Errorf("%s: %d writes (%d facts)", what, n, count(`SELECT COUNT(*) FROM test_writes WHERE name='network_index_rule_facts'`))
		}
		exec(`DELETE FROM test_writes`)
	}
	save()
	unwritten("saved again unchanged")
	rebuild()
	unwritten("the list is built again unchanged")
	was := first()
	for i := range shows { // the least popular is the most popular now
		shows[i].Popularity = float64(1000 - i)
	}
	save()
	unwritten("another popularity, which no library asks for")
	rebuild()
	if first() == was {
		t.Fatal("the list is in the order it was")
	}
	unwritten("the list has another order")

	shows[0].Language = "fr"
	save()
	if n := count(`SELECT COUNT(*) FROM test_writes WHERE name='network_index_rule_facts'`); n == 0 || n > 8 {
		t.Errorf("one series has another language: %d facts written", n)
	}
	if n := count(`SELECT COUNT(*) FROM network_index_rule_facts`); n != facts {
		t.Errorf("%d facts, want %d", n, facts)
	}
}
