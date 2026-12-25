package catalog

import (
	"context"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

// Each saved role locks the row of its title on PostgreSQL. Two people with films in
// common, whose lists begin with different ones, waited for each other crosswise.
func TestRolesAreSavedInTheOrderOfTheirTitles(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	c, err := New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	credits := &tmdb.PersonCombinedCredits{ID: 7}
	// 30 comes twice: as an actor and as the director.
	for _, id := range []int64{30, 10, 40, 20} {
		credits.Cast = append(credits.Cast, tmdb.PersonCredit{MultiResult: tmdb.MultiResult{ID: id, MediaType: "movie", Title: "Title", ReleaseDate: "2020-01-01", Popularity: 50, VoteCount: 500}, Character: "Role"})
	}
	credits.Crew = append(credits.Crew, credits.Cast[0])
	credits.Crew[0].Job = "Director"
	order := `SELECT key FROM saved_roles ORDER BY n`
	if store.DialectOf(db) == store.Postgres {
		order = `SELECT key FROM catalog_credits ORDER BY ctid`
	} else if _, err := db.ExecContext(ctx, `CREATE TABLE saved_roles(n INTEGER PRIMARY KEY,key INTEGER);
CREATE TRIGGER saved_roles AFTER INSERT ON catalog_credits BEGIN INSERT INTO saved_roles(key) VALUES(new.key); END;`); err != nil {
		t.Fatal(err)
	}
	if err := c.storePersonCredits(ctx, 7, "Person", "", "", credits); err != nil {
		t.Fatal(err)
	}
	rows, err := db.QueryContext(ctx, order)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []int64
	for rows.Next() {
		var key core.RatingKey
		if err := rows.Scan(&key); err != nil {
			t.Fatal(err)
		}
		got = append(got, key.TMDB())
	}
	if want := []int64{10, 20, 30, 30, 40}; rows.Err() != nil || !slices.Equal(got, want) {
		t.Fatalf("saved %v, %v, want %v", got, rows.Err(), want)
	}
}
