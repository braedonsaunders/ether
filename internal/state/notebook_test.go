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
	"github.com/braedonsaunders/ether/internal/frontend"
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
	if _, err := n.db.Exec(`CREATE TABLE IF NOT EXISTS dismissed (user_id INTEGER, item_key INTEGER, PRIMARY KEY(user_id,item_key))`); err != nil {
		t.Fatal(err)
	}
	n.s = New(n.db, Options{})
	n.s.pending = idlePendingWrites(n.s)
	n.s.patience = 10 * time.Millisecond // the writer is free or held for good
	n.s.SetDismissedChange(func(ctx context.Context, tx *sql.Tx, user int64, key core.RatingKey, dismissed time.Time) error {
		if !dismissed.IsZero() {
			_, err := tx.ExecContext(ctx, `INSERT INTO dismissed(user_id,item_key) VALUES(?,?) ON CONFLICT DO NOTHING`, user, key)
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM dismissed WHERE user_id=? AND item_key=?`, user, key)
		return err
	})
	if _, err := n.db.Exec(`CREATE TABLE IF NOT EXISTS favorite (user_id INTEGER, subject TEXT, PRIMARY KEY(user_id,subject))`); err != nil {
		t.Fatal(err)
	}
	n.s.KeepList(core.FavoritesList, func(ctx context.Context, tx *sql.Tx, user int64, change core.ListChange) error {
		query := `DELETE FROM favorite WHERE user_id=? AND subject=?`
		if change.On {
			query = `INSERT INTO favorite(user_id,subject) VALUES(?,?) ON CONFLICT DO NOTHING`
		}
		_, err := tx.ExecContext(ctx, query, user, change.Subject)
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
		`SELECT 'watch '||user_id||' '||rating_key||' seen '||view_count||' at '||view_offset_ns||' rated '||user_rating||' '||(rating_at<>0)||' read '||reading_label FROM state_watch ORDER BY user_id,rating_key`,
		`SELECT 'history '||user_id||' '||rating_key||' '||completed||' '||view_type FROM state_history ORDER BY user_id,rating_key,viewed_at`,
		`SELECT 'removed '||item_key FROM state_continue_hidden ORDER BY item_key`,
		`SELECT 'dismissed '||item_key FROM dismissed ORDER BY item_key`,
		`SELECT 'favourite '||subject FROM favorite ORDER BY subject`,
		// Of two ratings that wait only the last is stored, and sent on.
		`SELECT DISTINCT 'journal '||rating_key||' '||aspect||' '||kind FROM state_sync_journal ORDER BY rating_key,aspect,kind`,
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

// notebookSave is a save of a title, that number in the tests of single saves.
type notebookSave struct {
	film core.RatingKey
	do   func(context.Context, *State, core.RatingKey) error
}

// player is what an app's report of a playback comes with.
func player(ctx context.Context, session string) context.Context {
	return WithOrigin(ctx, Origin{Surface: "vela", ClientID: "tv", SessionID: session, HistoryTitle: &core.Title{Title: "Ein schöner Film"}})
}

// notebookSaves is a save of every kind. Those that give a position return before it
// is written down for as long as nothing stands (notebookAfter).
var notebookSaves = map[string]notebookSave{
	"position": {core.MovieKey(1), func(ctx context.Context, s *State, film core.RatingKey) error {
		return s.Progress(player(ctx, "one"), 1, film, 20*time.Minute, time.Hour, "stopped")
	}},
	"seen to the end": {core.MovieKey(2), func(ctx context.Context, s *State, film core.RatingKey) error {
		return s.Progress(player(ctx, "two"), 1, film, 59*time.Minute, time.Hour, "stopped")
	}},
	"watched in Plex": {core.EpisodeKey(9, 1, 2), func(ctx context.Context, s *State, film core.RatingKey) error {
		return s.ScrobbleTree(ctx, 1, film, []core.RatingKey{film}, true)
	}},
	"watched in Jellyfin, unwatched, watched": {core.MovieKey(3), func(ctx context.Context, s *State, film core.RatingKey) error {
		for _, mark := range []func(context.Context, int64, core.RatingKey) error{s.Scrobble, s.Unscrobble, s.Scrobble} {
			if err := mark(ctx, 1, film); err != nil {
				return err
			}
		}
		return nil
	}},
	"unwatched": {core.MovieKey(5), func(ctx context.Context, s *State, film core.RatingKey) error { return s.Unscrobble(ctx, 1, film) }},
	"rated":     {core.MovieKey(4), func(ctx context.Context, s *State, film core.RatingKey) error { return s.RateExact(ctx, 1, film, 8) }},
	"rating cleared": {core.MovieKey(5), func(ctx context.Context, s *State, film core.RatingKey) error {
		return s.RateExact(ctx, 1, film, -1)
	}},
	"liked": {core.MovieKey(4), func(ctx context.Context, s *State, film core.RatingKey) error {
		liked := true
		return s.SetLikes(ctx, 1, film, &liked)
	}},
	"back into Continue": {core.MovieKey(6), func(ctx context.Context, s *State, film core.RatingKey) error { return s.RestoreContinue(ctx, 1, film) }},
	"back into Discovery": {core.MovieKey(6), func(ctx context.Context, s *State, film core.RatingKey) error {
		return s.RestoreDismissed(ctx, 1, film)
	}},
	"off Continue": {core.EpisodeKey(8, 1, 1), func(ctx context.Context, s *State, film core.RatingKey) error {
		removed, err := s.DismissContinue(ctx, 1, film, core.ContinueCard{ProgressAt: time.Now()})
		if err == nil && !removed {
			return errors.New("not removed")
		}
		return err
	}},
	"off Discovery": {core.MovieKey(7), func(ctx context.Context, s *State, film core.RatingKey) error { return s.Dismiss(ctx, 1, film) }},
	"position of a film watched offline": {core.MovieKey(1), func(ctx context.Context, s *State, film core.RatingKey) error {
		_, err := s.ApplyOfflineProgress(player(ctx, "plane"), 1, film, frontend.OfflineProgress{Position: 25 * time.Minute, Duration: time.Hour, ObservedAt: time.Now()})
		return err
	}},
	"seen offline": {core.MovieKey(1), func(ctx context.Context, s *State, film core.RatingKey) error {
		_, err := s.ApplyOfflineProgress(player(ctx, "plane"), 1, film, frontend.OfflineProgress{Played: true, Duration: time.Hour, ObservedAt: time.Now()})
		return err
	}},
	"seen three times, as Jellyfin sets it": {core.MovieKey(1), func(ctx context.Context, s *State, film core.RatingKey) error {
		played, count := true, 3
		return s.PatchItemPlayback(ctx, 1, film, frontend.ItemPlaybackPatch{Played: &played, PlayCount: &count}, time.Hour)
	}},
	"position as Emby sets it": {core.MovieKey(1), func(ctx context.Context, s *State, film core.RatingKey) error {
		position := 10 * time.Minute
		return s.PatchItemPlayback(ctx, 1, film, frontend.ItemPlaybackPatch{Position: &position}, time.Hour)
	}},
	"place in a book": {core.MovieKey(1), func(ctx context.Context, s *State, film core.RatingKey) error {
		return s.SetReadingProgress(ctx, 1, film, core.ReadingProgress{Locator: "page 40", Fraction: 0.4, Label: "Chapter 4"})
	}},
	"a book read to its end": {core.MovieKey(1), func(ctx context.Context, s *State, film core.RatingKey) error {
		return s.SetReadingProgress(ctx, 1, film, core.ReadingProgress{Locator: "page 99", Fraction: 1, Label: "End"})
	}},
	"a favourite": {core.MovieKey(1), func(ctx context.Context, s *State, film core.RatingKey) error {
		return s.ChangeList(ctx, 1, core.FavoritesList, core.ListChange{Subject: core.FavoriteTitle + film.String(), On: true, At: time.Now()})
	}},
	"no favourite any more": {core.MovieKey(5), func(ctx context.Context, s *State, film core.RatingKey) error {
		return s.ChangeList(ctx, 1, core.FavoritesList, core.ListChange{Subject: core.FavoriteTitle + film.String(), At: time.Now()})
	}},
}

func (n *notebookServer) before() {
	n.t.Helper()
	if err := n.s.RateExact(context.Background(), 1, core.MovieKey(5), 3); err != nil {
		n.t.Fatal(err)
	}
	if _, err := n.db.Exec(`INSERT INTO favorite(user_id,subject) VALUES(1,?)`, core.FavoriteTitle+core.MovieKey(5).String()); err != nil {
		n.t.Fatal(err)
	}
	if err := n.s.Scrobble(context.Background(), 1, core.MovieKey(5)); err != nil {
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

// seen is what every page reads of titles.
func (n *notebookServer) seen(keys ...core.RatingKey) map[core.RatingKey]string {
	n.t.Helper()
	ctx := context.Background()
	watched, err := n.s.GetMany(ctx, 1, keys)
	if err != nil {
		n.t.Fatal(err)
	}
	removed, err := n.s.ContinueHidden(ctx, 1, keys)
	if err != nil {
		n.t.Fatal(err)
	}
	out := make(map[core.RatingKey]string, len(keys))
	for _, key := range keys {
		status := watched[key]
		_, off, err := n.s.ContinueHiddenAt(ctx, 1, key)
		if err != nil {
			n.t.Fatal(err)
		}
		if off != (removed[key] || key.Kind() == core.KindEpisode && removed[core.ShowKey(key.TMDB())]) {
			n.t.Errorf("%d is removed %t for one page and %t for another", key, off, removed[key])
		}
		out[key] = fmt.Sprintf("at %s seen %d rated %v removed %t", status.ViewOffset, status.ViewCount, status.UserRating, off)
		if status.Reading != nil {
			out[key] += " read " + status.Reading.Locator
		}
	}
	return out
}

// While an index holds the writer every save is answered, and every page shows it as it does
// once it is stored.
func TestWaitingSavesAreShown(t *testing.T) {
	for name, save := range notebookSaves {
		t.Run(name, func(t *testing.T) {
			n := startNotebookServer(t, t.TempDir())
			defer n.stop()
			n.before()
			release := n.hold()
			if err := save.do(t.Context(), n.s, save.film); err != nil {
				t.Fatal(err)
			}
			if n.s.PendingWatchWrites() == 0 {
				t.Error("it doesn't wait")
			}
			shown := n.seen(save.film)[save.film]
			release()
			n.idle()
			if stored := n.seen(save.film)[save.film]; shown != stored {
				t.Errorf("shown while it waits\n%s\nand once it is stored\n%s", shown, stored)
			}
		})
	}
}

// What somebody gives last counts: two saves of one title, given while an index holds the
// writer, end as they do when each is stored at once, on the pages and in the tables. Every
// pair has a film of its own.
func TestOfTwoWaitingSavesTheLastCounts(t *testing.T) {
	ctx := t.Context()
	var names []string
	for name := range notebookSaves {
		names = append(names, name)
	}
	slices.Sort(names)
	var films []core.RatingKey
	pairs := map[core.RatingKey][2]string{}
	for _, one := range names {
		for _, two := range names {
			film := core.MovieKey(int64(1000 + len(films)))
			films = append(films, film)
			pairs[film] = [2]string{one, two}
		}
	}
	ends := map[bool]map[core.RatingKey]string{}
	for _, held := range []bool{false, true} {
		n := startNotebookServer(t, t.TempDir())
		// Each film is seen, rated, a favourite, and off Continue.
		for _, film := range films {
			if err := errors.Join(n.s.Scrobble(ctx, 1, film), n.s.RateExact(ctx, 1, film, 3), notebookSaves["a favourite"].do(ctx, n.s, film)); err != nil {
				t.Fatal(err)
			}
		}
		n.idle()
		for _, film := range films {
			if err := n.s.HideContinue(ctx, 1, film); err != nil {
				t.Fatal(err)
			}
		}
		release := func() {}
		if held {
			release = n.hold()
		}
		for round := range 2 {
			for _, film := range films {
				if err := notebookSaves[pairs[film][round]].do(ctx, n.s, film); err != nil {
					t.Fatalf("held %t, %q of %q: %v", held, pairs[film][round], pairs[film], err)
				}
			}
			if !held {
				n.idle()
			}
		}
		shown := n.seen(films...)
		release()
		n.idle()
		stored := n.seen(films...)
		rows := strings.Split(n.rows(), "\n")
		ends[held] = map[core.RatingKey]string{}
		for _, film := range films {
			if stored[film] != shown[film] {
				t.Errorf("held %t, %q: shown\n%s\nand once it is stored\n%s", held, pairs[film], shown[film], stored[film])
			}
			ends[held][film] = stored[film] + "\n" + strings.Join(slices.DeleteFunc(slices.Clone(rows), func(row string) bool { return !strings.Contains(row, film.String()) }), "\n")
		}
		n.stop()
	}
	for _, film := range films {
		if ends[true][film] != ends[false][film] {
			t.Errorf("%q: both waited\n%s\neach stored at once\n%s", pairs[film], ends[true][film], ends[false][film])
		}
	}
}

// A favourite is taken away while an index holds the writer, the viewer then puts their list
// in another order, which stores it, and marks the film again. The server is killed: the film
// is a favourite after its next start.
func TestAStoredChangeOfAListDoesNotComeBack(t *testing.T) {
	ctx := t.Context()
	n := openNotebookServer(t, t.TempDir()) // the queue's worker is a moment behind
	if _, err := n.db.Exec(`INSERT INTO favorite(user_id,subject) VALUES(1,?)`, core.FavoriteTitle+core.MovieKey(5).String()); err != nil {
		t.Fatal(err)
	}
	release := n.hold()
	if err := notebookSaves["no favourite any more"].do(ctx, n.s, core.MovieKey(5)); err != nil {
		t.Fatal(err)
	}
	n.written()
	release()
	if err := n.s.StoreWaiting(ctx, 1, core.FavoritesList); err != nil {
		t.Fatal(err)
	}
	if err := notebookSaves["a favourite"].do(ctx, n.s, core.MovieKey(5)); err != nil {
		t.Fatal(err)
	}
	want := n.rows()
	killed := n.kill()
	go n.s.pending.run()
	n.stop()
	after := startNotebookServer(t, killed)
	defer after.stop()
	after.idle()
	if got := after.rows(); got != want {
		t.Errorf("after the end\n%s\nbefore\n%s", got, want)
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
			if err := save.do(ctx, n.s, save.film); err != nil {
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
	n := openNotebookServer(t, t.TempDir())
	n.s.patience = time.Minute // free is not quick: a slow disk must not count as held
	go n.s.pending.run()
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
