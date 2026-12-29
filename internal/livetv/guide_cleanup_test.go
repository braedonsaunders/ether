package livetv

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/livetv/livetvtest"
	"github.com/braedonsaunders/ether/internal/store"
)

func guideCleanupFixture(t *testing.T, now func() time.Time) (*Service, func(string) int) {
	t.Helper()
	db := store.OpenTest(t)
	s := testService(t, Options{DB: db, Now: now})
	return s, func(query string) (n int) {
		t.Helper()
		if err := db.QueryRowContext(t.Context(), query).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
}

// waitFirstLook returns when Live TV, which the first source has started, has looked for
// refreshes that were cut off. It takes one that runs at that moment for such a one. The
// loop takes a wake only after that look, and the second one finds room only then.
func waitFirstLook(s *Service) {
	for range 2 {
		s.sourceWake <- struct{}{}
	}
}

// waitGuideCleanup returns when no old guide is left.
func waitGuideCleanup(t *testing.T, s *Service) {
	t.Helper()
	for old := 1; old != 0; time.Sleep(time.Millisecond) {
		if err := s.o.DB.QueryRowContext(t.Context(), oldGuides).Scan(&old); err != nil {
			t.Fatal(err)
		}
	}
}

const (
	storedProgrammes = `SELECT COUNT(*) FROM livetv_airings`
	oldGuides        = `SELECT COUNT(*) FROM livetv_airing_channels WHERE source_id LIKE 'removed:%'`
)

// Refresh after refresh of a large guide stores one guide, also after one was
// cut off in the middle and when a source goes. Runs on PostgreSQL too with
// ETHER_TEST_POSTGRES set.
func TestGuideRefreshesKeepOneGuide(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Hour)
	s, count := guideCleanupFixture(t, nil)
	refresh := func(ctx context.Context, id string, round int) error {
		m3u, xml := bigGuide(base.Add(time.Duration(round)*time.Minute), 3, 60, func(int, int) string { return "TV-G" })
		_, err := s.ImportSource(ctx, Source{ID: id, Name: id, Playlist: m3u, Guide: xml})
		return err
	}
	const guide = 3 * 60
	if err := refresh(t.Context(), "other", 0); err != nil {
		t.Fatal(err)
	}
	for round := range 10 {
		if round == 5 {
			// A refresh that stops after its first rows leaves the others.
			ctx, cancel := context.WithCancel(t.Context())
			at := base.Add(20 * time.Second)
			var ps []Programme
			for i := range 3 * guideImportBatch {
				start := at.Add(time.Duration(i) * time.Minute)
				ps = append(ps, Programme{ChannelID: "ch0", Start: start, End: start.Add(time.Minute)})
			}
			plan := planProgrammes(ps)
			write, size, page := s.guideWriter(ctx, "big")
			if _, err := (guideImport{source: "big", form: guideForm{lean: true}, plan: plan, now: base, saved: func(int) { cancel() }}).apply(ctx, s.o.DB, write, size, page); err == nil {
				t.Fatal("the refresh was not cut off")
			}
			cancel()
			if n := count(storedProgrammes); n <= 2*guide || n >= 2*guide+len(ps) {
				t.Fatalf("%d programmes stored after a refresh that was cut off", n)
			}
		}
		if err := refresh(t.Context(), "big", round); err != nil {
			t.Fatal(err)
		}
		if n, old := count(storedProgrammes), count(oldGuides); n != 2*guide || old != 0 {
			t.Fatalf("refresh %d left %d programmes and %d old guides", round+1, n, old)
		}
	}
	// Without its last source Live TV is off, and its guide goes all the same.
	for left, id := range []string{"big", "other"} {
		if err := s.DeleteSource(t.Context(), id); err != nil {
			t.Fatal(err)
		}
		waitGuideCleanup(t, s)
		if n, want := count(storedProgrammes), (1-left)*guide; n != want {
			t.Fatalf("%d programmes stored after source %q went, want %d", n, id, want)
		}
	}
}

// A refresh writes the airings that changed and no others, whatever their
// number. Nobody sees an empty guide while it does.
func TestGuideRefreshWritesOnlyWhatChanged(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Hour)
	s, count := guideCleanupFixture(t, nil)
	if store.DialectOf(s.o.DB) != store.SQLite {
		t.Skip("reads rowids")
	}
	const channels, each, changed = 5, 100, 250 // more than one batch
	refresh := func(rating string) {
		t.Helper()
		m3u, xml := bigGuide(base, channels, each, func(c, p int) string {
			if c*each+p < changed {
				return rating
			}
			return "TV-G"
		})
		if _, err := s.ImportSource(t.Context(), Source{ID: "big", Name: "big", Playlist: m3u, Guide: xml}); err != nil {
			t.Fatal(err)
		}
	}
	refresh("TV-G")
	for _, q := range []string{
		`CREATE TABLE test_writes(kind TEXT)`,
		`CREATE TRIGGER test_insert AFTER INSERT ON livetv_airings BEGIN INSERT INTO test_writes VALUES('insert'); END`,
		`CREATE TRIGGER test_update AFTER UPDATE ON livetv_airings BEGIN INSERT INTO test_writes VALUES('update'); END`,
		`CREATE TRIGGER test_delete AFTER DELETE ON livetv_airings BEGIN INSERT INTO test_writes VALUES('delete'); END`,
	} {
		if _, err := s.o.DB.ExecContext(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	refresh("TV-MA")
	if n, all := count(`SELECT COUNT(*) FROM test_writes WHERE kind='update'`), count(`SELECT COUNT(*) FROM test_writes`); n != changed || all != changed {
		t.Fatalf("a refresh with %d changes updated %d programmes with %d writes", changed, n, all)
	}
	if n := count(`SELECT COUNT(*) FROM livetv_active_airings WHERE source_id='big'`); n != channels*each {
		t.Fatalf("%d programmes shown, want %d", n, channels*each)
	}
}

// A provider that moves its times replaces every airing. At no moment of the
// refresh has a channel two airings at one time: what is on now decides what a
// viewer with limits may watch. A channel somebody watches comes first, and
// what a viewer may see counts as changed once for all airings, at the end.
func TestMovedTimesNeverStandBesideTheOldOnes(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Hour)
	s, count := guideCleanupFixture(t, nil)
	const channels, each = 4, 130 // more than one turn for a channel
	guide := func(moved time.Duration) (string, string) {
		return bigGuide(base.Add(moved), channels, each, func(int, int) string { return "TV-G" })
	}
	refresh := func(moved time.Duration) {
		t.Helper()
		m3u, xml := guide(moved)
		if _, err := s.ImportSource(t.Context(), Source{ID: "big", Name: "big", Playlist: m3u, Guide: xml}); err != nil {
			t.Fatal(err)
		}
	}
	const (
		epoch   = `SELECT generation FROM viewer_policy_generation WHERE id=1`
		doubled = `SELECT COUNT(*) FROM livetv_airings a JOIN livetv_airings b
			ON b.channel=a.channel AND b.start_ms>a.start_ms AND b.start_ms<a.end_ms`
	)
	refresh(0)
	waitFirstLook(s)
	before := count(epoch)
	refresh(0)
	if after := count(epoch); after != before {
		t.Fatalf("an unchanged guide moved the viewer policy from %d to %d", before, after)
	}
	refresh(5 * time.Minute)
	// One step for the source, whose uploaded guide is another one, and one
	// for all its airings.
	if after := count(epoch); after != before+2 {
		t.Fatalf("a changed guide moved the viewer policy from %d to %d, want two steps", before, after)
	}

	_, xml := guide(10 * time.Minute)
	g, err := ParseXMLTV(strings.NewReader(xml))
	if err != nil {
		t.Fatal(err)
	}
	plan := planProgrammes(g.Programmes)
	ordered := []string{}
	turns := 0
	write := func(_ int, write func(*sql.Tx) error) error {
		tx, err := s.o.DB.BeginTx(t.Context(), nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err := write(tx); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		turns++
		if n := count(doubled); n != 0 {
			t.Fatalf("after turn %d, %d airings overlap the next one", turns, n)
		}
		var channel string
		if err := s.o.DB.QueryRowContext(t.Context(), `SELECT channel_id FROM livetv_active_airings
			WHERE start_ms=? ORDER BY channel_id LIMIT 1`, base.Add(10*time.Minute).UnixMilli()).Scan(&channel); err != nil {
			return err
		}
		ordered = append(ordered, channel)
		return nil
	}
	first := g.Programmes[len(g.Programmes)-1].ChannelID
	got, err := guideImport{source: "big", form: guideForm{lean: true}, plan: plan, now: base, first: map[string]bool{first: true}}.
		apply(t.Context(), s.o.DB, write, fixedGuideBatch(40), 100)
	if err != nil {
		t.Fatal(err)
	}
	if got.ProgrammesWritten != channels*each || got.ProgrammesDeleted != channels*each || turns < 2*channels {
		t.Fatalf("wrote %+v in %d turns", got, turns)
	}
	if ordered[0] != first {
		t.Fatalf("channel %q was written before the watched %q", ordered[0], first)
	}
	if n := count(storedProgrammes); n != channels*each {
		t.Fatalf("%d programmes stored, want %d", n, channels*each)
	}
}

// A refresh that is killed after any of its turns has told nobody what it
// changed. The next one does, also when it finds nothing left to write.
func TestKilledRefreshIsSignalledByTheNext(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Hour)
	s, count := guideCleanupFixture(t, nil)
	const epoch = `SELECT generation FROM viewer_policy_generation WHERE id=1`
	m3u, xml := bigGuide(base, 2, 50, func(int, int) string { return "TV-G" })
	src := Source{ID: "big", Name: "big", Playlist: m3u, Guide: xml}
	refresh := func() {
		t.Helper()
		if _, err := s.ImportSource(t.Context(), src); err != nil {
			t.Fatal(err)
		}
	}
	refresh()
	waitFirstLook(s)
	g, err := ParseXMLTV(strings.NewReader(xml))
	if err != nil {
		t.Fatal(err)
	}
	killed := errors.New("killed")
	for stop, cut := 1, true; cut; stop++ {
		// Every row differs from what the provider sends.
		if _, err := s.o.DB.ExecContext(t.Context(), `UPDATE livetv_airings SET data=data||' '`); err != nil {
			t.Fatal(err)
		}
		plan := planProgrammes(g.Programmes)
		before, turns := count(epoch), 0
		write := markGuideWrites(t.Context(), func(_ int, write func(*sql.Tx) error) error {
			if turns++; turns > stop {
				return killed
			}
			tx, err := s.o.DB.BeginTx(t.Context(), nil)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			if err := write(tx); err != nil {
				return err
			}
			return tx.Commit()
		}, "big")
		_, err = guideImport{source: "big", form: guideForm{lean: true}, plan: plan, now: base}.apply(t.Context(), s.o.DB, write, fixedGuideBatch(30), 100)
		if cut = err != nil; cut && !errors.Is(err, killed) {
			t.Fatal(err)
		}
		if n := count(epoch); n != before {
			t.Fatalf("a refresh signalled before its end, after turn %d", stop)
		}
		refresh()
		if n := count(epoch); n != before+1 {
			t.Fatalf("a refresh killed after turn %d was signalled %d times", stop, n-before)
		}
		if n := count(`SELECT COUNT(*) FROM livetv_source_refresh WHERE id LIKE 'unsignalled-guide:%'`); n != 0 {
			t.Fatalf("%d marks left", n)
		}
	}
	before := count(epoch)
	if err := s.signalUnfinishedGuides(t.Context()); err != nil || count(epoch) != before {
		t.Fatalf("a start signalled without a mark, %v", err)
	}
	if _, err := s.o.DB.ExecContext(t.Context(), `INSERT INTO livetv_source_refresh(id,updated_ms) VALUES('unsignalled-guide:big',0)`); err != nil {
		t.Fatal(err)
	}
	if err := s.signalUnfinishedGuides(t.Context()); err != nil || count(epoch) != before+1 {
		t.Fatalf("a start did not signal a killed refresh, %v", err)
	}
}

// The guide of a deleted source, whose removal a restart cut off, goes after
// the next start, also when no channel is left.
func TestRemovedGuideGoesAfterRestart(t *testing.T) {
	db := store.OpenTest(t)
	if store.DialectOf(db) != store.SQLite {
		t.Skip("PostgreSQL removes a source with its guide")
	}
	for at := range int64(3 * guideImportBatch) {
		if _, err := livetvtest.InsertAiring(t.Context(), db, removedAirings+"1:gone", "ch", at, at+1, "{}"); err != nil {
			t.Fatal(err)
		}
	}
	waitGuideCleanup(t, testService(t, Options{DB: db}))
	var n int
	if err := db.QueryRowContext(t.Context(), storedProgrammes).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d programmes left, %v", n, err)
	}
}

// The write-ahead log is over its budget and can't be cut. Beside an announced read
// of the whole database, as a backup's, and as a source's first guide, a large import
// waits only a short while in all, and then writes on in small batches while the log is
// not too large. Any other writes nothing until the log is cut, and stops when its own
// time is over.
func TestGuideImportWaitsForTheLog(t *testing.T) {
	small := guideLogRule{wait: guideImportLogWait, most: guideImportLogMost}
	large := guideLogRule{wait: guideImportLogWait, most: 1} // any log is too large
	first := func(r guideLogRule) guideLogRule { r.first = true; return r }
	synctest.Test(t, func(t *testing.T) {
		ctx := store.WithSQLiteBackgroundWriter(t.Context())
		db, err := store.Open(ctx, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		s := testService(t, Options{DB: db})
		reader, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Rollback()
		var n int
		if err := reader.QueryRowContext(ctx, storedProgrammes).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `CREATE TABLE test_log AS SELECT zeroblob(66*1024*1024) AS filler`); err != nil {
			t.Fatal(err)
		}
		short, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		if store.WaitWALBudget(short, db) == nil {
			t.Fatal("the log is not held")
		}

		const programmes = 3 * guideImportBatch
		type importing struct {
			name string
			stop context.CancelFunc
			size func() int
			done chan error
		}
		start := func(name string, rule guideLogRule) importing {
			t.Helper()
			if _, err := db.ExecContext(ctx, `INSERT INTO livetv_sources(id,data) VALUES(?,'{}')`, name); err != nil {
				t.Fatal(err)
			}
			own, stop := context.WithCancel(ctx)
			t.Cleanup(stop)
			write, size := s.sqliteGuideWriter(own, name, rule)
			im := importing{name, stop, size, make(chan error, 1)}
			go func() {
				im.done <- writeGuideRows(write, size, make([]struct{}, programmes), func(tx *sql.Tx, rows []struct{}) error {
					_, err := tx.ExecContext(ctx, `INSERT INTO livetv_programmes(source_id,channel_id,start_ms,end_ms,data)
						WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?2)
						SELECT ?1,'ch',i+(SELECT COUNT(*) FROM livetv_programmes WHERE source_id=?1),0,'{}' FROM n`, name, len(rows))
					return err
				}, nil)
			}()
			return im
		}
		stored := func(im importing, want int) {
			t.Helper()
			if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM livetv_programmes WHERE source_id=?`, im.name).Scan(&n); err != nil || n != want {
				t.Errorf("%s: %d programmes stored, want %d (%v)", im.name, n, want, err)
			}
		}
		// Whoever may write on does so after its wait, in small batches.
		goesOn := func(im importing) {
			t.Helper()
			if err := <-im.done; err != nil {
				t.Errorf("%s: %v", im.name, err)
			}
			if im.size() > guideImportStartRows {
				t.Errorf("%s: batches of %d", im.name, im.size())
			}
			stored(im, programmes)
		}
		outOfTime := func(im importing) {
			t.Helper()
			im.stop()
			if err := <-im.done; !errors.Is(err, context.Canceled) {
				t.Errorf("%s: %v when its time was over", im.name, err)
			}
			stored(im, 0)
		}

		ended := start("not when it ended", guideLogRule{})
		if err := <-ended.done; err != nil {
			t.Error(err)
		}
		stored(ended, programmes)
		end := store.BeginLongRead(db, "test")
		goesOn(start("beside a backup", small))
		backupLarge := start("beside a backup, too large", large)
		time.Sleep(20 * time.Minute)
		outOfTime(backupLarge)
		end()

		over := start("a refresh out of time", small)
		firstOver := start("a first guide, too large, out of time", first(large))
		refresh := start("a refresh", small)
		firstLarge := start("a first guide, too large", first(large))
		began := time.Now()
		goesOn(start("a first guide", first(small)))
		if waited := time.Since(began); waited < guideImportLogWait {
			t.Errorf("a first guide waited only %s", waited)
		}
		time.Sleep(20 * time.Minute)
		outOfTime(over)
		outOfTime(firstOver)
		stored(refresh, 0)
		stored(firstLarge, 0)

		_ = reader.Rollback() // the log is cut
		for _, im := range []importing{refresh, firstLarge} {
			if err := <-im.done; err != nil {
				t.Errorf("%s: %v", im.name, err)
			}
			stored(im, programmes)
		}
	})
}

// A refresh that is stopped before it is through has not worked for nothing: the next
// one writes only what is missing.
func TestStoppedGuideRefreshGoesOnWhereItWas(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Hour)
	s, count := guideCleanupFixture(t, nil)
	if store.DialectOf(s.o.DB) != store.SQLite {
		t.Skip("PostgreSQL waits for no log")
	}
	exec := func(query string) {
		t.Helper()
		if _, err := s.o.DB.ExecContext(t.Context(), query); err != nil {
			t.Fatal(err)
		}
	}
	m3u, xml := bigGuide(base, 10, 100, func(int, int) string { return "TV-G" })
	src := Source{ID: "big", Name: "big", Playlist: m3u, Guide: xml}
	const stored = `SELECT COUNT(*) FROM livetv_airings`
	exec(`CREATE TRIGGER out_of_time BEFORE INSERT ON livetv_airings WHEN (SELECT COUNT(*) FROM livetv_airings)>=600 BEGIN SELECT RAISE(ABORT,'out of time'); END`)
	if _, err := s.ImportSource(t.Context(), src); err == nil {
		t.Fatal("the refresh wasn't stopped")
	}
	first := count(stored)
	if first == 0 || first >= 1000 {
		t.Fatalf("%d of 1000 programmes stored when it was stopped", first)
	}
	exec(`DROP TRIGGER out_of_time`)
	exec(`CREATE TABLE written(n INTEGER)`)
	exec(`CREATE TRIGGER written_new AFTER INSERT ON livetv_airings BEGIN INSERT INTO written VALUES(1); END`)
	exec(`CREATE TRIGGER written_again AFTER UPDATE ON livetv_airings BEGIN INSERT INTO written VALUES(1); END`)
	if _, err := s.ImportSource(t.Context(), src); err != nil {
		t.Fatal(err)
	}
	if all, written := count(stored), count(`SELECT COUNT(*) FROM written`); all != 1000 || written != 1000-first {
		t.Fatalf("%d of 1000 programmes, %d written by the second refresh, %d were there", all, written, first)
	}
}
