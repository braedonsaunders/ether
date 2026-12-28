package store

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The pages that are read before a drop are those of the b-tree itself, all of them.
func TestTreePagesAreThoseOfTheTree(t *testing.T) {
	ctx := t.Context()
	db, err := OpenPath(ctx, filepath.Join(t.TempDir(), "ether.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `CREATE TABLE tree(id INTEGER PRIMARY KEY, a TEXT UNIQUE, b TEXT);
CREATE INDEX tree_whole ON tree(b,a);
CREATE INDEX "tree (part" ON tree(lower(a)) WHERE b<>'';
CREATE INDEX tree_none ON tree(a) WHERE b='nothing';
CREATE TABLE tree_by_key(a INTEGER, b TEXT, PRIMARY KEY(a,b)) WITHOUT ROWID;
INSERT INTO tree WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<60000) SELECT i,'name '||(i*7919%60013),'of '||(i%97) FROM n;
INSERT INTO tree_by_key SELECT id%50,a FROM tree`); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"tree", "sqlite_autoindex_tree_1", "tree_whole", "tree (part", "tree_none", "tree_by_key"} {
		got, err := treePages(ctx, db, name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		rows, err := db.QueryContext(ctx, `SELECT pageno FROM dbstat WHERE name=? ORDER BY pageno`, name)
		if err != nil {
			t.Fatal(err)
		}
		var want []int64
		for rows.Next() {
			var n int64
			if err := rows.Scan(&n); err != nil {
				t.Fatal(err)
			}
			want = append(want, n)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			t.Fatal(err)
		}
		if slices.Sort(got); !slices.Equal(got, want) {
			t.Errorf("%s: %d pages, want %d", name, len(got), len(want))
		}
		if err := readPages(ctx, db, got); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	trees, err := objectTrees(ctx, db, droppedObject{table: "tree"})
	if err != nil || !slices.Equal(trees, []string{"sqlite_autoindex_tree_1", "tree"}) {
		t.Errorf("dropping the table frees %v, %v", trees, err)
	}
}

// Nothing is dropped that isn't in memory: SQLite can't end a drop, and everybody who saves
// would wait for the disk. A table that nobody uses goes all the same, its rows a few at a
// time and its index with them. No statement that holds the writer reads more than a turn's
// share, and none grows with the table.
func TestWhatIsNotInMemoryIsNotDropped(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "ether.db")
	stop := AccountSQLiteWork(path)
	defer stop()
	db, err := OpenPath(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `CREATE TABLE of_before_swap_retired(id INTEGER PRIMARY KEY, a TEXT, b TEXT);
CREATE INDEX of_before_order ON of_before_swap_retired(b,a,id);
CREATE INDEX of_before_part ON of_before_swap_retired(lower(b)) WHERE a<>'';
INSERT INTO of_before_swap_retired WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<30000) SELECT i,'name '||i,'at '||(i*7919%30011) FROM n`); err != nil {
		t.Fatal(err)
	}
	pages, err := treePages(ctx, db, "of_before_order")
	if err != nil {
		t.Fatal(err)
	}
	g := gateOfDB(ctx, db)
	asked := map[string]bool{}
	g.drops.cold = func(name string) bool { asked[name] = true; return true }
	if err := resumeSwaps(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err := DrainOnlineWork(ctx, db); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_schema WHERE name LIKE 'of\_before%' ESCAPE '\'`).Scan(&left); err != nil || left != 0 {
		t.Errorf("%d of its parts are left, %v", left, err)
	}
	if !asked["of_before_order"] || !asked["of_before_part"] {
		t.Errorf("asked whether these are in memory: %v", asked)
	}
	for statement, work := range SQLiteWork(path) {
		if strings.Contains(statement, "DROP ") && strings.Contains(statement, "of_before") && work.Pages > int64(len(pages)/2) {
			t.Errorf("%s read %d pages, and the index had %d", statement, work.Pages, len(pages))
		}
	}
}

// An index of a table in use that can't go in a moment stays as it is, and the migration
// that drops it is done without it.
func TestAnIndexThatCanNotGoStaysAndHoldsNothingUp(t *testing.T) {
	ctx := t.Context()
	db, err := OpenPath(ctx, filepath.Join(t.TempDir(), "ether.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `CREATE TABLE in_use(id INTEGER PRIMARY KEY, a TEXT);
CREATE INDEX in_use_large ON in_use(a,id); CREATE INDEX in_use_small ON in_use(id) WHERE a='name 5';
INSERT INTO in_use WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<30000) SELECT i,'name '||i FROM n`); err != nil {
		t.Fatal(err)
	}
	g := gateOfDB(ctx, db)
	g.drops.cold = func(string) bool { return true }
	for try := range 2 {
		left, err := dropOrLeave(ctx, db, "in_use_large")
		if try == 0 && (left || !errors.Is(err, errOnlinePutOff)) || try == 1 && (!left || err != nil) {
			t.Fatalf("after try %d it stays %t, %v", try+1, left, err)
		}
		g.drops.mu.Lock()
		for name, tried := range g.drops.tries {
			tried.next = tried.next.Add(-dropRests[0])
			g.drops.tries[name] = tried
		}
		g.drops.mu.Unlock()
	}
	// A few pages are read by the drop itself.
	if left, err := dropOrLeave(ctx, db, "in_use_small"); left || err != nil {
		t.Errorf("the small one stays %t, %v", left, err)
	}
	var names string
	if err := db.QueryRowContext(ctx, `SELECT group_concat(name) FROM sqlite_schema WHERE type='index' AND tbl_name='in_use'`).Scan(&names); err != nil || names != "in_use_large" {
		t.Errorf("the indexes are %s, %v", names, err)
	}
	g.drops.mu.Lock()
	g.drops.cold, g.drops.tries = nil, nil
	g.drops.mu.Unlock()
	if left, err := dropOrLeave(ctx, db, "in_use_large"); left || err != nil {
		t.Errorf("in memory it stays %t, %v", left, err)
	}
}

// A server that is stopped while it takes something out doesn't wait for that.
func TestAStopEndsTheReadingBeforeADrop(t *testing.T) {
	db, err := OpenPath(t.Context(), filepath.Join(t.TempDir(), "ether.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(t.Context(), `CREATE TABLE stopped(id INTEGER PRIMARY KEY, a TEXT); CREATE INDEX stopped_a ON stopped(a);
INSERT INTO stopped WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<30000) SELECT i,'name '||i FROM n`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	gateOfDB(ctx, db).drops.cold = func(string) bool { cancel(); return false }
	if n, _, err := dropTurn(ctx, db, []droppedObject{{table: "stopped", index: "stopped_a"}}); n != 0 || !errors.Is(err, context.Canceled) {
		t.Errorf("dropped %d, %v", n, err)
	}
	if there, err := sqliteIndexExists(t.Context(), db, "stopped_a"); err != nil || !there {
		t.Errorf("the index is there %t, %v", there, err)
	}
}

// What the drop changes has been read before: the pages it frees, and those that say of each
// page what it is for. Only a few of the schema come to it.
func TestTheReadingBeforeADropMissesNothing(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "ether.db")
	db, err := OpenPath(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// The first index lies all over the file. So does the last one, which has the last root:
	// it moves when an index is dropped.
	if _, err := db.ExecContext(ctx, `CREATE TABLE near(id INTEGER PRIMARY KEY, a TEXT); CREATE INDEX near_a ON near(a);
CREATE TABLE spread(id INTEGER PRIMARY KEY, a TEXT, b BLOB); CREATE INDEX spread_a ON spread(a,id); CREATE INDEX spread_last ON spread(a,id,a,a,a,a,a,a,a,a,a,a,a,a,a);
INSERT INTO near WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<20000) SELECT i,'name '||i FROM n;
INSERT INTO spread WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<60000) SELECT i,'name '||(i*7919%60013),randomblob(1500) FROM n`); err != nil {
		t.Fatal(err)
	}
	for _, index := range []droppedObject{{table: "near", index: "near_a"}, {table: "spread", index: "spread_a"}} {
		changedByDrop(t, db, path, index)
	}
}

func changedByDrop(t *testing.T, db *sql.DB, path string, index droppedObject) {
	t.Helper()
	ctx := t.Context()
	if err := CheckpointFull(ctx, db); err != nil {
		t.Fatal(err)
	}
	drop, ready, err := gateOfDB(ctx, db).drops.fetch(ctx, db, index, false)
	if err != nil || !ready || len(drop.maps) == 0 {
		t.Fatalf("read %t with %d pages of the map, %v", ready, len(drop.maps), err)
	}
	pages, err := treePages(ctx, db, index.index)
	if err != nil {
		t.Fatal(err)
	}
	read := map[uint32]bool{}
	moved, err := movedRoots(ctx, db, 1)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range slices.Concat(pages, drop.maps, moved) {
		read[uint32(n)] = true
	}
	if n, _, err := dropTurn(ctx, db, []droppedObject{drop.droppedObject}); err != nil || n != 1 {
		t.Fatalf("dropped %d, %v", n, err)
	}
	wal, err := os.ReadFile(path + "-wal")
	if err != nil {
		t.Fatal(err)
	}
	const frame = 24 + 4096
	missed, maps := map[uint32]bool{}, 0
	for at := 32; at+frame <= len(wal); at += frame {
		n := binary.BigEndian.Uint32(wal[at:])
		if !read[n] {
			missed[n] = true
		} else if slices.Contains(drop.maps, int64(n)) {
			maps++
		}
	}
	if maps < len(drop.maps) {
		t.Errorf("the drop wrote %d pages of the map, and %d were read for it", maps, len(drop.maps))
	}
	if len(missed) > 3 { // the first page and one or two of the schema
		t.Errorf("dropping %s changed %d pages that nobody had read before", index.index, len(missed))
	}
}

// Reading the rows of a turn ahead finds of each index what it says of these rows, and not of
// all that have the same value.
func TestReadingRowsAheadFindsOnlyThem(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "ether.db")
	stop := AccountSQLiteWork(path)
	defer stop()
	db, err := OpenPath(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `CREATE TABLE of_kinds(id INTEGER PRIMARY KEY, kind INTEGER, a TEXT); CREATE INDEX of_kinds_kind ON of_kinds(kind);
CREATE TABLE of_kinds_by_key(a TEXT, b INTEGER, kind INTEGER, PRIMARY KEY(a,b)) WITHOUT ROWID; CREATE INDEX of_kinds_by_key_kind ON of_kinds_by_key(kind);
INSERT INTO of_kinds WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<60000) SELECT i,i%2,'name '||i FROM n;
INSERT INTO of_kinds_by_key SELECT a,id,kind FROM of_kinds`); err != nil {
		t.Fatal(err)
	}
	emptiedTable{name: "of_kinds"}.readAhead(ctx, db, "rowid", 64)
	emptiedTable{name: "of_kinds_by_key", withoutRowID: true}.readAhead(ctx, db, `"a","b"`, 64)
	read := 0
	for statement, work := range SQLiteWork(path) {
		if strings.Contains(statement, "INDEXED BY") && strings.Contains(statement, "of_kinds") {
			read++
			if work.Pages > 1500 {
				t.Errorf("%d pages for 64 rows: %s", work.Pages, statement)
			}
		}
	}
	if read != 2 {
		t.Errorf("read ahead of %d indexes, want 2", read)
	}
}

// A turn deletes no more rows than have been read before it.
func TestATurnDeletesOnlyWhatHasBeenRead(t *testing.T) {
	ctx := t.Context()
	db, err := OpenPath(ctx, filepath.Join(t.TempDir(), "ether.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `CREATE TABLE slowly(id INTEGER PRIMARY KEY, a TEXT); CREATE INDEX slowly_a ON slowly(a);
INSERT INTO slowly WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<2000) SELECT i,'name '||i FROM n`); err != nil {
		t.Fatal(err)
	}
	drops := &gateOfDB(ctx, db).drops
	drops.mostRows = 20
	left := func() (n int) {
		t.Helper()
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM slowly`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	paced := withChunkPace(ctx, &chunkPace{rows: map[string]int{"": 900}})
	for range 3 {
		before := left()
		if few, err := (emptiedTable{name: "slowly"}).turn(paced, db, 1); err != nil || few {
			t.Fatalf("few %t, %v", few, err)
		}
		if gone := before - left(); gone < 1 || gone > 20 {
			t.Errorf("a turn deleted %d rows, and 20 could be read", gone)
		}
	}
}
