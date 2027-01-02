package livetv

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func savedPlace(t *testing.T, db *sql.DB, holder string) time.Time {
	t.Helper()
	var ms int64
	if err := db.QueryRowContext(t.Context(), "SELECT until_ms FROM livetv_login_slots WHERE holder=?", holder).Scan(&ms); err != nil {
		t.Fatal(err)
	}
	return time.UnixMilli(ms)
}

func TestReadLiveLine(t *testing.T) {
	if os.Getenv(store.TestPostgresEnv) != "" {
		t.Skip("virtual clock uses the in-memory database")
	}
	for _, tc := range []string{"newboot", "peerreturns", "recorderleave", "recordingDBstall", "latefence"} {
		t.Run(tc, func(t *testing.T) {
			db := store.OpenTest(t)
			synctest.Test(t, func(t *testing.T) {
				var capable atomic.Bool
				capable.Store(true)
				o := Options{DB: db, Node: "worker", Alone: func() bool { return false }, Transferable: capable.Load}
				if tc == "recordingDBstall" {
					o.AskRenewal = func(_ context.Context, h []string, span time.Duration) ([]string, time.Duration) { return h, span }
				}
				s := testService(t, o)
				defer s.Close()
				l, cut := placedStream(t, s)
				s.mu.Lock()
				s.sessions["v"] = &session{outputProvider: &providerChange{active: servingProvider{lease: l}}}
				s.mu.Unlock()
				defer func() { s.mu.Lock(); delete(s.sessions, "v"); delete(s.sessions, "r"); s.mu.Unlock() }()
				ctx := t.Context()
				hold := func() time.Duration { return time.Until(savedPlace(t, db, l.holder)) }
				s.ViewerLogin("v")
				synctest.Wait()
				if hold() != 6*time.Second {
					t.Fatal("precondition")
				}
				if tc == "newboot" {
					// A server that starts anew says nothing of who still reads.
					peer := testService(t, Options{DB: db, Node: "peer", Alone: func() bool { return false }})
					defer peer.Close()
					slot, _, _, err := peer.claimLoginSlot(ctx, l.source, l.login, "peer.second", nil, 1, 0, shortPlaceFor)
					if err != nil {
						t.Fatal(err)
					}
					if slot >= 0 && cut.Err() == nil && l.mayRead() {
						t.Errorf("second server obtained slot %d while first can read", slot)
					}
					return
				}
				if tc == "latefence" {
					conn, err := db.Conn(ctx)
					if err != nil {
						t.Fatal(err)
					}
					defer conn.Close()
					time.Sleep(4100 * time.Millisecond)
					synctest.Wait()
					if cut.Err() == nil {
						t.Error("in-flight input still connected 4.1s after last renewal")
					}
					return
				}
				if tc == "peerreturns" {
					capable.Store(false)
				} else {
					s.mu.Lock()
					s.sessions["r"] = &session{recorder: &dvrRecorder{}}
					s.mu.Unlock()
				}
				if tc == "recordingDBstall" {
					conn, err := db.Conn(ctx)
					if err != nil {
						t.Fatal(err)
					}
					defer conn.Close()
					s.renewNow(ctx)
					if time.Until(l.guard.Load().until) <= shortPlaceFor {
						t.Error("recording join returned still on short guard after peer fallback")
					}
					return
				}
				s.renewNow(ctx)
				synctest.Wait()
				if hold() != 45*time.Second {
					t.Fatal("not on long lease")
				}
				capable.Store(true)
				s.mu.Lock()
				delete(s.sessions, "r")
				s.mu.Unlock()
				// The long hold ages out; nothing shortens it.
				time.Sleep(46 * time.Second)
				synctest.Wait()
				if hold() > 6*time.Second || time.Until(l.guard.Load().until) > 4*time.Second || cut.Err() != nil {
					t.Errorf("capability restored, remaining lease %v, guard %v, cut %v", hold(), time.Until(l.guard.Load().until), cut.Err())
				}
			})
		})
	}
}

func TestReadLiveLostAck(t *testing.T) {
	if os.Getenv(store.TestPostgresEnv) != "" {
		t.Skip("virtual clock uses the in-memory database")
	}
	db := store.OpenTest(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		peer := testService(t, Options{DB: db, Node: "peer", Alone: func() bool { return false }})
		defer peer.Close()
		// The channel hands the only connection between the test and the question.
		held := make(chan *sql.Conn, 1)
		var renewErr, connErr error
		var asked atomic.Bool
		s := testService(t, Options{DB: db, Node: "worker", Alone: func() bool { return false }, AskRenewal: func(c context.Context, holders []string, span time.Duration) ([]string, time.Duration) {
			if asked.CompareAndSwap(false, true) {
				(<-held).Close()
				// The peer writes on its own side, whatever becomes of the question.
				_, _, renewErr = peer.RenewViewerPlaces(context.WithoutCancel(c), "worker", holders, span)
				var again *sql.Conn
				again, connErr = db.Conn(ctx)
				held <- again
			}
			return nil, 0 // peer replied but reply lost, partition continues
		}})
		defer s.Close()
		l, cut := placedStream(t, s)
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		held <- conn
		time.Sleep(6900 * time.Millisecond)
		synctest.Wait()
		if !asked.Load() {
			t.Fatal("the other servers were never asked")
		}
		conn = <-held
		if renewErr != nil || connErr != nil {
			t.Fatal(renewErr, connErr)
		}
		conn.Close()
		slot, _, _, e := peer.claimLoginSlot(ctx, l.source, l.login, "peer.second", nil, 1, 0, shortPlaceFor)
		if e != nil {
			t.Fatal(e)
		}
		if slot >= 0 && cut.Err() == nil && l.mayRead() {
			t.Errorf("lost first ack: second server obtained slot %d, first still reading with %v left", slot, time.Until(l.guard.Load().until))
		}
	})
}

// slowDB answers every query late, each on its own, as a database far away does.
type slowDB struct {
	db    *sql.DB
	delay time.Duration
}

func (d slowDB) Connect(context.Context) (driver.Conn, error) { return d, nil }
func (slowDB) Driver() driver.Driver                          { return nil }
func (slowDB) Close() error                                   { return nil }
func (slowDB) Begin() (driver.Tx, error)                      { return nil, errors.New("not in this test") }
func (slowDB) Prepare(string) (driver.Stmt, error)            { return nil, errors.New("not in this test") }

func (d slowDB) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(d.delay):
	}
	return answerRows(ctx, d.db, query, args)
}

func values(args []driver.NamedValue) []any {
	out := make([]any, len(args))
	for i, a := range args {
		out[i] = a.Value
	}
	return out
}

func answerRows(ctx context.Context, q store.Querier, query string, args []driver.NamedValue) (driver.Rows, error) {
	rows, err := q.QueryContext(ctx, query, values(args)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := &readRows{}
	if out.columns, err = rows.Columns(); err != nil {
		return nil, err
	}
	for rows.Next() {
		row := make([]any, len(out.columns))
		into := make([]any, len(row))
		for i := range row {
			into[i] = &row[i]
		}
		if err := rows.Scan(into...); err != nil {
			return nil, err
		}
		out.rows = append(out.rows, row)
	}
	return out, rows.Err()
}

// lateCommit keeps what it is told and says so late.
type lateCommit struct {
	db    *sql.DB
	delay time.Duration
}

func (d lateCommit) Connect(context.Context) (driver.Conn, error) {
	return &lateConn{lateCommit: d}, nil
}
func (lateCommit) Driver() driver.Driver { return nil }

type lateConn struct {
	lateCommit
	tx *sql.Tx
}

func (c *lateConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("not in this test") }
func (c *lateConn) Close() error                        { return nil }
func (c *lateConn) Begin() (driver.Tx, error)           { return nil, errors.New("not in this test") }
func (c *lateConn) BeginTx(ctx context.Context, _ driver.TxOptions) (driver.Tx, error) {
	tx, err := c.db.BeginTx(ctx, nil)
	c.tx = tx
	return c, err
}

func (c *lateConn) Commit() error {
	err := c.tx.Commit()
	c.tx = nil
	time.Sleep(c.delay)
	return err
}

func (c *lateConn) Rollback() error {
	err := c.tx.Rollback()
	c.tx = nil
	return err
}

type queryExec interface {
	store.Querier
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func (c *lateConn) on() queryExec {
	if c.tx != nil {
		return c.tx
	}
	return c.db
}

func (c *lateConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	return answerRows(ctx, c.on(), query, args)
}

func (c *lateConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	return c.on().ExecContext(ctx, query, values(args)...)
}

type readRows struct {
	columns []string
	rows    [][]any
}

func (r *readRows) Columns() []string { return r.columns }
func (r *readRows) Close() error      { return nil }
func (r *readRows) Next(dest []driver.Value) error {
	if len(r.rows) == 0 {
		return io.EOF
	}
	for i, v := range r.rows[0] {
		dest[i] = v
	}
	r.rows = r.rows[1:]
	return nil
}

// Rounds start every second whatever the earlier ones do, so a database that
// takes longer than that to answer never lets the guard run out.
func TestChannelPlaysOnWithASlowDatabase(t *testing.T) {
	if os.Getenv(store.TestPostgresEnv) != "" {
		t.Skip("virtual clock uses the in-memory database")
	}
	db := store.OpenTest(t)
	synctest.Test(t, func(t *testing.T) {
		s := testService(t, Options{DB: db, Node: "worker", Alone: func() bool { return false }})
		defer s.Close()
		l, cut := placedStream(t, s)
		slow := sql.OpenDB(slowDB{db, 2500 * time.Millisecond})
		defer slow.Close()
		synctest.Wait()
		s.loginPool.mu.Lock() // the renew loop takes it before every round
		s.o.DB = slow
		s.loginPool.mu.Unlock()
		for range 200 {
			time.Sleep(100 * time.Millisecond)
			synctest.Wait()
			if cut.Err() != nil || !l.mayRead() {
				t.Fatal("cut a channel whose renewals all arrived, late")
			}
		}
		if left := time.Until(savedPlace(t, db, l.holder)); left <= 0 {
			t.Fatalf("the place ran out: %v", left)
		}
	})
}

// A short write that lands after a saved long one takes nothing back, neither
// from the place nor from the guard.
func TestALateShortWriteKeepsTheLongPlace(t *testing.T) {
	s := testService(t, Options{Node: "worker", Alone: func() bool { return false }})
	l, _ := placedStream(t, s)
	asked := time.Now()
	s.mu.Lock()
	s.sessions["r"] = &session{recorder: &dvrRecorder{}}
	s.mu.Unlock()
	defer func() { s.mu.Lock(); delete(s.sessions, "r"); s.mu.Unlock() }()
	s.renewNow(t.Context())
	place, guard := savedPlace(t, s.o.DB, l.holder), l.guard.Load().until
	held, wrote, err := s.RenewViewerPlaces(t.Context(), "worker", []string{l.holder}, shortPlaceFor)
	if err != nil || wrote != shortPlaceFor || len(held) != 1 {
		t.Fatalf("the late write: %v %v %v", held, wrote, err)
	}
	s.placesWritten([]*loginLease{l}, held, asked, wrote)
	if got := savedPlace(t, s.o.DB, l.holder); got.Before(place) {
		t.Errorf("the place was shortened by %v", place.Sub(got))
	}
	if got := l.guard.Load().until; got.Before(guard) || guard.Sub(asked) < LoginPlaceFor-placeGuardMargin {
		t.Errorf("the guard went from %v to %v after the write", guard.Sub(asked), got.Sub(asked))
	}
}

// handedOver runs then when the claim's caller asks for its cancel, which is
// after the lease is held and before the lease has it.
type handedOver struct {
	context.Context
	then func()
}

func (c handedOver) Value(key any) any {
	c.then()
	return c.Context.Value(key)
}

func TestALeaseLostBeforeItsReaderIsRefused(t *testing.T) {
	s := testService(t, Options{Node: "worker", Alone: func() bool { return false }})
	src := Source{ID: "pool", LoginPool: true, Auth: &SourceAuth{Type: "xtream", Server: "https://panel.example", Username: "one", Password: "secret"},
		Account: &ProviderAccount{Status: "Active", MaxConnections: 1}}
	s.setSourceEntry(src.ID, authEntry{pool: &src, limit: 1, at: time.Now()})
	held := func() (l *loginLease) {
		s.loginPool.mu.Lock()
		defer s.loginPool.mu.Unlock()
		for _, live := range s.loginPool.live {
			l = live
		}
		return l
	}
	places := func() (n int) {
		if err := s.o.DB.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM livetv_login_slots").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	passed := handedOver{core.WithProviderLeaseCancel(ctx, cancel), func() {
		if l := held(); l != nil {
			pastGuard(l)
		}
	}}
	if release, err := s.reserveVODProvider(passed, src.ID, 1, false); !errors.Is(err, ErrProviderBusy) {
		if release != nil {
			release()
		}
		t.Fatal("handed out a line that nobody can stop reading:", err)
	}
	if held() != nil || places() != 0 {
		t.Fatal("kept a refused line")
	}

	// The reader asks as well: a frozen process reads before its timers run.
	reading := core.WithProviderLeaseCancel(ctx, cancel)
	release, err := s.reserveVODProvider(reading, src.ID, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	raw := strings.NewReader("film")
	body := core.ProviderBody(reading, io.NopCloser(raw))
	if n, err := body.Read(make([]byte, 1)); n != 1 || err != nil {
		t.Fatal("a held line does not read:", n, err)
	}
	pastGuard(held())
	if n, err := body.Read(make([]byte, 1)); n != 0 || err == nil || raw.Len() != 3 || ctx.Err() == nil {
		t.Fatal("read on a line past its guard:", n, err)
	}
}

func TestASlowClaimStillGivesAWorkingTune(t *testing.T) {
	if os.Getenv(store.TestPostgresEnv) != "" {
		t.Skip("virtual clock uses the in-memory database")
	}
	for _, tc := range []string{"waits for the lock", "hears of the commit late"} {
		t.Run(tc, func(t *testing.T) {
			db := store.OpenTest(t)
			synctest.Test(t, func(t *testing.T) {
				s := testService(t, Options{DB: db, Node: "worker", Alone: func() bool { return false }, Transferable: func() bool { return true }})
				defer s.Close()
				synctest.Wait()
				src := Source{ID: "pool", LoginPool: true, Auth: &SourceAuth{Type: "xtream", Server: "https://panel.example", Username: "one", Password: "secret"},
					Account: &ProviderAccount{Status: "Active", MaxConnections: 1}}
				s.setSourceEntry(src.ID, authEntry{pool: &src, at: time.Now()})
				var conn *sql.Conn
				if tc == "waits for the lock" {
					var err error
					if conn, err = db.Conn(t.Context()); err != nil {
						t.Fatal(err)
					}
				} else {
					late := sql.OpenDB(lateCommit{db: db, delay: 5 * time.Second})
					defer late.Close()
					s.loginPool.mu.Lock()
					s.o.DB = late
					s.loginPool.mu.Unlock()
				}
				got := make(chan *loginLease, 1)
				go func() {
					l, err := s.leaseLogin(t.Context(), src.ID, "https://panel.example/live/one/secret/1.ts", http.Header{})
					if err != nil {
						t.Error(err)
					}
					got <- l
				}()
				if conn != nil {
					time.Sleep(5 * time.Second)
					conn.Close()
				}
				l := <-got
				if l == nil {
					return
				}
				defer s.releaseLogin(l)
				synctest.Wait()
				if !l.mayRead() {
					t.Fatal("the tune was lost at birth")
				}
				if left := time.Until(savedPlace(t, db, l.holder)); left != shortPlaceFor {
					t.Fatal("the place does not count from its write:", left)
				}
				time.Sleep(10 * time.Second)
				synctest.Wait()
				if !l.mayRead() {
					t.Fatal("the tune did not last")
				}
			})
		})
	}
}
