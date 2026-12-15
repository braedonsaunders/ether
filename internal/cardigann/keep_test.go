package cardigann

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestKeepDefersLogin(t *testing.T) {
	for _, warm := range []bool{false, true} {
		t.Run(map[bool]string{false: "cold", true: "expired"}[warm], func(t *testing.T) {
			site := newPrivateSite(t)
			srv := httptest.NewServer(http.HandlerFunc(site.serve))
			defer srv.Close()
			touched := false
			r := testRunner(t, loadDef(t, "private.yml"), srv.URL, runnerSetup{settings: aliceSettings, lock: func(ctx context.Context, key string) (func(), error) {
				if core.KeepWork(ctx) {
					touched = true
				}
				return func() {}, nil
			}})
			r.setLoggedIn(warm)
			ctx, coverage := core.WithSearchCoverage(core.WithKeptBackground(t.Context()))
			q := core.SearchRequest{Type: core.TypeMovie, Title: "Private Film"}
			rows, err := r.Search(ctx, q, nil, nil, nil)
			if touched || site.loginCount() != 0 || !errors.Is(err, core.ErrIndexerHostBusy) || !coverage.Incomplete() || len(rows) != 0 || !r.loginFailedAt.IsZero() {
				t.Fatalf("login lock %v, logins %d, incomplete %v, err %v", touched, site.loginCount(), coverage.Incomplete(), err)
			}
			if logged, _ := r.session(); logged != warm {
				t.Fatal("Keep changed session state")
			}
			rows, err = r.Search(core.WithExplicitPlay(t.Context()), q, nil, nil, nil)
			if err != nil || len(rows) == 0 || site.loginCount() != 1 {
				t.Fatal("Play could not login", err)
			}
			rows, err = r.Search(ctx, q, nil, nil, nil)
			if err != nil || len(rows) == 0 || touched || site.loginCount() != 1 {
				t.Fatal("warm session", err)
			}
		})
	}
}

func TestKeepRequestDelay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := core.WithKeptBackground(t.Context())
		s := &httpSession{delay: time.Minute}
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := s.pace(cancelled); !errors.Is(err, context.Canceled) || !s.last.IsZero() {
			t.Errorf("cancelled Keep took a departure: %v, %v", err, s.last)
		}
		_, err := s.acquireHost(ctx, "https://fakepublic.invalid/", func() error { return core.ErrBudgetExhausted })
		if !errors.Is(err, core.ErrBudgetExhausted) || !s.last.IsZero() {
			t.Fatal("budget refusal took a departure", err, s.last)
		}
		s.last = time.Now()
		last := s.last
		if _, err := s.pace(ctx); !errors.Is(err, core.ErrIndexerHostBusy) || !s.last.Equal(last) {
			t.Errorf("Keep reserved a future departure: %v, %v", err, s.last)
		}
		// Play can still take the next departure while Keep waits.
		waiting, stop := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() {
			_, err := s.acquireHost(waiting, "https://fakepublic.invalid/", nil)
			done <- err
		}()
		synctest.Wait()
		if _, err := s.pace(core.WithExplicitPlay(ctx)); err != nil || time.Since(last) != s.delay {
			t.Fatal("Play queued behind Keep", err)
		}
		stop()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatal("Keep cancelled while waiting", err)
		}
		time.Sleep(s.delay)
		if _, err := s.pace(ctx); err != nil {
			t.Fatal(err)
		}
		sent := time.Now()
		if _, err := s.pace(core.WithExplicitPlay(ctx)); err != nil || time.Since(sent) != s.delay {
			t.Fatal("departure spacing", err, time.Since(sent))
		}
	})
}

func TestKeepYieldsToActiveSearch(t *testing.T) {
	def := loadDef(t, "public.yml")
	def.RequestDelay = 30
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(publicPage)) }))
	defer site.Close()
	r := testRunner(t, def, site.URL, runnerSetup{})
	q := core.SearchRequest{Type: core.TypeMovie, Title: "The Signal", Year: 1999}
	checked := false
	_, _ = r.Search(core.WithExplicitPlay(t.Context()), q, nil, nil, func(context.Context, string) error {
		checked = true
		ctx, coverage := core.WithSearchCoverage(core.WithKeptBackground(t.Context()))
		_, err := r.Search(ctx, q, nil, nil, func(context.Context, string) error {
			t.Error("Keep reserved a hit while Play was active")
			return nil
		})
		if !errors.Is(err, core.ErrIndexerHostBusy) || !coverage.Incomplete() || !r.http.last.IsZero() {
			t.Errorf("Keep during Play: err=%v incomplete=%v last=%v", err, coverage.Incomplete(), r.http.last)
		}
		return core.ErrIndexerHostBusy
	})
	if !checked {
		t.Fatal("Play did not reach the site")
	}
}

type keepTransport func(*http.Request) (*http.Response, error)

func (f keepTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestKeepDelayedSeasonFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		def := loadDef(t, "public.yml")
		def.RequestDelay = 5
		def.Search.KeywordsFilters = nil
		r := testRunner(t, def, "https://fakepublic.invalid/", runnerSetup{})
		var primary time.Time
		r.http.client.Transport = keepTransport(func(req *http.Request) (*http.Response, error) {
			w := httptest.NewRecorder()
			switch req.URL.Query().Get("search") {
			case "Signal S01E02":
				primary = time.Now()
				w.WriteString(`<table id="torrents"><tbody></tbody></table>`)
			case "Signal S01":
				if primary.IsZero() || time.Since(primary) < r.http.delay {
					t.Error("fallback missed the primary or its site delay")
				}
				w.WriteString(`<table id="torrents"><tbody><tr><td><a href="?cat=2">TV</a></td><td><a class="title" href="/d/1">Signal.S01.COMPLETE.1080p</a><a href="magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567">dl</a></td><td class="size">8 GB</td><td class="seeders">9</td><td class="leechers">1</td></tr></tbody></table>`)
			default:
				t.Errorf("unexpected query %s", req.URL)
			}
			return w.Result(), nil
		})
		ctx, coverage := core.WithSearchCoverage(core.WithKeptBackground(t.Context()))
		var b budget
		rows, err := r.Search(ctx, core.SearchRequest{Type: core.TypeEpisode, Title: "Signal", Season: 1, Episode: 2}, nil, nil, b.reserve)
		if b.hits != 2 {
			t.Fatalf("charged %d hits for two requests", b.hits)
		}
		if err != nil || coverage.Incomplete() || len(rows) != 1 || !strings.Contains(rows[0].Name, "S01.COMPLETE") {
			t.Fatalf("fallback got %v, %v", rows, err)
		}
	})
}

func TestKeepUnsentFallbackBudget(t *testing.T) {
	for _, tc := range []struct {
		name string
		want error
	}{{"cancel", context.Canceled}, {"active Play", core.ErrIndexerHostBusy}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				def := loadDef(t, "public.yml")
				def.RequestDelay = 5
				def.Search.KeywordsFilters = nil
				r := testRunner(t, def, "https://fakepublic.invalid/", runnerSetup{})
				sent := 0
				r.http.client.Transport = keepTransport(func(*http.Request) (*http.Response, error) {
					sent++
					w := httptest.NewRecorder()
					w.WriteString(`<table id="torrents"><tbody></tbody></table>`)
					return w.Result(), nil
				})
				q := core.SearchRequest{Type: core.TypeEpisode, Title: "Signal", Season: 1, Episode: 2}
				ctx, cancel := context.WithCancel(core.WithKeptBackground(t.Context()))
				defer cancel()
				var b budget
				done := make(chan error, 1)
				go func() {
					_, err := r.Search(ctx, q, nil, nil, b.reserve)
					done <- err
				}()
				synctest.Wait() // Empty primary sent, fallback waiting for the site delay.
				if tc.want == context.Canceled {
					cancel()
				} else {
					_, _ = r.Search(core.WithExplicitPlay(t.Context()), q, nil, nil, func(context.Context, string) error {
						time.Sleep(r.http.delay)
						synctest.Wait()
						return core.ErrIndexerHostBusy
					})
				}
				if err := <-done; !errors.Is(err, tc.want) || sent != 1 || b.hits != 1 {
					t.Fatalf("sent %d, charged %d, err %v", sent, b.hits, err)
				}
			})
		})
	}
}
func TestRefusedKeepChargeDoesNotDelayPlay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		keep := core.WithKeptBackground(t.Context())
		s := &httpSession{delay: time.Minute} // maxRequestDelay
		charging, refuse := make(chan struct{}), make(chan struct{})
		keepDone := make(chan error, 1)
		go func() {
			_, err := s.acquireHost(keep, "https://fakepublic.invalid/", func() error {
				close(charging)
				<-refuse // budget I/O in progress
				return core.ErrBudgetExhausted
			})
			keepDone <- err
		}()
		<-charging
		start := time.Now()
		playDone := make(chan time.Duration, 1)
		go func() {
			_, _ = s.pace(core.WithExplicitPlay(t.Context()))
			playDone <- time.Since(start)
		}()
		synctest.Wait() // Play is now inside pace
		close(refuse)
		if err := <-keepDone; err == nil {
			t.Fatal("charge was meant to be refused")
		}
		waited := <-playDone
		if waited != 0 {
			t.Fatalf("Play was delayed %v by a Keep departure that was refused", waited)
		}
	})
}
