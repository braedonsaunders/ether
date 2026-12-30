package watchlist

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// traktNotFoundAnswer has the result shape the real Trakt client gives when it
// answers not_found.
type traktNotFoundAnswer struct{}

func (traktNotFoundAnswer) Error() string           { return "trakt watchlist: title not found" }
func (traktNotFoundAnswer) WatchlistNotFound() bool { return true }

// traktWriteRecorder is a fake Trakt that counts every watchlist write and
// answers with a configured result per title.
type traktWriteRecorder struct {
	mu      sync.Mutex
	writes  map[core.RatingKey]int
	titles  map[core.RatingKey][]core.Title
	answers map[core.RatingKey]error
}

func newTraktWriteRecorder() *traktWriteRecorder {
	return &traktWriteRecorder{
		writes:  map[core.RatingKey]int{},
		titles:  map[core.RatingKey][]core.Title{},
		answers: map[core.RatingKey]error{},
	}
}

func (f *traktWriteRecorder) Watchlist(context.Context, int64, int) ([]core.Title, error) {
	return nil, nil
}

func (f *traktWriteRecorder) SetWatchlist(_ context.Context, _ int64, title core.Title, _ bool) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes[title.Key]++
	f.titles[title.Key] = append(f.titles[title.Key], title)
	return true, f.answers[title.Key]
}

func (f *traktWriteRecorder) count(key core.RatingKey) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.writes[key]
}

func (f *traktWriteRecorder) lastTitle(key core.RatingKey) core.Title {
	f.mu.Lock()
	defer f.mu.Unlock()
	titles := f.titles[key]
	if len(titles) == 0 {
		return core.Title{}
	}
	return titles[len(titles)-1]
}

// logRecorder keeps every log record the service writes.
type logRecorder struct {
	mu       sync.Mutex
	messages []string
}

func (h *logRecorder) Enabled(context.Context, slog.Level) bool { return true }
func (h *logRecorder) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	h.messages = append(h.messages, r.Message)
	h.mu.Unlock()
	return nil
}
func (h *logRecorder) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *logRecorder) WithGroup(string) slog.Handler      { return h }

func (h *logRecorder) count(message string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, m := range h.messages {
		if m == message {
			n++
		}
	}
	return n
}

// traktRetryServer is a watchlist service with a clock its scheduled passes
// use. It opens its database with store.OpenTest so these tests run on
// PostgreSQL too when ETHER_TEST_POSTGRES is set.
type traktRetryServer struct {
	*Service
	clock atomic.Int64
}

func (x *traktRetryServer) now() time.Time { return time.Unix(x.clock.Load(), 0).UTC() }

func newTraktRetryServer(t *testing.T, trakt Source) (*traktRetryServer, *logRecorder) {
	t.Helper()
	db := store.OpenTest(t)
	x := &traktRetryServer{}
	x.clock.Store(time.Date(2026, 12, 29, 8, 0, 0, 0, time.UTC).Unix())
	titles := fakeCatalog{titles: map[core.RatingKey]core.Title{}}
	for n := range int64(12) {
		film := core.Title{Key: core.MovieKey(n + 1), Type: core.TypeMovie, Title: fmt.Sprint("Harbour ", n+1), Year: 2020, Released: x.now().AddDate(-1, 0, 0)}
		titles.titles[film.Key] = film
	}
	logs := &logRecorder{}
	x.Service = New(db, Options{Catalog: titles, Trakt: trakt, Now: x.now, Logger: slog.New(logs),
		Allowed: func(context.Context, *core.User, *core.Title) bool { return true }})
	t.Cleanup(x.Close)
	if err := x.SaveSettings(t.Context(), Settings{Enabled: true, Trakt: true, CheckHours: 6}); err != nil {
		t.Fatal(err)
	}
	return x, logs
}

func (x *traktRetryServer) set(t *testing.T, key core.RatingKey, on bool) MutationResult {
	t.Helper()
	x.clock.Add(60)
	result, err := x.Mutate(t.Context(), &core.User{ID: 1}, key, on, MembershipWrite)
	if err != nil || result.Saved != on {
		t.Fatalf("%s %t: %+v, %v", key, on, result, err)
	}
	return result
}

func (x *traktRetryServer) contains(t *testing.T, key core.RatingKey) bool {
	t.Helper()
	ok, err := x.Contains(t.Context(), 1, key)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

// traktPasses runs n scheduled passes, each the 30 minute SyncInterval apart.
func (x *traktRetryServer) traktPasses(t *testing.T, n int) {
	t.Helper()
	for range n {
		x.clock.Add(int64(31 * time.Minute / time.Second))
		x.retryDueTraktWrites(t.Context())
	}
}

// Trakt answers not_found for an unchanged save: Ether stops resending it
// after a few tries, logs the stop once, and keeps the title saved locally.
func TestTraktNotFoundStopsAutomaticResendAfterAFewTries(t *testing.T) {
	ctx := t.Context()
	key := core.MovieKey(1)
	fake := newTraktWriteRecorder()
	fake.answers[key] = traktNotFoundAnswer{}
	x, logs := newTraktRetryServer(t, fake)
	x.set(t, key, true)

	x.traktPasses(t, 12)

	const wantWrites = 3
	if got := fake.count(key); got != wantWrites {
		t.Fatalf("Trakt received %d writes over 12 passes, want %d", got, wantWrites)
	}
	if !x.contains(t, key) {
		t.Fatal("the title is no longer saved in Ether")
	}
	items, err := x.Items(ctx, &core.User{ID: 1})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, item := range items {
		if item.Title.Key == key {
			found = true
		}
	}
	if !found {
		t.Fatal("Items no longer lists the title")
	}
	var queued int
	if err := x.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM watchlist_trakt_writes WHERE user_id=1 AND item_key=?`, key).Scan(&queued); err != nil {
		t.Fatal(err)
	}
	if queued != 1 {
		t.Fatalf("%d queued writes remain for the unchanged save, want 1", queued)
	}
	if n := logs.count("watchlist Trakt write stopped: Trakt does not know this title"); n != 1 {
		t.Fatalf("logged the stop %d times, want once", n)
	}
	if n := logs.count("watchlist Trakt write pending"); n != wantWrites-1 {
		t.Fatalf("logged %d pending warnings, want %d", n, wantWrites-1)
	}
}

// A new edit of the same title is eligible again.
func TestANewTraktEditRetriesATitleTraktDoesNotKnow(t *testing.T) {
	key := core.MovieKey(1)
	fake := newTraktWriteRecorder()
	fake.answers[key] = traktNotFoundAnswer{}
	x, logs := newTraktRetryServer(t, fake)

	x.set(t, key, true)
	x.traktPasses(t, 12)
	if got := fake.count(key); got != 3 {
		t.Fatalf("Trakt received %d writes before the new edit, want 3", got)
	}

	x.set(t, key, true)
	x.traktPasses(t, 12)
	if got := fake.count(key); got != 6 {
		t.Fatalf("Trakt received %d writes after the new edit, want 6", got)
	}
	if n := logs.count("watchlist Trakt write stopped: Trakt does not know this title"); n != 2 {
		t.Fatalf("logged the stop %d times, want twice", n)
	}
	if !x.contains(t, key) {
		t.Fatal("the title is no longer saved in Ether")
	}
}

// A corrected title id on the stored save is eligible again.
func TestACorrectedTitleIDRetriesATitleTraktDoesNotKnow(t *testing.T) {
	ctx := t.Context()
	key := core.MovieKey(1)
	fake := newTraktWriteRecorder()
	fake.answers[key] = traktNotFoundAnswer{}
	x, _ := newTraktRetryServer(t, fake)

	x.set(t, key, true)
	x.traktPasses(t, 12)
	if got := fake.count(key); got != 3 {
		t.Fatalf("Trakt received %d writes before the id correction, want 3", got)
	}

	var raw, revision string
	if err := x.db.QueryRowContext(ctx, `SELECT title, revision FROM watchlist_trakt_writes WHERE user_id=1 AND item_key=?`, key).Scan(&raw, &revision); err != nil {
		t.Fatal(err)
	}
	var title core.Title
	if err := json.Unmarshal([]byte(raw), &title); err != nil {
		t.Fatal(err)
	}
	title.IDs.TMDB = 299534
	corrected, err := json.Marshal(title)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := x.db.ExecContext(ctx, `UPDATE watchlist_trakt_writes SET title=? WHERE user_id=1 AND item_key=? AND revision=?`,
		string(corrected), key, revision); err != nil {
		t.Fatal(err)
	}

	x.traktPasses(t, 12)
	if got := fake.count(key); got != 6 {
		t.Fatalf("Trakt received %d writes after the id correction, want 6", got)
	}
	if got := fake.lastTitle(key).IDs.TMDB; got != 299534 {
		t.Fatalf("Trakt was sent TMDB %d after the correction, want 299534", got)
	}
}

// Timeouts, rate limits, 5xx and sign-in errors still retry on every pass.
func TestOtherTraktFailuresKeepRetrying(t *testing.T) {
	serviceErr := core.MovieKey(1)
	timeout := core.MovieKey(2)
	fake := newTraktWriteRecorder()
	fake.answers[serviceErr] = errors.New("trakt watchlist: HTTP 503")
	fake.answers[timeout] = context.DeadlineExceeded
	x, logs := newTraktRetryServer(t, fake)

	x.set(t, serviceErr, true)
	x.set(t, timeout, true)
	x.traktPasses(t, 10)

	for _, key := range []core.RatingKey{serviceErr, timeout} {
		if got := fake.count(key); got != 10 {
			t.Fatalf("Trakt received %d writes for %s over 10 passes, want 10", got, key)
		}
	}
	if n := logs.count("watchlist Trakt write stopped: Trakt does not know this title"); n != 0 {
		t.Fatalf("logged %d stops for retryable failures, want 0", n)
	}
}

// A title whose automatic resend stopped for not_found must not make every
// later save by that viewer look pending to Trakt. A write that is really
// still being retried still does.
func TestTraktPendingIgnoresTitlesStoppedForNotFound(t *testing.T) {
	unknown, fine, flaky, another := core.MovieKey(1), core.MovieKey(2), core.MovieKey(3), core.MovieKey(4)
	fake := newTraktWriteRecorder()
	fake.answers[unknown] = traktNotFoundAnswer{}
	x, _ := newTraktRetryServer(t, fake)

	x.set(t, unknown, true)
	x.traktPasses(t, 12)
	if got := fake.count(unknown); got != 3 {
		t.Fatalf("Trakt received %d writes for the unknown title, want 3", got)
	}

	if got := x.set(t, fine, true).TraktPending; got {
		t.Fatal("a successful save reported pending because of a stopped title")
	}
	x.traktPasses(t, 1)
	if got := fake.count(fine); got != 1 {
		t.Fatalf("Trakt received %d writes for the valid title, want 1", got)
	}
	if got := x.set(t, another, true).TraktPending; got {
		t.Fatal("a successful save reported pending after the stopped title was skipped")
	}

	fake.answers[flaky] = errors.New("trakt watchlist: HTTP 503")
	x.set(t, flaky, true)
	x.traktPasses(t, 5)
	if got := fake.count(flaky); got != 5 {
		t.Fatalf("Trakt received %d writes for the failing title, want 5", got)
	}
	if got := x.set(t, core.MovieKey(5), true).TraktPending; !got {
		t.Fatal("a write that is still retried was not reported pending next to a stopped title")
	}
}

// A mixed batch is handled per title: not_found stops after a few tries, a
// title that succeeds is delivered once, and another failure keeps retrying.
func TestMixedTraktBatchHandlesEachTitle(t *testing.T) {
	ctx := t.Context()
	unknown, fine, flaky := core.MovieKey(1), core.MovieKey(2), core.MovieKey(3)
	fake := newTraktWriteRecorder()
	fake.answers[unknown] = traktNotFoundAnswer{}
	fake.answers[flaky] = errors.New("boom")
	x, _ := newTraktRetryServer(t, fake)

	x.set(t, unknown, true)
	x.set(t, fine, true)
	x.set(t, flaky, true)
	x.traktPasses(t, 10)

	if got := fake.count(unknown); got != 3 {
		t.Fatalf("Trakt received %d writes for the unknown title, want 3", got)
	}
	if got := fake.count(fine); got != 1 {
		t.Fatalf("Trakt received %d writes for the valid title, want 1", got)
	}
	if got := fake.count(flaky); got != 10 {
		t.Fatalf("Trakt received %d writes for the failing title, want 10", got)
	}
	var rows int
	if err := x.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM watchlist_trakt_writes WHERE user_id=1`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 2 {
		t.Fatalf("%d queued writes remain, want 2 (the unknown and failing titles)", rows)
	}
	if err := x.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM watchlist_trakt_writes WHERE user_id=1 AND item_key=?`, fine).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("the delivered title still has %d queued writes", rows)
	}
	for _, key := range []core.RatingKey{unknown, fine, flaky} {
		if !x.contains(t, key) {
			t.Fatalf("%s is no longer saved in Ether", key)
		}
	}
}

// errTraktRowsIter is returned by the stub driver after its last valid row:
// database/sql surfaces it through Rows.Err.
var errTraktRowsIter = errors.New("stub: iteration failed")

// traktRowsStub serves the traktBehind cursor: the given rows, then
// errTraktRowsIter.
type traktRowsStub struct {
	cols []string
	data [][]driver.Value
	idx  int
}

func (r *traktRowsStub) Columns() []string { return r.cols }
func (r *traktRowsStub) Close() error      { return nil }
func (r *traktRowsStub) Next(dest []driver.Value) error {
	if r.idx < len(r.data) {
		copy(dest, r.data[r.idx])
		r.idx++
		return nil
	}
	return errTraktRowsIter
}

type traktRowsStubTx struct{}

func (traktRowsStubTx) Commit() error   { return nil }
func (traktRowsStubTx) Rollback() error { return nil }

type traktRowsStubConn struct{ rows *traktRowsStub }

func (c *traktRowsStubConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("stub: prepare not supported")
}
func (c *traktRowsStubConn) Close() error              { return nil }
func (c *traktRowsStubConn) Begin() (driver.Tx, error) { return traktRowsStubTx{}, nil }
func (c *traktRowsStubConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return traktRowsStubTx{}, nil
}
func (c *traktRowsStubConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	if strings.Contains(query, "FROM watchlist_trakt_writes") {
		return c.rows, nil
	}
	return nil, errors.New("stub: unexpected query: " + query)
}

type traktRowsStubDriver struct{ conn *traktRowsStubConn }

func (d *traktRowsStubDriver) Open(string) (driver.Conn, error) { return d.conn, nil }

type traktRowsStubConnector struct{ conn *traktRowsStubConn }

func (c *traktRowsStubConnector) Connect(context.Context) (driver.Conn, error) {
	return c.conn, nil
}
func (c *traktRowsStubConnector) Driver() driver.Driver {
	return &traktRowsStubDriver{conn: c.conn}
}

// A read of the viewer's queued Trakt writes that breaks off halfway must not
// report the viewer as synchronised: the row seen was a write stopped for
// not_found, and the writes after it were never read.
func TestTraktBehindReportsBehindWhenRowsBreakOff(t *testing.T) {
	key := core.MovieKey(1)
	revision, title := "rev-1", `{"key":"movie:1"}`
	conn := &traktRowsStubConn{rows: &traktRowsStub{
		cols: []string{"item_key", "revision", "title"},
		data: [][]driver.Value{{int64(key), revision, title}},
	}}
	db := sql.OpenDB(&traktRowsStubConnector{conn: conn})
	t.Cleanup(func() { db.Close() })
	s := &Service{db: db}
	id := traktWriteID{userID: 1, key: key, revision: revision}
	for range traktNotFoundMaxAttempts {
		s.noteTraktNotFound(id, title)
	}
	if !s.traktBehind(t.Context(), 1) {
		t.Fatal("traktBehind = false after the rows read broke off, want true (behind)")
	}
}
