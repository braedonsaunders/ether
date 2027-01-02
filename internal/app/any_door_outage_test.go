package app

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"sync"
	"testing"
	"time"
)

// freezableProxy stands between the servers and PostgreSQL. While frozen it
// moves no bytes either way and keeps every connection open, as a paused
// database does.
func freezableProxy(t *testing.T, target string) (addr string, freeze func(bool)) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	moving := make(chan struct{})
	close(moving)
	gate := func() <-chan struct{} {
		mu.Lock()
		defer mu.Unlock()
		return moving
	}
	var conns []net.Conn
	pipe := func(to, from net.Conn) {
		defer to.Close()
		defer from.Close()
		buf := make([]byte, 32<<10)
		for {
			n, err := from.Read(buf)
			<-gate()
			if n > 0 {
				if _, e := to.Write(buf[:n]); e != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}
	go func() {
		for {
			in, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				<-gate()
				out, err := net.Dial("tcp", target)
				if err != nil {
					in.Close()
					return
				}
				mu.Lock()
				conns = append(conns, in, out)
				mu.Unlock()
				go pipe(out, in)
				pipe(in, out)
			}()
		}
	}()
	frozen := false
	freeze = func(stop bool) {
		mu.Lock()
		defer mu.Unlock()
		if stop == frozen {
			return
		}
		if frozen = stop; stop {
			moving = make(chan struct{})
		} else {
			close(moving)
		}
	}
	t.Cleanup(func() {
		freeze(false)
		l.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			c.Close()
		}
	})
	return l.Addr().String(), freeze
}

// A film that another server converts plays on while the database is away, and
// afterwards, also when the app skips during the outage and that server has to
// open its input anew. When that server dies during the outage, the film goes on
// as soon as the database answers.
func TestConversionThroughDatabaseOutage(t *testing.T) {
	for _, name := range []string{"converter-stays", "converter-reopens", "converter-dies"} {
		t.Run(name, func(t *testing.T) { conversionThroughOutage(t, name) })
	}
}

// probe asks as a balancer does. An answer that comes only once the database is
// back is none: the balancer has taken the server out by then.
func probe(t *testing.T, address string) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

func conversionThroughOutage(t *testing.T, what string) {
	ctx := t.Context()
	lost := what == "converter-dies"
	var freeze func(bool)
	f := newConvertedFilm(t, pairOptions{through: func(database string) string {
		u, err := url.Parse(database)
		if err != nil {
			t.Fatal(err)
		}
		u.Host, freeze = freezableProxy(t, u.Host)
		return u.String()
	}})
	var lease int64
	if err := f.a.db.QueryRowContext(ctx, `SELECT deadline FROM placement_sessions WHERE session=?`, f.session).Scan(&lease); err != nil {
		t.Fatal(err)
	}

	freeze(true)
	thawed := make(chan struct{})
	time.AfterFunc(time.Minute, func() { freeze(false); close(thawed) })
	away := func() bool {
		select {
		case <-thawed:
			return false
		default:
			return true
		}
	}
	if what == "converter-reopens" {
		f.next = len(f.segments) - 6
	}
	before := f.next
	if lost {
		time.Sleep(10 * time.Second)
		f.kill()
		<-thawed
	} else {
		// The app is never told of an error. A server that can't give a piece
		// yet holds the request. Nor is a balancer, or whatever restarts a server
		// that doesn't answer: that would end the play.
		refused := false
		for away() && f.next < len(f.segments) {
			f.play()
			for _, server := range f.pair.urls {
				refused = refused || probe(t, server+"/ether/api/bootstrap") == http.StatusServiceUnavailable
				for _, path := range []string{"/ether/api/ready", "/ether/api/health"} {
					if code := probe(t, server+path); code != http.StatusOK {
						t.Fatalf("%s says %d while no server has the database", path, code)
					}
				}
			}
			time.Sleep(time.Minute / time.Duration(len(f.segments)-6))
		}
		<-thawed
		if !refused {
			t.Fatal("no server noticed that the database was away")
		}
		if f.next-before < 4 {
			t.Fatalf("only %d pieces while the database was away", f.next-before)
		}
	}
	for range min(3, len(f.segments)-f.next) {
		f.play()
	}
	// Only another conversion can have made those, the first one's server being
	// gone.
	if lost {
		return
	}
	// The converting server's lease is renewed, so it converts past the first one.
	until(t, "renewed lease on the same server", func() bool {
		var node string
		var deadline int64
		err := f.a.db.QueryRowContext(ctx, `SELECT node,deadline FROM placement_sessions WHERE session=? AND retired=0`, f.session).Scan(&node, &deadline)
		return err == nil && node == f.converter && deadline > lease
	})
}
