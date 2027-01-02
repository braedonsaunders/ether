package playback

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func listCaps(player string) core.ClientCaps {
	caps := defaultCaps("list-" + player)
	caps.Protocol, caps.App, caps.ClientIP = "xtream", "list", "192.0.2.7"
	return caps
}

// Apps for lists never say that somebody has left a film. It is in use while a request for
// it is open, however long; it counts as left at once when the app broke the last one off,
// and some time after one that was answered whole or that Ether ended.
func TestWhenAFilmCountsAsLeft(t *testing.T) {
	gone, leave := context.WithCancel(t.Context())
	leave()
	type step struct {
		pieces, open bool
		ctx          context.Context
		err          error
	}
	for name, tc := range map[string]struct {
		last step
		in   time.Duration
		busy bool
	}{
		"open":                        {last: step{open: true}, busy: true},
		"the app broke it off":        {last: step{ctx: gone}},
		"the app's connection is cut": {last: step{err: syscall.ECONNRESET}},
		"sent whole":                  {last: step{}, in: filmFileLeft},
		"ended by Ether":              {last: step{err: errors.New("source gone")}, in: filmFileLeft},
		"a piece":                     {last: step{pieces: true}, in: filmPiecesLeft},
		"a piece broken off":          {last: step{pieces: true, ctx: gone}, in: filmPiecesLeft},
	} {
		t.Run(name, func(t *testing.T) {
			start := time.Now()
			now := start
			var f filmRequests
			if in, busy := f.left(start, now); busy || in != filmFileLeft {
				t.Fatal("before anything was asked for", in, busy)
			}
			ctx := tc.last.ctx
			if ctx == nil {
				ctx = t.Context()
			}
			end := f.begin(ctx, !tc.last.pieces, func() time.Time { return now })
			now = now.Add(time.Hour)
			if !tc.last.open {
				end(tc.last.err)
			}
			if in, busy := f.left(start, now); in != tc.in || busy != tc.busy {
				t.Fatalf("left in %s, busy %t; want %s, %t", in, busy, tc.in, tc.busy)
			}
			if in, busy := f.left(start, now.Add(tc.in)); in != 0 || busy != tc.busy {
				t.Fatalf("%s later: left in %s, busy %t", tc.in, in, busy)
			}
			f.begin(t.Context(), true, func() time.Time { return now })
			if _, busy := f.left(start, now); !busy {
				t.Fatal("a seek asks again, and the film isn't in use")
			}
		})
	}
}

// A press ends a film only while nobody watches it, only of its own viewer and address, and
// never one that began after it.
func TestAPressEndsOnlyAFilmThatWasLeft(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("A", 4<<20, time.Minute)}, []string{"A"})
	film, err := h.m.Prepare(t.Context(), owner, movieKey, listCaps("film"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.m.Prepare(t.Context(), owner, movie2, defaultCaps("named app")); err != nil {
		t.Fatal(err)
	}
	pressed := h.clock.Now().Add(time.Second)
	left := func(viewer int64, ip string, pressed time.Time) int {
		return len(h.m.FilmLeavers(viewer, ip, pressed))
	}
	if left(owner.ID, "192.0.2.7", pressed) != 1 || left(friend.ID, "192.0.2.7", pressed) != 0 || left(owner.ID, "192.0.2.8", pressed) != 0 ||
		left(owner.ID, "192.0.2.7", h.clock.Now().Add(-time.Second)) != 0 {
		t.Fatal("whose film it is", h.m.FilmLeavers(owner.ID, "192.0.2.7", pressed))
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.m.ServeRange(w, r, film.ID) }))
	defer server.Close()
	ctx, leave := context.WithCancel(t.Context())
	defer leave()
	r, _ := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
	watching, err := server.Client().Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer watching.Body.Close()
	if _, err := watching.Body.Read(make([]byte, 100)); err != nil {
		t.Fatal(err)
	}
	if f := h.m.FilmLeavers(owner.ID, "192.0.2.7", pressed); len(f) == 1 && f[0].Busy {
		if h.m.EndFilmLeaver(t.Context(), film.ID, owner.ID, "192.0.2.7", pressed) {
			t.Fatal("a film that was being watched ended")
		}
	} else {
		t.Log("the whole film was sent at once", f)
	}
	leave()
	h.clock.Advance(filmFileLeft)
	for deadline := time.Now().Add(time.Minute); !h.m.EndFilmLeaver(t.Context(), film.ID, owner.ID, "192.0.2.7", pressed); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("a film that was left didn't end")
		}
	}
	if _, ok := h.m.Session(film.ID); ok || len(h.m.Sessions()) != 1 {
		t.Fatal("the wrong film ended")
	}
}

// A sign-in with a limit of its own keeps to it over its films and channels, while the
// viewer may have more. A film that makes its place afterwards may open one above it.
func TestASignInHasALimitOfItsOwn(t *testing.T) {
	for _, viewer := range []int{-1, 3} {
		h := newHarness(t, []*fakeRelease{mkv("A", 10000, time.Minute)}, []string{"A"})
		u := *friend
		u.StreamLimit = viewer
		caps := func(player string) core.ClientCaps {
			c := listCaps(player)
			c.AppLimit = 1
			return c
		}
		if err := h.m.BeginChannel(&u, caps("channel"), "a-live-channel-group"); err != nil {
			t.Fatal(err)
		}
		if err := h.m.BeginChannel(&u, caps("other"), "another-channel-group"); !errors.Is(err, core.ErrStreamLimit) {
			t.Fatal("a second channel of the sign-in", err)
		}
		if _, err := h.m.Prepare(t.Context(), &u, movieKey, caps("film")); !errors.As(err, new(*core.ViewerStreamLimitError)) {
			t.Fatal("a film beside the channel of the sign-in", err)
		}
		if _, err := h.m.Prepare(core.WithPlaceLater(t.Context()), &u, movieKey, caps("film")); err != nil {
			t.Fatal("a film that makes its place later", err)
		}
		if _, err := h.m.Prepare(core.WithPlaceLater(t.Context()), &u, movie2, caps("second film")); !errors.Is(err, core.ErrStreamLimit) {
			t.Fatal("two above the limit", err)
		}
		if _, err := h.m.Prepare(t.Context(), &u, movie3, defaultCaps("named app")); err != nil && viewer < 0 {
			t.Fatal("another app of the same viewer", err)
		}
	}
}

// A film as one file belongs to whoever takes something of it. Forty-five seconds without
// that, and a newer press of the same viewer has its place, from any app and address.
func TestAFilmBelongsToWhoeverTakesIt(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("A", 64<<20, time.Hour)}, []string{"A"})
	caps := defaultCaps("webdav-box")
	caps.Protocol, caps.ClientIP = "webdav", "192.0.2.7"
	film, err := h.m.Prepare(t.Context(), owner, movieKey, caps)
	if err != nil {
		t.Fatal(err)
	}
	// Between them are no buffers, which could go on taking after the player has stopped.
	line := &directLine{ends: make(chan net.Conn), closed: make(chan struct{})}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.m.ServeRange(w, r, film.ID) })}
	go server.Serve(line)
	defer server.Close()
	player := &http.Client{Transport: &http.Transport{DialContext: line.dial}}
	defer player.CloseIdleConnections()
	idle := func() []core.FilmLeaver { return h.m.FilmLeavers(owner.ID, "", h.clock.Now().Add(time.Second)) }
	open := func() *http.Response {
		r, err := player.Get("http://film.test/")
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	s := h.m.lookup(film.ID)
	stuck := func() bool {
		s.asked.mu.Lock()
		defer s.asked.mu.Unlock()
		return s.asked.open > 0 && s.asked.open == s.asked.writing
	}
	wait := func(what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(time.Minute); !ok(); time.Sleep(time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("not within a minute:", what)
			}
		}
	}
	settled := func() { // the app has taken all it wants, and the next part waits for it
		wait("the film waits for its app", func() bool {
			if !stuck() {
				return false
			}
			s.asked.mu.Lock()
			n := s.asked.taken
			s.asked.mu.Unlock()
			time.Sleep(50 * time.Millisecond)
			s.asked.mu.Lock()
			defer s.asked.mu.Unlock()
			return n.Equal(s.asked.taken) && s.asked.writing > 0
		})
	}

	// A player that opens a new range every ten seconds.
	for range 8 {
		r := open()
		if _, err := io.CopyN(io.Discard, r.Body, 1<<20); err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		wait("its end", func() bool { s.asked.mu.Lock(); defer s.asked.mu.Unlock(); return s.asked.open == 0 })
		h.clock.Advance(10 * time.Second)
		if f := idle(); len(f) != 0 {
			t.Fatal("a film that is watched in short ranges", f)
		}
	}
	// One long answer of which the player takes something every ten seconds.
	r := open()
	defer r.Body.Close()
	settled()
	for range 6 {
		h.clock.Advance(10 * time.Second)
		if _, err := io.CopyN(io.Discard, r.Body, 12<<20/4); err != nil {
			t.Fatal(err)
		}
		wait("it takes something", func() bool { return len(idle()) == 0 })
		settled()
	}
	// Then nothing more.
	pressed := h.clock.Now()
	h.clock.Advance(filmQuiet)
	if f := idle(); len(f) != 1 || f[0].LeftIn != filmUntaken-filmQuiet {
		t.Fatal("after", filmQuiet, f)
	}
	h.clock.Advance(filmUntaken - filmQuiet - time.Millisecond)
	if h.m.EndFilmLeaver(t.Context(), film.ID, owner.ID, "", pressed) {
		t.Fatal("it ended too early")
	}
	h.clock.Advance(time.Millisecond)
	if h.m.EndFilmLeaver(t.Context(), film.ID, friend.ID, "", pressed) || !h.m.EndFilmLeaver(t.Context(), film.ID, owner.ID, "", pressed) {
		t.Fatal("a newer press of its viewer, and only that, has its place")
	}
}

// An app that waits for Ether watches, and so does one that says what it does.
func TestAFilmThatWaitsForEtherIsWatched(t *testing.T) {
	now := time.Now()
	var f filmRequests
	f.begin(t.Context(), true, func() time.Time { return now })
	if _, ok := f.untaken(now, now.Add(time.Hour)); ok {
		t.Fatal("nothing has been sent to it yet")
	}
	f.offer(now)
	if in, ok := f.untaken(now, now.Add(time.Hour)); !ok || in != 0 {
		t.Fatal("it takes nothing", in, ok)
	}
	f.took(1, now)
	if _, ok := f.untaken(now, now.Add(time.Hour)); ok {
		t.Fatal("it took all there was")
	}
	h := newHarness(t, []*fakeRelease{mkv("A", 1<<20, time.Minute)}, []string{"A"})
	if _, err := h.m.Prepare(t.Context(), owner, movieKey, defaultCaps("named app")); err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(time.Hour)
	if f := h.m.FilmLeavers(owner.ID, "", h.clock.Now()); len(f) != 0 {
		t.Fatal("an app that reports", f)
	}
}

// The source of one request breaks off, and its app doesn't take the end of that answer.
// Another request of the film waits for Ether meanwhile: it is watched.
func TestABrokenAnswerDoesNotHideWhoWaits(t *testing.T) {
	a := mkv("A", 64<<20, time.Hour)
	h := newHarness(t, []*fakeRelease{a, mkv("B", 64<<20, time.Hour)}, []string{"A", "B"})
	caps := defaultCaps("webdav-box")
	caps.Protocol = "webdav"
	film, err := h.m.Prepare(t.Context(), owner, movieKey, caps)
	if err != nil {
		t.Fatal(err)
	}
	line := &directLine{ends: make(chan net.Conn), closed: make(chan struct{})}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.m.ServeRange(w, r, film.ID) })}
	go server.Serve(line)
	defer server.Close()
	asked := &h.m.lookup(film.ID).asked
	defer asked.begin(t.Context(), true, h.clock.Now)(nil)
	a.setFail(12<<20+1000, 64<<20, nil)
	app, err := line.dial(t.Context(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	if _, err := io.WriteString(app, "GET / HTTP/1.1\r\nHost: film.test\r\nRange: bytes=8388608-\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	taken, err := http.ReadResponse(bufio.NewReader(app), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Body.Close()
	if _, err := io.CopyN(io.Discard, taken.Body, 4<<20); err != nil {
		t.Fatal(err)
	}
	for asks := 0; ; time.Sleep(time.Millisecond) { // the last thousand bytes wait for it
		asked.mu.Lock()
		open, ended := asked.open, !asked.ended.IsZero()
		asked.mu.Unlock()
		if ended {
			if asks++; open != 1 {
				t.Fatal(open, "requests are open")
			} else if asks > 100 {
				break
			}
		}
	}
	h.clock.Advance(time.Hour)
	if f := h.m.FilmLeavers(owner.ID, "", h.clock.Now()); len(f) != 0 {
		t.Fatal("a film that waits for Ether counts as left", f)
	}
}

// directLine is a network without buffers: what is written has been read.
type directLine struct {
	ends   chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func (l *directLine) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	here, there := net.Pipe()
	select {
	case l.ends <- there:
		return here, nil
	case <-l.closed:
		return nil, net.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (l *directLine) Accept() (net.Conn, error) {
	select {
	case c := <-l.ends:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *directLine) Close() error   { l.once.Do(func() { close(l.closed) }); return nil }
func (l *directLine) Addr() net.Addr { return &net.UnixAddr{Name: "film", Net: "unix"} }
