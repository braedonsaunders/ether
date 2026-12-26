package collections_test

import (
	"database/sql"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

// A list's titles are stored in parts, and nobody sees half a list: a refresh that
// stops between two parts leaves the members and their number as they were.
func TestRefreshThatStopsHalfwayLeavesTheListAsItWas(t *testing.T) {
	now := time.Date(2035, 4, 1, 12, 0, 0, 0, time.UTC)
	const few, all, first = 5, 400, 90001 // more than one part on PostgreSQL, too
	var films atomic.Int64
	films.Store(few)
	film := func(id int) string {
		return fmt.Sprintf(`{"id":%d,"title":"Film %d","release_date":"2035-01-10","overview":"A film","runtime":100}`, id, id)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		total := int(films.Load())
		switch {
		case r.URL.Path == "/discover/movie":
			page, _ := strconv.Atoi(r.URL.Query().Get("page"))
			page = max(page, 1)
			var rows []string
			for i := (page - 1) * 20; i < min(page*20, total); i++ {
				rows = append(rows, film(first+i))
			}
			fmt.Fprintf(w, `{"page":%d,"total_pages":%d,"total_results":%d,"results":[%s]}`, page, (total+19)/20, total, strings.Join(rows, ","))
		case strings.HasPrefix(r.URL.Path, "/movie/"):
			id, _ := strconv.Atoi(path.Base(r.URL.Path))
			fmt.Fprint(w, film(id))
		default:
			fmt.Fprint(w, `{"genres":[]}`)
		}
	}))
	defer srv.Close()
	client := tmdb.New("fixture", slog.Default(), tmdb.WithBaseURL(srv.URL), tmdb.WithRateLimit(100000, 100000), tmdb.WithMaxRetries(0), tmdb.WithCacheTTL(time.Nanosecond))
	defer client.Close()
	e := newEnv(t, withCatalogClient(client), withOpts(collections.WithTMDB(client), collections.WithNow(func() time.Time { return now })))
	db := e.db.(*sql.DB)
	sp := spec("Many", "movie", []core.CollectionSource{{Kind: "tmdbDiscover", Params: map[string]string{"with_genres": "28"}}})
	sp.Limit = all
	saved, err := e.svc.CreateSpec(e.ctx, sp)
	if err != nil {
		t.Fatal(err)
	}
	list := func() (members, number, stored int) {
		t.Helper()
		if err := db.QueryRowContext(e.ctx, `SELECT (SELECT COUNT(*) FROM collections_members WHERE spec_id=s.id),s.item_count,
			(SELECT COUNT(*) FROM catalog_titles WHERE title LIKE 'Film 9____') FROM collections_specs s WHERE s.id=?`, saved.ID).Scan(&members, &number, &stored); err != nil {
			t.Fatal(err)
		}
		return members, number, stored
	}
	if members, number, _ := list(); members != few || number != few {
		t.Fatalf("the first build has %d members and says %d", members, number)
	}
	films.Store(all)
	exec := func(query string) {
		t.Helper()
		if _, err := db.ExecContext(e.ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	last := fmt.Sprintf("Film %d", first+all-1)
	drop := `DROP TRIGGER no_more`
	if store.DialectOf(db) == store.Postgres {
		exec(`CREATE FUNCTION no_more() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'no more'; END $$`)
		exec(`CREATE TRIGGER no_more BEFORE INSERT ON catalog_titles FOR EACH ROW WHEN (NEW.title='` + last + `') EXECUTE FUNCTION no_more()`)
		drop += ` ON catalog_titles`
	} else {
		exec(`CREATE TRIGGER no_more BEFORE INSERT ON catalog_titles WHEN NEW.title='` + last + `' BEGIN SELECT RAISE(ABORT,'no more'); END`)
	}
	if _, err := e.svc.Rebuild(e.ctx, saved.ID); err == nil {
		t.Fatal("a refresh whose second part failed says it is done")
	}
	members, number, stored := list()
	if stored <= few || stored >= all {
		t.Fatalf("%d titles are stored, want some and not all", stored)
	}
	if members != few || number != few {
		t.Fatalf("after half a refresh the list has %d members and says %d, want %d", members, number, few)
	}
	exec(drop)
	if _, err := e.svc.Rebuild(e.ctx, saved.ID); err != nil {
		t.Fatal(err)
	}
	if members, number, stored = list(); members != all || number != all || stored != all {
		t.Fatalf("%d members, the list says %d, %d titles stored; want %d", members, number, stored, all)
	}
}
