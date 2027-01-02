package collections

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"modernc.org/sqlite"
)

// While SQLite writes nobody else can save. So a long list reads what it needs of each of its
// titles before it is written, however many of them come or go.
func TestALongListIsReadBeforeItIsWritten(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "ether.db")
	made, err := store.OpenPath(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	const films, listed = 6000, 1000
	for _, query := range []string{
		`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?1)
			INSERT INTO catalog_titles(key,type,title,sort_title,browsable,released_ts,summary)
			SELECT ?2+i,'movie','Film '||i,'film '||i,1,1000+i,printf('%.1500c','x') FROM n`,
		`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?1)
			INSERT INTO catalog_home_release(key,checked,earliest_ts) SELECT ?2+i,1,2000+i FROM n`,
	} {
		if _, err := made.ExecContext(ctx, query, films, int64(core.MovieKey(0))); err != nil {
			t.Fatal(err)
		}
	}
	if err := made.Close(); err != nil {
		t.Fatal(err)
	}
	list := func(from int) (keys []core.RatingKey) {
		for n := range listed {
			keys = append(keys, core.MovieKey(int64(1+(from+n*(films/listed))%films)))
		}
		return keys
	}

	// One connection that keeps every page it has read, as the system does with the file.
	open := func(t *testing.T) (*Service, func() int) {
		db, err := sql.Open("sqlite", "file:"+path+"?_txlock=immediate&_pragma=cache_size(-500000)&_pragma=mmap_size(0)")
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		t.Cleanup(func() { db.Close() })
		return &Service{db: db, now: time.Now}, func() (read int) {
			conn, err := db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if err := conn.Raw(func(c any) error {
				read, _, err = c.(sqlite.DBStatus).Status(sqlite.DBStatusCacheMiss, true)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			return read
		}
	}
	first, _ := open(t)
	row, err := first.insertRow(ctx, core.CollectionSpec{Name: "Long", MediaType: MediaMovie, Refresh: RefreshDaily,
		Sources: []core.CollectionSource{{Kind: "titles", Keys: []string{core.MovieKey(1).String()}}}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	id := row.id
	if _, err := first.db.ExecContext(ctx, `UPDATE collections_specs SET browse_mode=1 WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	var stored []core.RatingKey
	save := func(s *Service, ctx context.Context, keys []core.RatingKey) {
		t.Helper()
		if _, err := s.saveBuild(ctx, id, row.rawSpec, row.rawSpec, keys, nil, len(keys), nil, "of "+keys[0].String(), time.Now()); err != nil {
			t.Fatal(err)
		}
		stored = keys
	}
	for _, step := range []struct {
		name string
		keys []core.RatingKey
	}{{"a new list", list(0)}, {"half of it is another", append(list(0)[:listed/2:listed/2], list(2)[listed/2:]...)}} {
		s, pages := open(t)
		pages()
		s.readAhead(ctx, id, step.keys, nil, nil)
		ahead := pages()
		save(s, ctx, step.keys)
		if written := pages(); ahead < listed || written > ahead/10 {
			t.Errorf("%s: %d pages before the save, and %d in it", step.name, ahead, written)
		}
		got, _, err := s.loadMembers(ctx, id)
		if err != nil || len(got) != len(stored) || got[len(got)-1] != stored[len(stored)-1] {
			t.Errorf("%s: %d titles stored (%v)", step.name, len(got), err)
		}
	}
	// The save does so by itself.
	made, err = store.OpenPath(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer made.Close()
	counted, stats := store.WithQueryStats(ctx)
	save(&Service{db: made, now: time.Now}, counted, list(4))
	for _, table := range []string{"catalog_titles", "catalog_home_release", "catalog_show_aired"} {
		if !slices.ContainsFunc(stats.Statements(), func(s store.StatementStat) bool { return strings.Contains(s.SQL, "k CROSS JOIN "+table+" ") }) {
			t.Errorf("not read before the save: %s", table)
		}
	}
}

// Another name or description says nothing about the titles. Saving it must not read them:
// with a list of all films that took a minute on a slow disk, and the change was lost.
func TestADescriptionReadsNoTitleOfItsList(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	s := &Service{db: db, now: time.Now}
	spec := core.CollectionSpec{Name: "All films", MediaType: MediaMovie, Refresh: RefreshDaily, BrowseInApps: true,
		Sources: []core.CollectionSource{{Kind: "titles", Keys: []string{core.MovieKey(1).String()}}}}
	row, err := s.insertRow(ctx, spec, 0)
	if err != nil {
		t.Fatal(err)
	}
	const films = 500
	var keys []core.RatingKey
	for n := range films {
		keys = append(keys, core.MovieKey(int64(n+1)))
		if _, err := db.ExecContext(ctx, `INSERT INTO catalog_titles(key,type,title,sort_title,browsable,released_ts) VALUES(?,'movie','Film','film',1,?)`,
			int64(keys[n]), 1000+n); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.saveBuild(ctx, row.id, row.rawSpec, row.rawSpec, keys, nil, films, nil, "first", time.Now()); err != nil {
		t.Fatal(err)
	}
	earliest := func() (at sql.NullInt64) {
		t.Helper()
		if err := db.QueryRowContext(ctx, `SELECT release_at FROM collections_release_projection WHERE id=?`, row.id).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	if at := earliest(); at.Int64 != 1000 {
		t.Fatalf("the first film of the list is of %v", at)
	}
	// Whoever works the date out anew finds this one.
	if _, err := db.ExecContext(ctx, `UPDATE collections_release_projection SET release_at=7 WHERE id=?`, row.id); err != nil {
		t.Fatal(err)
	}
	spec.Description = "Every one of them"
	if err := s.updateRow(ctx, row.id, spec, true); err != nil {
		t.Fatal(err)
	}
	if at := earliest(); at.Int64 != 7 {
		t.Errorf("a description had the titles of the list read (%v)", at)
	}
	// Another kind of list or one that is hidden does.
	spec.BrowseInApps = false
	if err := s.updateRow(ctx, row.id, spec, true); err != nil {
		t.Fatal(err)
	}
	if at := earliest(); at.Valid {
		t.Errorf("a hidden list has the date %v", at)
	}
}

// While the save of a list takes long, somebody's save beside it is stored, and nobody sees a
// part of the list. On SQLite the list gives the database back for that, and its tries have an
// end. PostgreSQL stores both at once, so there the list has one try and all the time it needs.
func TestAListThatIsNotSavedInItsTurnLetsOthersSave(t *testing.T) {
	turns := saveTurns
	defer func() { saveTurns = turns }()
	ctx := t.Context()
	db := store.OpenTest(t)
	postgres := store.DialectOf(db) == store.Postgres
	s := &Service{db: db, now: time.Now}
	spec := core.CollectionSpec{Name: "Long", MediaType: MediaMovie, Refresh: RefreshDaily,
		Sources: []core.CollectionSource{{Kind: "titles", Keys: []string{core.MovieKey(1).String()}}}}
	row, err := s.insertRow(ctx, spec, 0)
	if err != nil {
		t.Fatal(err)
	}
	other := spec
	other.Name = "Other"
	beside, err := s.insertRow(ctx, other, 0)
	if err != nil {
		t.Fatal(err)
	}
	save := func(ctx context.Context, keys ...core.RatingKey) error {
		_, err := s.saveBuild(ctx, row.id, row.rawSpec, row.rawSpec, keys, nil, len(keys), nil, "of "+keys[0].String(), time.Now())
		return err
	}
	stored := func() (keys []core.RatingKey) {
		t.Helper()
		rows, err := readMemberRows(ctx, db, row.id)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			keys = append(keys, row.key)
		}
		return keys
	}
	before, after := []core.RatingKey{core.MovieKey(1), core.MovieKey(2)}, []core.RatingKey{core.MovieKey(3), core.MovieKey(1), core.MovieKey(2), core.MovieKey(4)}
	if err := save(ctx, before...); err != nil {
		t.Fatal(err)
	}
	exec := func(query string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	last := core.MovieKey(4).String()
	drop := `DROP TRIGGER slow_disk`
	goOn := func() {}
	if postgres {
		// The last title takes until the test lets it go on.
		const lock = `pg_advisory_xact_lock(hashtext(current_schema()), hashtext('slow disk'))`
		exec(`CREATE FUNCTION slow_disk() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM ` + lock + `; RETURN NULL; END $$`)
		exec(`CREATE TRIGGER slow_disk AFTER INSERT ON collections_members FOR EACH ROW WHEN (NEW.key=` + last + `) EXECUTE FUNCTION slow_disk()`)
		drop += ` ON collections_members`
		gate, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer gate.Rollback()
		if _, err := gate.ExecContext(ctx, `SELECT `+lock); err != nil {
			t.Fatal(err)
		}
		goOn = func() {
			t.Helper()
			if err := gate.Commit(); err != nil {
				t.Fatal(err)
			}
		}
	} else {
		// The last title takes a disk many times as long as any turn.
		exec(`CREATE TRIGGER slow_disk AFTER INSERT ON collections_members WHEN NEW.key=` + last + ` BEGIN
			UPDATE collections_members SET key=NEW.key WHERE pos=(WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<200000000) SELECT -MAX(i) FROM n); END`)
	}
	saveTurns = []time.Duration{50 * time.Millisecond, 50 * time.Millisecond, 100 * time.Millisecond}
	counted, stats := store.WithQueryStats(ctx)
	done := make(chan error, 1)
	go func() { done <- save(counted, after...) }()
	// It has begun, and on PostgreSQL it is at its last title.
	begun := func() bool {
		if !postgres {
			return stats.WriteTransactions() > 0
		}
		var waits bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE locktype='advisory' AND NOT granted
			AND classid=CAST(hashtext(current_schema()) AS oid) AND objid=CAST(hashtext('slow disk') AS oid))`).Scan(&waits); err != nil {
			t.Fatal(err)
		}
		return waits
	}
	for !begun() && len(done) == 0 {
		time.Sleep(time.Millisecond)
	}
	other.Description = "said beside it"
	// Two minutes are for a save that would wait for the list for ever.
	inTime, end := context.WithTimeout(ctx, 2*time.Minute)
	defer end()
	if err := s.updateRow(inTime, beside.id, other, true); err != nil {
		t.Errorf("a save beside the list: %v", err)
	}
	var said string
	if err := db.QueryRowContext(ctx, `SELECT spec_json FROM collections_specs WHERE id=?`, beside.id).Scan(&said); err != nil || !strings.Contains(said, other.Description) {
		t.Errorf("the save beside the list is not stored: %s (%v)", said, err)
	}
	want, tries := errSlowSave, int64(len(saveTurns))
	if postgres {
		want, tries = nil, 1
		if len(done) != 0 {
			t.Error("the list did not wait for its last title")
		}
		if got := stored(); !slices.Equal(got, before) {
			t.Errorf("while it is saved the list has %v, want the one from before: %v", got, before)
		}
		goOn()
	}
	if err := <-done; !errors.Is(err, want) {
		t.Errorf("the list ended with %v, want %v", err, want)
	}
	if got := stats.WriteTransactions(); got != tries {
		t.Errorf("%d tries, want %d", got, tries)
	}
	if !postgres {
		if got := stored(); !slices.Equal(got, before) {
			t.Errorf("the list has %v, want the one from before: %v", got, before)
		}
	}
	saveTurns = turns
	exec(drop)
	if !postgres {
		if err := save(ctx, after...); err != nil {
			t.Fatal(err)
		}
	}
	if got := stored(); !slices.Equal(got, after) {
		t.Errorf("the list has %v, want %v", got, after)
	}
}
