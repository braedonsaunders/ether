package store

import (
	"context"
	"errors"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// slowDisk has the pool's openings wait until the disk answers, one word on answers for
// each, or for ever when it is closed. begun counts them.
func slowDisk(pool *sqliteConns) (answers chan struct{}, begun *atomic.Int32) {
	quick := pool.open
	answers, begun = make(chan struct{}), new(atomic.Int32)
	pool.open = func(ctx context.Context) (*sqliteConn, error) {
		begun.Add(1)
		select {
		case <-answers:
			return quick(ctx)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return answers, begun
}

// On a slow disk opening a connection takes longer than some callers wait. One that tried
// again every second left an opening behind each time, until those had every place of the
// pool and read the schema all at once: a player's report got no answer for 30 s. Now the
// next caller waits for the one that is under way.
func TestCallersThatGaveUpLeaveNoRowOfOpenings(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool, _ := newTestConns(16)
		long, err := pool.take(t.Context(), false)
		if err != nil {
			t.Fatal(err)
		}
		answers, begun := slowDisk(pool)
		for range 14 {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			if _, err := pool.take(ctx, true); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("the impatient caller got %v", err)
			}
			cancel()
		}
		if n := begun.Load(); n != 1 {
			t.Errorf("%d connections are being opened for callers that have all left, want 1", n)
		}
		type taken struct {
			conn *sqliteConn
			err  error
		}
		reports := make(chan taken, 2)
		report := func() {
			conn, err := pool.take(t.Context(), false)
			reports <- taken{conn, err}
		}
		go report()
		synctest.Wait()
		if n := begun.Load(); n != 1 {
			t.Errorf("the report had a connection opened of its own, the %dth", n)
		}
		// Two who wait need two.
		go report()
		synctest.Wait()
		if n := begun.Load(); n != 2 {
			t.Errorf("%d connections are being opened for two callers", n)
		}
		close(answers)
		for range 2 {
			got := <-reports
			if got.err != nil {
				t.Fatal(got.err)
			}
			defer pool.put(got.conn, true)
		}
		if err := pool.put(long, true); err != nil {
			t.Fatal(err)
		}
	})
}

// The one under way is somebody's again: in the line of those that read the schema it goes
// before what nobody waits for. When it fails, whoever counted on it opens one.
func TestAnOpeningLeftBehindServesTheNextCaller(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool, _ := newTestConns(4)
		long, err := pool.take(t.Context(), false)
		if err != nil {
			t.Fatal(err)
		}
		quick, fail := pool.open, make(chan struct{})
		var first func() bool
		pool.open = func(ctx context.Context) (*sqliteConn, error) {
			first = firstInLine(ctx)
			select {
			case <-fail:
				return nil, errors.New("the disk is gone")
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		ctx, cancel := context.WithCancel(t.Context())
		left := make(chan error, 1)
		go func() {
			_, err := pool.take(ctx, false)
			left <- err
		}()
		synctest.Wait()
		if !first() {
			t.Error("a connection that somebody waits for stands behind the others")
		}
		cancel()
		<-left
		if first() {
			t.Error("a connection that nobody waits for stands before the others")
		}
		next := make(chan error, 1)
		go func() {
			conn, err := pool.take(t.Context(), false)
			if err == nil {
				err = pool.put(conn, true)
			}
			next <- err
		}()
		synctest.Wait()
		if !first() {
			t.Error("the next caller counts on it, and it stands behind the others")
		}
		pool.mu.Lock()
		pool.open = quick
		pool.mu.Unlock()
		close(fail)
		if err := <-next; err != nil {
			t.Fatal(err)
		}
		if err := pool.put(long, true); err != nil {
			t.Fatal(err)
		}
	})
}

// Where several are in use, one or two more are ready before anybody needs them: a list
// or a count can keep one for minutes, and then a disk that is busy with them has to read
// the schema for whoever comes next.
func TestAConnectionIsReadyBesideLongReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool, _ := newTestConns(6)
		answers, begun := slowDisk(pool)
		close(answers)
		var long []*sqliteConn
		read := func() {
			t.Helper()
			conn, err := pool.take(t.Context(), false)
			if err != nil {
				t.Fatal(err)
			}
			long = append(long, conn)
			synctest.Wait()
		}
		read()
		read()
		if n := begun.Load(); n != 2 {
			t.Fatalf("%d connections for two reads: a quiet server opens none ahead", n)
		}
		read()
		if n := begun.Load(); n != 5 {
			t.Fatalf("%d connections were opened for three reads, want two more", n)
		}
		_, begun = slowDisk(pool) // the reads keep it busy from here on
		read()
		// Whoever reports what is playing doesn't wait for the disk.
		conn, err := pool.take(t.Context(), false)
		if err != nil {
			t.Fatal(err)
		}
		if err := pool.put(conn, true); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if n := begun.Load(); n != 1 {
			t.Errorf("%d are being opened ahead, want the one place that is left", n)
		}
		for _, conn := range long {
			if err := pool.put(conn, true); err != nil {
				t.Fatal(err)
			}
		}
		if err := pool.close(); err != nil {
			t.Fatal(err)
		}
	})
}

// An opening that has handed its connection over is none any more, though its goroutine
// has not ended yet: whoever comes in between has one opened.
func TestAnOpeningThatHandedOverIsNotWaitedFor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for name, left := range map[string]bool{"to its caller": false, "to nobody, and somebody took it": true} {
			pool, _ := newTestConns(3)
			long, err := pool.take(t.Context(), false)
			if err != nil {
				t.Fatal(err)
			}
			answers, begun := slowDisk(pool)
			ctx, cancel := context.WithCancel(t.Context())
			taken := make(chan *sqliteConn, 1)
			go func() {
				conn, _ := pool.take(ctx, false)
				taken <- conn
			}()
			synctest.Wait()
			// The goroutine stands before its last step.
			pool.mu.Lock()
			pool.opening[&connWaiter{}] = func() {}
			pool.mu.Unlock()
			if left {
				cancel()
				<-taken
			}
			answers <- struct{}{}
			synctest.Wait()
			second := (*sqliteConn)(nil)
			if left {
				if second, err = pool.take(t.Context(), false); err != nil {
					t.Fatal(err)
				}
			} else {
				second = <-taken
			}
			next := make(chan *sqliteConn, 1)
			go func() {
				conn, _ := pool.take(t.Context(), false)
				next <- conn
			}()
			synctest.Wait()
			if n := begun.Load(); n != 2 {
				t.Errorf("handed %s: %d connections were opened, want one for the caller who came then, too", name, n)
				_ = pool.put(second, true)
				second = nil
			} else {
				answers <- struct{}{}
			}
			_ = pool.put(<-next, true)
			if second != nil {
				_ = pool.put(second, true)
			}
			_ = pool.put(long, true)
			cancel()
		}
	})
}

// Whoever waits has a connection coming, always: one is idle or being opened for each
// caller in the line, or the pool has all it may have.
func TestEveryCallerInTheLineHasAConnectionComing(t *testing.T) {
	for seed := range uint64(40) {
		synctest.Test(t, func(t *testing.T) {
			pool, _ := newTestConns(3 + int(seed%5))
			quick := pool.open
			var mu sync.Mutex
			rng := rand.New(rand.NewPCG(seed, 1))
			pick := func(n int) int { mu.Lock(); defer mu.Unlock(); return rng.IntN(n) }
			pool.open = func(ctx context.Context) (*sqliteConn, error) {
				select {
				case <-time.After(time.Duration(pick(40)) * time.Millisecond):
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				if pick(5) == 0 {
					return nil, errors.New("not this time")
				}
				return quick(ctx)
			}
			check := func() {
				pool.mu.Lock()
				defer pool.mu.Unlock()
				if waiting, coming := pool.waiting.Len(), len(pool.idle)+pool.coming; waiting > coming && pool.live < pool.capacity || pool.coming < 0 || pool.live > pool.capacity {
					t.Errorf("seed %d: %d wait, %d idle, %d being opened, %d of %d places", seed, waiting, len(pool.idle), pool.coming, pool.live, pool.capacity)
				}
			}
			var callers sync.WaitGroup
			for range 60 {
				callers.Go(func() {
					time.Sleep(time.Duration(pick(200)) * time.Millisecond)
					ctx, cancel := context.WithTimeout(t.Context(), time.Duration(1+pick(80))*time.Millisecond)
					defer cancel()
					if pick(3) == 0 {
						ctx = t.Context() // This one waits however long it takes.
					}
					check()
					conn, err := pool.take(ctx, pick(8) == 0)
					check()
					if err != nil {
						return
					}
					time.Sleep(time.Duration(pick(60)) * time.Millisecond)
					_ = pool.put(conn, pick(10) != 0)
					check()
				})
			}
			callers.Wait()
			synctest.Wait()
			time.Sleep(time.Second)
			check()
			if held, waiting := poolState(pool); held != 0 || waiting != 0 || pool.coming != 0 {
				t.Errorf("seed %d: %d held, %d wait, %d being opened after everybody has left", seed, held, waiting, pool.coming)
			}
			if err := pool.close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Whoever closes a database may replace or delete its file next, and Windows refuses that
// while a connection has it open. An opening that the close ends hands its connection to
// those that are closed off the request path, and the last one copies the write-ahead log.
func TestCloseWaitsForAConnectionThatWasBeingOpened(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		over := false
		pool := newSQLiteConns(func(ctx context.Context) (*sqliteConn, error) {
			<-ctx.Done()
			return nil, errors.Join(ctx.Err(), retireSQLiteConnection(func() error {
				time.Sleep(time.Second)
				over = true
				return nil
			}))
		}, nil, 1)
		pool.mu.Lock()
		pool.live++
		pool.beginOpening(&connWaiter{ready: make(chan *sqliteConn, 1), opening: true, out: true}, nil, always(false))
		pool.mu.Unlock()
		synctest.Wait()
		if err := pool.close(); err != nil {
			t.Fatal(err)
		}
		if !over {
			t.Error("the close returned while a connection still had the file open")
		}
		time.Sleep(time.Minute) // for a closer that nobody waited for
	})
}
