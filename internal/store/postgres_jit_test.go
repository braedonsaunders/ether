package store

import (
	"context"
	"database/sql"
	"net/url"
	"testing"
)

// PostgreSQL's compiler is off on every connection of a server, unless the owner's
// connection string asks for it.
func TestPostgresServerDoesNotCompileItsReads(t *testing.T) {
	base := pgURL(t)
	schema := OpenTest(t)
	var name string
	if err := schema.QueryRowContext(t.Context(), `SELECT current_schema()`).Scan(&name); err != nil {
		t.Fatal(err)
	}
	for _, asked := range []string{"", "on"} {
		u, err := url.Parse(base)
		if err != nil {
			t.Fatal(err)
		}
		q := u.Query()
		q.Set("search_path", name)
		want := "off"
		if asked != "" {
			q.Set("jit", asked)
			want = asked
		}
		u.RawQuery = q.Encode()
		db, _, err := OpenWith(t.Context(), Options{URL: u.String()})
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		pools := map[string]*sql.DB{"requests": db, "background": BackgroundDB(db), "catalogue": CatalogueReader(WithCatalogueRead(context.Background()), db)}
		for pool, conns := range pools {
			var jit string
			if err := conns.QueryRowContext(t.Context(), `SHOW jit`).Scan(&jit); err != nil || jit != want {
				t.Errorf("jit asked as %q: the pool for %s has it %s, %v", asked, pool, jit, err)
			}
		}
	}
}
