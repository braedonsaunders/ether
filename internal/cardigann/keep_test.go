package cardigann

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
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
		if err := s.pace(cancelled); !errors.Is(err, context.Canceled) || !s.last.IsZero() {
			t.Errorf("cancelled Keep took a departure: %v, %v", err, s.last)
		}
		s.last = time.Now()
		last := s.last
		if err := s.pace(ctx); !errors.Is(err, core.ErrIndexerHostBusy) || !s.last.Equal(last) {
			t.Errorf("Keep reserved a future departure: %v, %v", err, s.last)
		}
		time.Sleep(s.delay)
		if err := s.pace(ctx); err != nil {
			t.Fatal(err)
		}
		sent := time.Now()
		if err := s.pace(core.WithExplicitPlay(ctx)); err != nil || time.Since(sent) != s.delay {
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
