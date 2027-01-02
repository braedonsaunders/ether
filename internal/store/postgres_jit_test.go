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

// The steps of an update have the server's own setting, for their transaction only.
func TestPostgresUpgradeMayCompile(t *testing.T) {
	db := OpenTest(t)
	if DialectOf(db) != Postgres {
		t.Skip("PostgreSQL only")
	}
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	show := func(q interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
	}) (jit string) {
		t.Helper()
		if err := q.QueryRowContext(t.Context(), `SHOW jit`).Scan(&jit); err != nil {
			t.Fatal(err)
		}
		return jit
	}
	var server string
	if err := conn.QueryRowContext(t.Context(), `SELECT reset_val FROM pg_settings WHERE name='jit'`).Scan(&server); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(t.Context(), `SET jit = off`); err != nil {
		t.Fatal(err)
	}
	tx, err := conn.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := tunePostgresUpgrade(t.Context(), tx); err != nil {
		t.Fatal(err)
	}
	if got := show(tx); got != server || server != "on" {
		t.Fatalf("a step has %q, the server %q", got, server)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if got := show(conn); got != "off" {
		t.Fatalf("after the step: %q", got)
	}
}
