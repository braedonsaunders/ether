package catalog

import (
	"fmt"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestWordRangeEnd(t *testing.T) {
	for prefix, want := range map[string]string{
		"heist": "heisu", "jazz": "jb", "sci-fi": "sci-fj", "1999": "2", "9": "", "zz": "", "": "", "été": "éu", "hero ": "herp", "愛": "",
	} {
		if got := wordRangeEnd(prefix); got != want {
			t.Errorf("%q: %q, want %q", prefix, got, want)
		}
	}
}

// What begins with a word lies in its range in the orders of languages too.
func TestPostgresWordRangeInEveryOrder(t *testing.T) {
	c := newChunkTestCatalog(t)
	if store.DialectOf(c.db) != store.Postgres {
		t.Skip("PostgreSQL only")
	}
	rows, err := c.db.QueryContext(t.Context(), `SELECT collname FROM pg_collation WHERE collencoding IN (-1,pg_char_to_encoding('UTF8')) AND (collname IN ('C','C.utf8') OR collname LIKE 'en_US%' OR collname LIKE 'de_DE%' OR collname LIKE 'fr-FR-x%' OR collname LIKE 'en-US-x%' OR collname LIKE 'sv-SE-x%') AND collnamespace=(SELECT oid FROM pg_namespace WHERE nspname='pg_catalog')`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var orders []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		orders = append(orders, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for _, order := range orders {
		for _, text := range [][2]string{{"heist", "heist"}, {"heist", "heist film"}, {"heist", "heist-film"}, {"heist", "heists"}, {"space", "space travel"}, {"space", "space, final"}, {"sci-fi", "sci-fi horror"}, {"jazz", "jazz band"}, {"été", "été indien"}, {"1999", "1999 film"}} {
			var in bool
			if err := c.db.QueryRowContext(t.Context(), fmt.Sprintf(`SELECT CAST(? AS TEXT) COLLATE %q>=? AND CAST(? AS TEXT) COLLATE %q<?`, order, order), text[1], text[0], text[1], wordRangeEnd(text[0])).Scan(&in); err != nil {
				t.Fatal(order, err)
			}
			if !in {
				t.Errorf("%s: %q is outside the range of %q", order, text[1], text[0])
			}
		}
	}
	t.Log(orders)
}

// The picker of a large library finds a keyword behind the first 500 by its first word.
func TestLibraryFacetKeywordsByTheirBeginning(t *testing.T) {
	c := newChunkTestCatalog(t)
	const many = `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<5001) ` // more than are read whole
	first := int64(core.MovieKey(0))
	for _, q := range []string{
		`INSERT INTO catalog_titles(key,type,title,browsable,released_ts) SELECT CAST(? AS BIGINT)+i,'movie','Film',1,1 FROM n`,
		`INSERT INTO catalog_keywords(key,keyword) SELECT CAST(? AS BIGINT)+i,CASE WHEN i=5001 THEN 'heist film' ELSE 'a'||CAST(10000+i AS TEXT) END FROM n`,
	} {
		if _, err := c.db.ExecContext(t.Context(), many+q, first); err != nil {
			t.Fatal(err)
		}
	}
	for _, typed := range []string{"heist", "heist f", "Heist Film"} {
		found, _, err := c.libraryFacetKeywords(t.Context(), false, typed, foldPersonQueryTerm(typed), 0, 20, "t.type='movie'", nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(found) != 1 || found[0].ID != "heist film" || found[0].ItemCount != 1 {
			t.Errorf("%q: %+v", typed, found)
		}
	}
}
