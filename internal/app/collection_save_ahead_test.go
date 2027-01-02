package app

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/networkindex"
	"github.com/braedonsaunders/ether/internal/store"
	"modernc.org/sqlite"
)

// A series that comes into a list is written into the networks of that list as well. What
// this reads of each series is read before the save, during which nobody else can save.
func TestNetworksOfAListAreReadBeforeItIsWritten(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "ether.db")
	made, err := store.OpenPath(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	const all, listed = 20_000, 1000
	for _, query := range []string{
		`INSERT INTO catalog_studios(key,studio) SELECT ?2+i,'Network '||(i*7%40+s.value) FROM n CROSS JOIN json_each('[0,40]') s`,
		`INSERT INTO catalog_genres(key,genre) SELECT ?2+i,'Genre '||(i*3%20+g.value) FROM n CROSS JOIN json_each('[0,20,40]') g`,
		`INSERT INTO catalog_keywords(key,keyword) SELECT ?2+i,'keyword '||(i*3%50+g.value) FROM n CROSS JOIN json_each('[0,50,100,150,200,250]') g`,
		`INSERT INTO catalog_titles(key,type,title,sort_title,browsable,released_ts,content_rating_rank,summary)
			SELECT ?2+i,'show','Series '||i,'series '||i,1,1000+i,1,printf('%.700c','x') FROM n`,
		`INSERT INTO network_index_links(key,scope) SELECT ?2+i,'source:7' FROM n`,
	} {
		query = "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?1) " + query
		if _, err := made.ExecContext(ctx, query, all, int64(core.ShowKey(0))); err != nil {
			t.Fatal(err)
		}
	}
	if err := made.Close(); err != nil {
		t.Fatal(err)
	}
	// One connection that keeps every page it has read, as the system does with the file.
	db, err := sql.Open("sqlite", "file:"+path+"?_txlock=immediate&_pragma=cache_size(-500000)&_pragma=mmap_size(0)")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()
	conn := func(do func(sqlite.DBStatus) error) {
		t.Helper()
		c, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if err := c.Raw(func(raw any) error { return do(raw.(sqlite.DBStatus)) }); err != nil {
			t.Fatal(err)
		}
	}
	pages := func() (read int) {
		conn(func(s sqlite.DBStatus) (err error) {
			read, _, err = s.Status(sqlite.DBStatusCacheMiss, true)
			return err
		})
		return read
	}
	var series []core.RatingKey
	for n := range listed {
		series = append(series, core.ShowKey(int64(1+n*(all/listed))))
	}
	pages()
	networkindex.ReadAhead(ctx, db, series)
	store.ReadPages(ctx, db, `SELECT SUM(t.browsable+t.popularity) FROM json_each(?) k CROSS JOIN catalog_titles t ON t.key=k.value`, series)
	ahead := pages()
	_, arg := store.IntegerKeyRows(store.SQLite, series)
	if _, err := db.ExecContext(ctx, `INSERT INTO collections_members(spec_id,pos,key,shared) SELECT 77,k.key,k.value,1 FROM json_each(?) k`, arg); err != nil {
		t.Fatal(err)
	}
	if written := pages(); ahead < 3*listed || written > ahead/10 {
		t.Errorf("%d pages before the list is written, and %d while it is", ahead, written)
	}
	var networks int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(DISTINCT key) FROM network_index_members WHERE scope='collection:77'`).Scan(&networks); err != nil || networks != listed {
		t.Errorf("%d of %d series are in the networks of the list (%v)", networks, listed, err)
	}
}
