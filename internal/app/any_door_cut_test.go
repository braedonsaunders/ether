package app

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/url"
	"sync"
	"testing"
	"time"
)

// One server alone loses the database, and the balancer has not noticed yet. It
// gives the pieces of a running play, or lets the app wait: it never says that
// the app is not signed in, or that there is nothing. That holds also once
// another server has taken the play over.
func TestPieceThroughAServerCutFromTheDatabase(t *testing.T) {
	// A database that says nothing and one that drops every connection fail in
	// different places.
	t.Run("silent", func(t *testing.T) { pieceThroughACutServer(t, freezableProxy) })
	t.Run("refused", func(t *testing.T) { pieceThroughACutServer(t, droppingProxy) })
}

func pieceThroughACutServer(t *testing.T, proxy func(*testing.T, string) (string, func(bool))) {
	var cut func(bool)
	f := newConvertedFilm(t, pairOptions{apart: func(server int, database string) string {
		if server != 0 {
			return database
		}
		u, err := url.Parse(database)
		if err != nil {
			t.Fatal(err)
		}
		u.Host, cut = proxy(t, u.Host)
		return u.String()
	}})
	// ask gives a server a moment to answer; a request it holds is not an answer.
	ask := func(server, piece string, header http.Header) int {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, server+piece, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header = header.Clone()
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Logf("%s held", server)
			return 0
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Logf("%s: %d %q %.80q", server, resp.StatusCode, resp.Header.Get("X-Ether-Media-Error"), body)
		}
		return resp.StatusCode
	}
	check := func(who, server string, header http.Header) {
		t.Helper()
		// A server that keeps enough can give the film to its end.
		piece := f.segments[min(f.next, len(f.segments)-1)]
		switch status := ask(server, piece, header); status {
		case http.StatusOK:
			f.next++
		case 0, http.StatusServiceUnavailable:
		default:
			t.Fatalf("%s, piece %d: %d", who, f.next, status)
		}
	}
	defer cut(false)
	cut(true)
	// As a web player asks, with the address alone, and as an app that sends its
	// sign-in along.
	for start := time.Now(); time.Since(start) < 20*time.Second && f.next < len(f.segments)/2; time.Sleep(300 * time.Millisecond) {
		check("the cut server", f.door, nil)
		check("the cut server", f.door, f.app.header)
	}
	// The balancer has moved the app.
	for range 2 {
		check("the other server", f.peer, f.app.header)
	}
	for range 3 {
		check("the cut server, after another took the play over", f.door, nil)
		check("the cut server, after another took the play over", f.door, f.app.header)
	}
}

// droppingProxy passes connections on to target until cut; then it closes those
// it has and each new one at once.
func droppingProxy(t *testing.T, target string) (addr string, cut func(bool)) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var down bool
	var conns []net.Conn
	// keep reports false while the database can't be reached.
	keep := func(c ...net.Conn) bool {
		mu.Lock()
		defer mu.Unlock()
		if down {
			for _, c := range c {
				c.Close()
			}
			return false
		}
		conns = append(conns, c...)
		return true
	}
	go func() {
		for {
			in, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				out, err := net.Dial("tcp", target)
				if err != nil {
					in.Close()
					return
				}
				if !keep(in, out) {
					return
				}
				go func() {
					_, _ = io.Copy(out, in)
					out.Close()
				}()
				_, _ = io.Copy(in, out)
				in.Close()
			}()
		}
	}()
	cut = func(stop bool) {
		mu.Lock()
		defer mu.Unlock()
		down = stop
		if stop {
			for _, c := range conns {
				c.Close()
			}
			conns = nil
		}
	}
	t.Cleanup(func() {
		l.Close()
		cut(true)
	})
	return l.Addr().String(), cut
}
