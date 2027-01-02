package tmdb

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type retryAfterTransport struct {
	status, seconds, busy int
	hits                  atomic.Int32
}

func (rt *retryAfterTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	res := &http.Response{StatusCode: 200, Header: http.Header{}, Request: r, Body: io.NopCloser(strings.NewReader(`{"id":603,"title":"Example"}`))}
	if int(rt.hits.Add(1)) <= rt.busy {
		res.StatusCode = rt.status
		res.Header.Set("Retry-After", fmt.Sprint(rt.seconds))
	}
	return res, nil
}

func TestRetryAfterAcrossTitles(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		status, seconds, titles int
		wait                    time.Duration
	}{
		{"one second", 429, 1, 1, time.Second},
		{"ten titles", 429, 1, 10, time.Second},
		{"one minute", 429, 60, 1, time.Minute},
		{"gateway hour", 503, 3600, 1, time.Minute},
		{"gateway two hours", 503, 7200, 1, time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				rt := &retryAfterTransport{status: tc.status, seconds: tc.seconds, busy: tc.titles}
				c := New("key", nil, WithTestTransport(rt))
				defer c.Close()
				start := time.Now()
				for i := range tc.titles {
					go func() {
						m, err := c.MovieDetails(t.Context(), int64(600+i))
						if err != nil || m.Title != "Example" || time.Since(start) != tc.wait {
							t.Errorf("title %d after %v: %v", i, time.Since(start), err)
						}
					}()
				}
				synctest.Wait()
				if got := int(rt.hits.Load()); got != tc.titles || c.brk.open(time.Now()) {
					t.Errorf("before retries: %d requests, breaker open %v", got, c.brk.open(time.Now()))
				}
				time.Sleep(500 * time.Millisecond)
				if m, err := c.MovieDetails(t.Context(), 700); err != nil || m.Title != "Example" || time.Since(start) != 500*time.Millisecond {
					t.Errorf("other title after %v: %v", time.Since(start), err)
				}
				time.Sleep(tc.wait - 500*time.Millisecond)
				synctest.Wait()
				if got := int(rt.hits.Load()); got != 2*tc.titles+1 || c.brk.open(time.Now()) {
					t.Errorf("after retries: %d requests, breaker open %v", got, c.brk.open(time.Now()))
				}
			})
		})
	}
	for _, seconds := range []int{61, 3600, 7200} {
		t.Run(fmt.Sprintf("key wait %d", seconds), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				rt := &retryAfterTransport{status: 429, seconds: seconds, busy: 1}
				c := New("key", nil, WithTestTransport(rt))
				defer c.Close()
				start := time.Now()
				if _, err := c.MovieDetails(t.Context(), 600); err == nil || time.Since(start) != 0 || c.brk.failures != 0 {
					t.Errorf("first request: %v, breaker failures %d", err, c.brk.failures)
				}
				time.Sleep(min(time.Hour, time.Duration(seconds)*time.Second) - time.Second)
				if _, err := c.MovieDetails(t.Context(), 601); err == nil || rt.hits.Load() != 1 {
					t.Fatal("requested inside wait")
				}
				time.Sleep(time.Second)
				if _, err := c.MovieDetails(t.Context(), 602); err != nil || rt.hits.Load() != 2 {
					t.Fatalf("after wait: %v, requests %d", err, rt.hits.Load())
				}
			})
		})
	}
}
