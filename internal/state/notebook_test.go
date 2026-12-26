package state

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// notebookServer is a server on a data directory, as often as it is started.
type notebookServer struct {
	t      *testing.T
	dir    string
	db     *sql.DB
	s      *State
	report NotebookReport

	trouble atomic.Pointer[error]
}

func startNotebookServer(t *testing.T, dir string) *notebookServer {
	t.Helper()
	n := openNotebookServer(t, dir)
	go n.s.pending.run()
	return n
}

// openNotebookServer leaves the queue's worker out.
func openNotebookServer(t *testing.T, dir string) *notebookServer {
	t.Helper()
	n := &notebookServer{t: t, dir: dir}
	var err error
	if n.db, err = store.OpenPath(context.Background(), filepath.Join(dir, "watch.db")); err != nil {
		t.Fatal(err)
	}
	if _, err := n.db.Exec(`CREATE TABLE IF NOT EXISTS catalog_meta (k TEXT PRIMARY KEY, v TEXT NOT NULL DEFAULT '')`); err != nil {
		t.Fatal(err)
	}
	if _, err := n.db.Exec(`CREATE TABLE IF NOT EXISTS dismissed (user_id INTEGER, item_key INTEGER)`); err != nil {
		t.Fatal(err)
	}
	n.s = New(n.db, Options{})
	n.s.pending = idlePendingWrites(n.s)
	n.s.SetDismissedRestorer(func(ctx context.Context, tx *sql.Tx, user int64, key core.RatingKey) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM dismissed WHERE user_id=? AND item_key=?`, user, key)
		return err
	})
	if n.report, err = n.s.ReplayNotebook(context.Background(), dir, func(err error) { n.trouble.Store(&err) }); err != nil {
		t.Fatal(err)
	}
	return n
}

// hold keeps SQLite's writer from the server.
func (n *notebookServer) hold() (release func()) {
	n.t.Helper()
	tx, err := n.db.BeginTx(context.Background(), nil)
	if err != nil {
		n.t.Fatal(err)
	}
	return func() { _ = tx.Rollback() }
}

// kill ends the server as the end of its process does: nothing is written any more.
// What it has said is there on the disk stays there.
func (n *notebookServer) kill() (dir string) {
	n.t.Helper()
	dir = n.t.TempDir()
	for _, name := range []string{"watch.db", "watch.db-wal", NotebookName} {
		if data, err := os.ReadFile(filepath.Join(n.dir, name)); err == nil {
			if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
				n.t.Fatal(err)
			}
		}
	}
	return dir
}

func (n *notebookServer) idle() {
	if idle := n.s.WatchWritesIdle(); idle != nil {
		<-idle
	}
}

func (n *notebookServer) stop() {
	n.t.Helper()
	if err := n.s.Close(context.Background()); err != nil {
		n.t.Error(err)
	}
	if err := n.db.Close(); err != nil {
		n.t.Error(err)
	}
}

// rows is all that watching has left in the database.
func (n *notebookServer) rows() string {
	n.t.Helper()
	var out []string
	for _, query := range []string{
		`SELECT 'watch '||user_id||' '||rating_key||' seen '||view_count||' at '||view_offset_ns||' rated '||user_rating||' '||(rating_at<>0) FROM state_watch ORDER BY user_id,rating_key`,
		`SELECT 'history '||user_id||' '||rating_key||' '||completed||' '||view_type FROM state_history ORDER BY user_id,rating_key,viewed_at`,
		`SELECT 'removed '||item_key FROM state_continue_hidden ORDER BY item_key`,
		`SELECT 'dismissed '||item_key FROM dismissed ORDER BY item_key`,
		`SELECT 'journal '||rating_key||' '||aspect||' '||kind FROM state_sync_journal ORDER BY rating_key,aspect,kind`,
	} {
		rows, err := n.db.Query(query)
		if err != nil {
			n.t.Fatal(err)
		}
		for rows.Next() {
			var row string
			if err := rows.Scan(&row); err != nil {
				n.t.Fatal(err)
			}
			out = append(out, row)
		}
		rows.Close()
	}
	return strings.Join(out, "\n")
}

// notebookSaves is a save of every kind. Those that give a position return before it
// is written down for as long as nothing stands (notebookAfter).
var notebookSaves = map[string]func(context.Context, *State) error{
	"position": func(ctx context.Context, s *State) error {
		return s.Progress(ctx, 1, core.MovieKey(1), 20*time.Minute, time.Hour, "stopped")
	},
	"seen to the end": func(ctx context.Context, s *State) error {
		return s.Progress(WithOrigin(ctx, Origin{Surface: "vela", ClientID: "tv", HistoryTitle: &core.Title{Title: "Ein schöner Film"}}), 1, core.MovieKey(2), 59*time.Minute, time.Hour, "stopped")
	},
	"watched in Plex": func(ctx context.Context, s *State) error {
		return s.ScrobbleTree(ctx, 1, core.EpisodeKey(9, 1, 2), []core.RatingKey{core.EpisodeKey(9, 1, 2)}, true)
	},
	"watched in Jellyfin, unwatched, watched": func(ctx context.Context, s *State) error {
		for _, mark := range []func(context.Context, int64, core.RatingKey) error{s.Scrobble, s.Unscrobble, s.Scrobble} {
			if err := mark(ctx, 1, core.MovieKey(3)); err != nil {
				return err
			}
		}
		return nil
	},
	"rated": func(ctx context.Context, s *State) error { return s.RateExact(ctx, 1, core.MovieKey(4), 8) },
	"rating cleared": func(ctx context.Context, s *State) error {
		return s.RateExact(ctx, 1, core.MovieKey(5), -1)
	},
	"back into Continue":  func(ctx context.Context, s *State) error { return s.RestoreContinue(ctx, 1, core.MovieKey(6)) },
	"back into Discovery": func(ctx context.Context, s *State) error { return s.RestoreDismissed(ctx, 1, core.MovieKey(6)) },
}

func (n *notebookServer) before() {
	n.t.Helper()
	if err := n.s.RateExact(context.Background(), 1, core.MovieKey(5), 3); err != nil {
		n.t.Fatal(err)
	}
	for _, query := range []string{`INSERT INTO state_continue_hidden(user_id,item_key) VALUES(1,?)`, `INSERT INTO dismissed(user_id,item_key) VALUES(1,?)`} {
		if _, err := n.db.Exec(query, core.MovieKey(6)); err != nil {
			n.t.Fatal(err)
		}
	}
	n.idle()
}

// written waits for the queue to stand and for all that is in it to be in the file.
func (n *notebookServer) written() {
	n.t.Helper()
	for n.s.pending.unwritten(0) {
		time.Sleep(time.Millisecond)
	}
}

// A server that ends in the middle, while an index holds the writer, has stored every
// save after its next start, once: also when it had stored it and ended before the
// notebook could be emptied.
func TestSavesOutliveTheEndOfTheProcess(t *testing.T) {
	ctx := t.Context()
	for name, save := range notebookSaves {
		t.Run(name, func(t *testing.T) {
			n := startNotebookServer(t, t.TempDir())
			n.before()
			none := n.rows()
			release := n.hold()
			if err := save(ctx, n.s); err != nil {
				t.Fatal(err)
			}
			n.written()
			waiting := n.kill()
			file, err := os.ReadFile(filepath.Join(waiting, NotebookName))
			if err != nil {
				t.Fatal(err)
			}
			release()
			n.idle()
			stored := n.rows()
			if stored == none {
				t.Fatal("the save changes nothing")
			}
			done := n.kill()
			n.stop()

			after := startNotebookServer(t, waiting)
			if after.report.Waiting == 0 {
				t.Error("nothing is taken up")
			}
			after.idle()
			if got := after.rows(); got != stored {
				t.Errorf("after the end while it waits\n%s\nwithout\n%s", got, stored)
			}
			after.stop()

			// The line of what is stored is still there.
			if err := os.WriteFile(filepath.Join(done, NotebookName), file, 0o600); err != nil {
				t.Fatal(err)
			}
			again := startNotebookServer(t, done)
			again.idle()
			if got := again.rows(); got != stored {
				t.Errorf("after the end between storing and emptying\n%s\nwithout\n%s", got, stored)
			}
			again.stop()
		})
	}
}

// What was given last counts, also when only a part of it had been written down, and
// nothing waiting goes over what is newer.
func TestOlderLinesDontComeBack(t *testing.T) {
	ctx := t.Context()
	n := startNotebookServer(t, t.TempDir())
	film := core.MovieKey(1)
	release := n.hold()
	if err := n.s.RateExact(ctx, 1, film, 8); err != nil {
		t.Fatal(err)
	}
	if err := n.s.Scrobble(ctx, 1, film); err != nil {
		t.Fatal(err)
	}
	n.written()
	file, err := os.ReadFile(filepath.Join(n.dir, NotebookName))
	if err != nil {
		t.Fatal(err)
	}
	release()
	n.idle()
	// Cleared and unwatched later, directly: neither leaves a time to compare with.
	if err := n.s.RateExact(ctx, 1, film, -1); err != nil {
		t.Fatal(err)
	}
	if err := n.s.ClearWatchHistory(ctx, 1, nil); err != nil {
		t.Fatal(err)
	}
	stored := n.rows()
	dir := n.kill()
	n.stop()
	if err := os.WriteFile(filepath.Join(dir, NotebookName), file, 0o600); err != nil {
		t.Fatal(err)
	}
	after := startNotebookServer(t, dir)
	defer after.stop()
	after.idle()
	if got := after.rows(); got != stored || after.report.Waiting != 0 {
		t.Errorf("%d lines taken up, now\n%s\nbefore\n%s", after.report.Waiting, got, stored)
	}
}

// Losing the power leaves any part of what was not synced. Whatever is cut off or
// torn, the server starts, and has what came before it.
func TestNotebookCutAtEveryByte(t *testing.T) {
	path := filepath.Join(t.TempDir(), NotebookName)
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	b := &notebook{p: &pendingWrites{s: &State{}}, file: file, id: "here", flush: make(chan struct{}, 1)}
	line := func(i int, title string) noteLine {
		w := pendingWrite{seq: uint64(i), kind: watchProgress, progress: progressWrite{kind: watchProgress, at: time.Unix(int64(i), 0), state: "stopped"}}
		w.progress.origin.HistoryTitle = &core.Title{Title: title}
		return newNoteLine(progressKey{user: 1, key: core.MovieKey(int64(i))}, w)
	}
	// An earlier use has left more lines than there are now.
	var old []noteLine
	for i := range 40 {
		old = append(old, line(100+i, "old"))
	}
	if err := b.append(old); err != nil {
		t.Fatal(err)
	}
	if err := b.begin(); err != nil {
		t.Fatal(err)
	}
	var ends []int64
	for i, title := range []string{"a", strings.Repeat("long ", 2000), "c", "d", "e"} {
		if err := b.append([]noteLine{line(1+i, title)}); err != nil {
			t.Fatal(err)
		}
		ends = append(ends, b.at)
	}
	whole, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	numbers := func(data []byte) (out []uint64) {
		t.Helper()
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		lines, _, err := readNotebookFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range lines {
			out = append(out, l.Number)
		}
		return out
	}
	last := int(ends[4])
	for cut := range last + 1 {
		if cut > int(ends[0])+20 && cut < int(ends[1])-20 {
			continue // the middle of the long one
		}
		var want []uint64
		for i, end := range ends {
			if cut >= int(end) {
				want = append(want, uint64(1+i))
			}
		}
		// Cut off, with zeros behind, and with rubbish.
		junk := slices.Clone(whole)
		for i := cut; i < last; i++ {
			junk[i] ^= 0x5a
		}
		for _, data := range [][]byte{whole[:cut], append(slices.Clone(whole[:cut]), make([]byte, last)...), junk} {
			got := numbers(data)
			if cut < notebookHead && len(got) == 5 {
				continue // the end of the head holds nothing
			}
			if !slices.Equal(got, want) {
				t.Fatalf("cut at %d of %d: %v, want %v", cut, last, got, want)
			}
		}
	}
}

// Where the file is full the last places are for marks, and it is said. When nothing
// waits any more it is as good as new.
func TestFullNotebook(t *testing.T) {
	ctx := t.Context()
	n := startNotebookServer(t, t.TempDir())
	release := n.hold()
	title := &core.Title{Title: strings.Repeat("x", 200_000)}
	report := func(minutes int) {
		t.Helper()
		if err := n.s.Progress(WithOrigin(ctx, Origin{HistoryTitle: title}), 1, core.MovieKey(1), time.Duration(minutes)*time.Minute, 100*time.Hour, "playing"); err != nil {
			t.Fatal(err)
		}
	}
	const fit = (notebookSize - notebookMarks) / 200_000
	for i := range fit + 5 {
		report(1 + i)
		if i < fit-2 {
			n.written()
		}
	}
	for n.trouble.Load() == nil {
		time.Sleep(time.Millisecond)
	}
	if err := *n.trouble.Load(); !errors.Is(err, errNotebookFull) {
		t.Errorf("said: %v", err)
	}
	if err := n.s.RateExact(ctx, 1, core.MovieKey(2), 8); err != nil {
		t.Fatal(err)
	}
	full := n.kill()
	lines, _, err := readNotebookFile(filepath.Join(full, NotebookName))
	if err != nil || len(lines) == 0 || lines[len(lines)-1].Own != watchRating {
		t.Errorf("%d lines, the last is not the rating, %v", len(lines), err)
	}
	info, err := os.Stat(filepath.Join(n.dir, NotebookName))
	if err != nil || info.Size() != notebookSize {
		t.Errorf("%v, %v", info, err)
	}
	release()
	n.idle()
	for *n.trouble.Load() != nil {
		time.Sleep(time.Millisecond)
	}
	release = n.hold()
	if err := n.s.RateExact(ctx, 1, core.MovieKey(3), 7); err != nil {
		t.Fatal(err)
	}
	dir := n.kill()
	release()
	n.stop()
	if lines, _, err := readNotebookFile(filepath.Join(n.dir, NotebookName)); err != nil || len(lines) != 0 {
		t.Fatalf("%d lines after an orderly stop, %v", len(lines), err)
	}
	after := startNotebookServer(t, dir)
	defer after.stop()
	if after.report.Waiting != 1 {
		t.Errorf("%d saves come back, want the one", after.report.Waiting)
	}
}

// Lines count only for the database they were written beside, and only while no older
// version has run in between. They are never thrown away without a word.
func TestLinesOfAnotherDatabaseOrVersion(t *testing.T) {
	ctx := t.Context()
	waiting := func() string {
		n := startNotebookServer(t, t.TempDir())
		release := n.hold()
		if err := n.s.RateExact(ctx, 1, core.MovieKey(1), 8); err != nil {
			t.Fatal(err)
		}
		dir := n.kill()
		release()
		n.stop()
		return dir
	}
	check := func(name, dir string, want NotebookReport) {
		t.Helper()
		n := startNotebookServer(t, dir)
		if n.report != want {
			t.Errorf("%s: %+v, want %+v", name, n.report, want)
		}
		n.idle()
		if got := strings.Contains(n.rows(), "rated 8"); got != (want.Waiting > 0) {
			t.Errorf("%s: applied %t", name, got)
		}
		if _, err := n.db.Exec(`DELETE FROM state_watch`); err != nil {
			t.Fatal(err)
		}
		n.stop()
	}
	replace := func(dir, name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	read := func(dir, name string) []byte {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	dir := waiting()
	check("the same", dir, NotebookReport{Waiting: 1})
	check("once more", dir, NotebookReport{})

	dir = waiting()
	aside := filepath.Join(dir, notebookAside)
	first := read(waiting(), NotebookName)
	replace(dir, NotebookName, first)
	check("another database's", dir, NotebookReport{Aside: aside, AsideSaves: 1})

	// It goes back to an older version, twice.
	replace(dir, NotebookName, first)
	for range 2 {
		if err := SetAsideNotebook(dir); err != nil {
			t.Fatal(err)
		}
	}
	check("an older version has run", dir, NotebookReport{Aside: aside + ", " + aside + ".2", AsideSaves: 2})
	check("once more", dir, NotebookReport{Aside: aside + ", " + aside + ".2", AsideSaves: 2})

	dir = waiting()
	aside = filepath.Join(dir, notebookAside)
	newer := read(dir, NotebookName)
	at := bytes.Index(newer, []byte(`"version":1`)) + len(`"version":`)
	newer[at]++
	size := int(binary.LittleEndian.Uint32(newer[len(notebookMagic):]))
	binary.LittleEndian.PutUint32(newer[len(notebookMagic)+4:], frameSum(0, newer[len(notebookMagic)+8:][:size]))
	replace(dir, NotebookName, newer)
	check("a newer version's", dir, NotebookReport{Aside: aside})
	check("once more", dir, NotebookReport{Aside: aside})
	if !bytes.Equal(read(dir, notebookAside), newer) {
		t.Error("not kept as it was")
	}

	dir = waiting()
	for _, name := range []string{"watch.db", "watch.db-wal"} {
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	check("the database was deleted", dir, NotebookReport{Aside: filepath.Join(dir, notebookAside), AsideSaves: 1})

	// A backup is restored and doesn't start: the database is the old one again.
	dir = waiting()
	for range 2 {
		if err := HoldNotebook(dir); err != nil {
			t.Fatal(err)
		}
	}
	check("the restored one starts", dir, NotebookReport{})
	if err := ReleaseNotebook(dir, true); err != nil {
		t.Fatal(err)
	}
	check("the original is back", dir, NotebookReport{Waiting: 1})
	if err := ReleaseNotebook(dir, false); err != nil {
		t.Fatal(err)
	}

	// It is back, but the server ended before its saves were. The folder's name is one
	// that means something in a pattern.
	dir = filepath.Join(t.TempDir(), "data [1]")
	if err := os.Rename(waiting(), dir); err != nil {
		t.Fatal(err)
	}
	if err := HoldNotebook(dir); err != nil {
		t.Fatal(err)
	}
	if err := SetAsideHeldNotebook(dir); err != nil {
		t.Fatal(err)
	}
	check("nobody knows of the restore", dir, NotebookReport{Aside: filepath.Join(dir, notebookAside), AsideSaves: 1})
}

// Nobody is answered while their save is only on its way into the file.
func TestAnswerWaitsForTheLine(t *testing.T) {
	ctx := t.Context()
	n := startNotebookServer(t, t.TempDir())
	defer n.stop()
	defer n.hold()()
	p := n.s.pending
	k := progressKey{1, core.MovieKey(1), watchRating}
	if _, err := p.put(k, pendingWrite{kind: watchRating, rating: 8}); err != nil {
		t.Fatal(err)
	}
	b := p.book.Load()
	for !p.standsInLine() || p.unwritten(0) {
		time.Sleep(time.Millisecond)
	}
	// The append hangs: what is on its way has begun and isn't written.
	p.mu.Lock()
	w := p.entries[k]
	w.note = noteBegun
	p.entries[k] = w
	p.mu.Unlock()
	answered := make(chan struct{})
	go func() {
		p.writeDown(ctx, true)
		close(answered)
	}()
	for range 5 {
		b.mu.Lock()
		turn := b.turn
		b.mu.Unlock()
		b.look()
		<-turn
		select {
		case <-answered:
			t.Fatal("answered before the line was written")
		default:
		}
	}
	p.noted(newNoteLine(k, w), noteWritten)
	b.look()
	<-answered
}

// A mark can grow while its beginning is being stored. Whenever the server ends,
// nothing of it counts twice.
func TestGrowingChainIsStoredOnce(t *testing.T) {
	ctx := t.Context()
	film := core.MovieKey(1)
	watch := func(s *State) error { return s.Scrobble(ctx, 1, film) }
	finish := func(s *State) error {
		return s.Progress(WithOrigin(ctx, Origin{Surface: "vela", ClientID: "tv", SessionID: "one"}), 1, film, 59*time.Minute, time.Hour, "stopped")
	}
	next := func(s *State) error {
		return s.Progress(WithOrigin(ctx, Origin{Surface: "plex", ClientID: "phone", SessionID: "two"}), 1, film, 20*time.Minute, time.Hour, "playing")
	}
	for name, saves := range map[string][2]func(*State) error{
		"watched, watched again":           {watch, watch},
		"watched, unwatched":               {watch, func(s *State) error { return s.Unscrobble(ctx, 1, film) }},
		"seen to the end, watched":         {finish, watch},
		"seen to the end, begun once more": {finish, next},
		"watched, begun once more":         {watch, next},
	} {
		t.Run(name, func(t *testing.T) {
			n := startNotebookServer(t, t.TempDir())
			var turn int
			var between string
			n.s.SetJournalGate(func(context.Context, *sql.Tx, int64) (int64, bool, error) {
				switch turn++; turn {
				case 1: // the first is being stored
					if err := saves[1](n.s); err != nil {
						t.Error(err)
					}
					n.written()
				case 2: // the second is; what was stored of it is in the database
					between = n.kill()
				}
				return 0, true, nil
			})
			release := n.hold()
			if err := saves[0](n.s); err != nil {
				t.Fatal(err)
			}
			n.written()
			release()
			n.idle()
			stored := n.rows()
			n.stop()
			if between == "" {
				t.Fatal("the second was not stored by itself")
			}
			after := startNotebookServer(t, between)
			defer after.stop()
			after.s.SetJournalGate(func(context.Context, *sql.Tx, int64) (int64, bool, error) { return 0, true, nil })
			after.idle()
			if got := after.rows(); got != stored {
				t.Errorf("%d taken up\n%s\nwithout the end\n%s", after.report.Waiting, got, stored)
			}
		})
	}
}

// A mark that is stored directly takes what waits before it along. The queue never
// stores that, and still nothing of it comes back.
func TestDirectMarkTakesAWaitingSaveAlong(t *testing.T) {
	ctx := t.Context()
	n := openNotebookServer(t, t.TempDir())
	film := core.MovieKey(1)
	if err := n.s.Scrobble(ctx, 1, film); err != nil {
		t.Fatal(err)
	}
	n.written()
	if err := n.s.ScrobbleMany(ctx, 1, []core.RatingKey{film}); err != nil {
		t.Fatal(err)
	}
	stored := n.rows()
	dir := n.kill()
	go n.s.pending.run()
	n.idle()
	n.stop()
	if lines, _, err := readNotebookFile(filepath.Join(dir, NotebookName)); err != nil || len(lines) != 1 {
		t.Fatalf("%d lines at the end, %v", len(lines), err)
	}
	after := startNotebookServer(t, dir)
	defer after.stop()
	after.idle()
	if got := after.rows(); got != stored {
		t.Errorf("now\n%s\nbefore\n%s", got, stored)
	}
}

// Where the database can't take a save when the server stops, a full disk for one, it
// is there at the next start.
func TestSavesOutliveAStopThatCannotStoreThem(t *testing.T) {
	ctx := t.Context()
	n := startNotebookServer(t, t.TempDir())
	release := n.hold()
	for i := range 3 {
		if err := n.s.Progress(ctx, 1, core.MovieKey(int64(1+i)), 20*time.Minute, time.Hour, "stopped"); err != nil {
			t.Fatal(err)
		}
	}
	n.written()
	brief, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	if err := n.s.Close(brief); err == nil {
		t.Fatal("stored behind a held writer")
	}
	dir := n.kill()
	release()
	n.db.Close()
	after := startNotebookServer(t, dir)
	defer after.stop()
	after.idle()
	if got := strings.Count(after.rows(), fmt.Sprint("at ", int64(20*time.Minute))); got != 3 {
		t.Errorf("%d of 3 positions stored:\n%s", got, after.rows())
	}
}

// On a free writer nothing is written down.
func TestNotebookStaysEmptyBesideAFreeWriter(t *testing.T) {
	ctx := t.Context()
	n := startNotebookServer(t, t.TempDir())
	defer n.stop()
	for i := range 20 {
		if err := n.s.RateExact(ctx, 1, core.MovieKey(int64(1+i)), 7); err != nil {
			t.Fatal(err)
		}
	}
	file, err := os.Open(filepath.Join(n.dir, NotebookName))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	data, err := io.ReadAll(file)
	if err != nil || len(bytes.Trim(data, "\x00")) != 0 {
		t.Errorf("%d bytes, %v", len(bytes.Trim(data, "\x00")), err)
	}
}

// Clearing the history waits for the writer, too. What the viewer watches meanwhile is
// taken, stays, and outlives the server's end; what waited before it does not come back.
func TestClearedHistoryKeepsWhatCameAfterIt(t *testing.T) {
	ctx := t.Context()
	n := startNotebookServer(t, t.TempDir())
	before, both, after := core.MovieKey(1), core.MovieKey(2), core.MovieKey(3)
	if err := n.s.Scrobble(ctx, 1, before); err != nil {
		t.Fatal(err)
	}
	n.idle()
	release := n.hold()
	for _, film := range []core.RatingKey{before, both} {
		if err := n.s.Scrobble(ctx, 1, film); err != nil {
			t.Fatal(err)
		}
	}
	if err := n.s.RateExact(ctx, 1, both, 7); err != nil {
		t.Fatal(err)
	}
	// Twice: the second one is not over when the first is.
	cleared := make(chan error, 2)
	p := n.s.pending
	for asked := 1; asked <= 2; asked++ {
		go func() { cleared <- n.s.ClearWatchHistory(ctx, 1, nil) }()
		for held := 0; held < asked; {
			time.Sleep(time.Millisecond)
			p.mu.Lock()
			held = len(p.held[1])
			p.mu.Unlock()
		}
	}
	for _, film := range []core.RatingKey{both, after} {
		if err := n.s.Scrobble(ctx, 1, film); err != nil {
			t.Errorf("refused beside it: %v", err)
		}
		if err := n.s.Progress(ctx, 1, film, 20*time.Minute, time.Hour, "stopped"); err != nil {
			t.Errorf("refused beside it: %v", err)
		}
	}
	n.written()
	p.mu.Lock()
	number := p.entries[progressKey{user: 1, key: after}].seq
	p.mu.Unlock()
	// The server is told to stop while they wait.
	stopped := make(chan error, 1)
	go func() { stopped <- p.close(context.WithoutCancel(ctx)) }()
	<-p.stop
	if w := p.snapshot(1, []core.RatingKey{after})[after]; w.seq != number || w.note != noteWritten {
		t.Errorf("what is only newer has another line: %d, %d", w.seq, number)
	}
	release()
	for range 2 {
		if err := <-cleared; err != nil {
			t.Fatal(err)
		}
	}
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	stored := n.rows()
	status, err := n.s.GetMany(ctx, 1, []core.RatingKey{before, both, after})
	if err != nil || status[before].ViewCount != 0 || status[both].ViewCount != 1 || status[both].UserRating != 7 || status[after].ViewCount != 1 {
		t.Errorf("after it: %+v, %v", status, err)
	}
	dir := n.kill()
	n.stop()
	again := startNotebookServer(t, dir)
	defer again.stop()
	again.idle()
	if got := again.rows(); got != stored {
		t.Errorf("after the server's end\n%s\nbefore\n%s", got, stored)
	}
}

// The queue's worker is about to write and waits behind a clearing: nothing of what is
// cleared comes back, neither now nor with the next start. (A mark that was asked for
// before a clearing and accepted after it stays: until then it had no answer.)
func TestClearedHistoryIsNotWrittenByWhoStoodBehindIt(t *testing.T) {
	t.Run("the worker", func(t *testing.T) {
		clearBeforeWriter(t, func(p *pendingWrites) {
			go p.run()
			for p.stands.Load() == 0 {
				time.Sleep(time.Millisecond)
			}
		})
	})
	t.Run("the stop", func(t *testing.T) {
		clearBeforeWriter(t, func(p *pendingWrites) {
			close(p.done)
			ctx := &askedContext{Context: context.Background(), asked: make(chan struct{})}
			go p.close(ctx)
			<-ctx.asked // it waits for the lock
		})
	})
}

type askedContext struct {
	context.Context
	once  sync.Once
	asked chan struct{}
}

func (c *askedContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.asked) })
	return c.Context.Done()
}

func clearBeforeWriter(t *testing.T, write func(*pendingWrites)) {
	ctx := t.Context()
	n := openNotebookServer(t, t.TempDir())
	p := n.s.pending
	gone, both := core.MovieKey(1), core.MovieKey(2)
	for _, film := range []core.RatingKey{gone, both} {
		if err := n.s.Progress(ctx, 1, film, 20*time.Minute, time.Hour, "stopped"); err != nil {
			t.Fatal(err)
		}
		if err := n.s.queueMarks(ctx, 1, []core.RatingKey{film}, nil, true, false); err != nil {
			t.Fatal(err)
		}
	}
	p.writeDown(ctx, true)
	k := progressKey{user: 1, key: gone}
	taken := p.snapshot(1, []core.RatingKey{gone})[gone]
	if err := n.s.ClearWatchHistory(ctx, 1, func(*sql.Tx) error {
		if err := n.s.queueMarks(ctx, 1, []core.RatingKey{both}, nil, true, false); err != nil {
			return err
		}
		write(p)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// The next page of a book writes them, too.
	if err := p.apply(ctx, k, taken); err != nil {
		t.Fatal(err)
	}
	n.idle()
	stored := n.rows()
	if strings.Contains(stored, fmt.Sprint(int64(gone))) {
		t.Errorf("what was cleared is there again\n%s", stored)
	}
	if want := fmt.Sprintf("watch 1 %d seen 1 at 0 ", both); !strings.Contains(stored, want) || strings.Count(stored, "history") != 1 {
		t.Errorf("what came after it is there as\n%s\nwant once\n%s", stored, want)
	}
	dir := n.kill()
	n.stop()
	again := startNotebookServer(t, dir)
	defer again.stop()
	again.idle()
	if got := again.rows(); got != stored {
		t.Errorf("after the next start\n%s\nbefore\n%s", got, stored)
	}
}
