package usenet

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// silentArticleServer serves every article but those whose ID begins with "slow", to which
// it says nothing. While dead is set it says nothing to any command after the login.
type silentArticleServer struct {
	dead   atomic.Bool
	dials  atomic.Int32
	mu     sync.Mutex
	bodies map[string]int // asked at each provider
}

func (s *silentArticleServer) asked(addr string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bodies[addr]
}

func (s *silentArticleServer) dial(t *testing.T) func(context.Context, string, string) (net.Conn, error) {
	reply := pipelineReply(t, "movie")
	return func(_ context.Context, _, addr string) (net.Conn, error) {
		client, server := net.Pipe()
		s.dials.Add(1)
		go func() {
			defer server.Close()
			in := bufio.NewScanner(server)
			fmt.Fprint(server, "200 ready\r\n")
			for in.Scan() {
				cmd := strings.ToUpper(in.Text())
				switch {
				case strings.HasPrefix(cmd, "BODY"):
					s.mu.Lock()
					s.bodies[addr]++
					s.mu.Unlock()
					if addr == "a.test:119" && (s.dead.Load() || strings.Contains(cmd, "SLOW")) {
						continue
					}
					fmt.Fprint(server, reply)
				case addr == "a.test:119" && s.dead.Load():
				case strings.HasPrefix(cmd, "STAT") && strings.Contains(cmd, "SLOW"):
				case strings.HasPrefix(cmd, "STAT"):
					if strings.Contains(cmd, "LATE") {
						time.Sleep(900 * time.Millisecond)
					}
					fmt.Fprintf(server, "223 0 %s\r\n", strings.TrimSpace(in.Text()[4:]))
				case strings.HasPrefix(cmd, "DATE"):
					fmt.Fprint(server, "111 20261227000000\r\n")
				default:
					fmt.Fprint(server, "281 ok\r\n")
				}
			}
		}()
		return client, nil
	}
}

func newSilentArticles(t *testing.T, providers ...config.UsenetProvider) (*Fetcher, *silentArticleServer) {
	s := &silentArticleServer{bodies: map[string]int{}}
	return newFetcher(t, providers, Options{DialContext: s.dial(t), MinIdle: -1, KeepAlive: -1, Retries: -1}), s
}

// Copies nobody answers for do not close their account: another copy on it is read at once.
func TestSilentArticlesDoNotCloseTheirAccount(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, _ := newSilentArticles(t, stallTestProvider("a", false))
		var wg sync.WaitGroup
		for i := range 12 {
			wg.Go(func() { _, _ = f.Body(t.Context(), fmt.Sprintf("slow%d@x", i), nil, core.PriorityLive) })
		}
		wg.Wait()
		if st := statsFor(f, "a"); st.State != StateBackoff {
			t.Fatalf("the provider is reported as %q", st.State)
		}
		pressed := time.Now()
		if data, err := f.Body(t.Context(), "good@x", nil, core.PriorityLive); err != nil || string(data) != "movie" {
			t.Fatalf("the good copy: %q, %v", data, err)
		}
		if took := time.Since(pressed); took != 0 {
			t.Fatalf("the good copy waited %s", took)
		}
		if st := statsFor(f, "a"); st.State != StateOK {
			t.Fatalf("after an article the provider is reported as %q", st.State)
		}
	})
}

// Of a provider that answers nothing any more one request at a time takes the harm. The
// others go to the next account, and it comes first again once it answers.
func TestSilentAccountIsAskedLast(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, s := newSilentArticles(t, stallTestProvider("a", false), stallTestProvider("b", true))
		s.dead.Store(true)
		for i := range minCommandSocketFailures {
			if _, err := f.Body(t.Context(), fmt.Sprintf("first%d@x", i), nil, core.PriorityLive); err != nil {
				t.Fatal(err)
			}
		}
		before := s.asked("a.test:119")
		read := func(id string) time.Duration {
			t.Helper()
			at := time.Now()
			if _, err := f.Body(t.Context(), id, nil, core.PriorityLive); err != nil {
				t.Fatal(err)
			}
			return time.Since(at)
		}
		for i := range 20 {
			if took := read(fmt.Sprintf("next%d@x", i)); took != 0 {
				t.Fatalf("article %d waited %s for the silent account", i, took)
			}
		}
		if n := s.asked("a.test:119"); n != before {
			t.Fatalf("the silent account was asked %d times more", n-before)
		}
		// When its time is over one request finds out, however many come.
		time.Sleep(silentAskedLast)
		var wg sync.WaitGroup
		wg.Go(func() { _, _ = f.Body(t.Context(), "trial@x", nil, core.PriorityLive) })
		synctest.Wait()
		for i := range 20 {
			if took := read(fmt.Sprintf("later%d@x", i)); took != 0 {
				t.Fatalf("article %d waited %s beside the one that finds out", i, took)
			}
		}
		wg.Wait()
		if n := s.asked("a.test:119"); n != before+1 {
			t.Fatalf("%d requests waited for the silent account, want 1", n-before)
		}
		s.dead.Store(false)
		time.Sleep(silentAskedLast)
		read("back@x")
		at := s.asked("a.test:119")
		read("again@x")
		if n := s.asked("a.test:119"); n != at+1 {
			t.Fatal("the account answers again and is not the first one asked")
		}
	})
}
