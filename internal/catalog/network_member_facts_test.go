package catalog

import (
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A series' membership of a network follows its date, its popularity and its rating.
// On SQLite each is set by itself: an UPDATE writes the entry of every index with a
// column that it names, and popularities change every day.
func TestNetworkMembershipFollowsEachFactByItself(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	show := core.Title{Key: core.ShowKey(31), Type: core.TypeShow, Title: "Harbour Lights", Released: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC),
		Popularity: 5, Rating: 6, VoteCount: 10, Studios: []string{"North"}}
	if err := c.upsertMany(ctx, []core.Title{show}, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	check := func(date int64, popularity, score float64) {
		t.Helper()
		var members, right int
		if err := c.db.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(CASE WHEN released_ts=? AND popularity=? AND score=? THEN 1 ELSE 0 END),0)
			FROM network_index_members WHERE key=?`, date, popularity, score, show.Key).Scan(&members, &right); err != nil {
			t.Fatal(err)
		}
		if members == 0 || right != members {
			t.Fatalf("%d of %d memberships hold date %d, popularity %v and rating %v", right, members, date, popularity, score)
		}
	}
	set := func(change string, value any) {
		t.Helper()
		if _, err := c.db.ExecContext(ctx, `UPDATE catalog_titles SET `+change+` WHERE key=?`, value, show.Key); err != nil {
			t.Fatal(err)
		}
	}
	first := show.Released.Unix()
	check(first, 5, 6)
	set("popularity=?", 40)
	check(first, 40, 6)
	set("rating=?", 8)
	check(first, 40, 8)
	set("released_ts=?", first+86400)
	check(first+86400, 40, 8)
	if _, err := c.db.ExecContext(ctx, `UPDATE catalog_titles SET released_ts=?,popularity=3,rating=4 WHERE key=?`, first, show.Key); err != nil {
		t.Fatal(err)
	}
	check(first, 3, 4)
	if store.DialectOf(c.db) != store.SQLite {
		return
	}
	rows, err := c.db.QueryContext(ctx, `SELECT name,sql FROM sqlite_master WHERE type='trigger' AND tbl_name='catalog_titles' AND sql LIKE '%UPDATE network_index_members SET%'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	found := 0
	for rows.Next() {
		var name, sql string
		if err := rows.Scan(&name, &sql); err != nil {
			t.Fatal(err)
		}
		_, set, _ := strings.Cut(sql, "UPDATE network_index_members SET ")
		set, _, _ = strings.Cut(set, " WHERE ")
		if found++; strings.Contains(set, ",") {
			t.Errorf("%s sets more than one fact: %s", name, set)
		}
	}
	if err := rows.Err(); err != nil || found != 3 {
		t.Fatalf("%d triggers, %v; want one for each of the three facts", found, err)
	}
}
