package catalog

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

type yearPauseTransport struct {
	status, code int
	calls        atomic.Int32
}

func (rt *yearPauseTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	res := &http.Response{Request: r, Header: http.Header{}, StatusCode: http.StatusNotFound}
	body := "{}"
	if n := rt.calls.Add(1); n == 1 || (rt.status == 401 && n == 2) {
		res.StatusCode = rt.status
		if rt.status == 429 {
			res.Header.Set("Retry-After", "3600")
		}
		body = fmt.Sprintf(`{"status_code":%d,"status_message":"try later"}`, rt.code)
	}
	res.Body = io.NopCloser(strings.NewReader(body))
	return res, nil
}

func TestMovieYearsStayQueuedDuringKeyPause(t *testing.T) {
	for _, tc := range []struct {
		status, code int
		delay        time.Duration
	}{
		{429, 25, time.Hour}, {401, 7, 5 * time.Minute}, {401, 10, 5 * time.Minute},
	} {
		t.Run(fmt.Sprintf("%d code %d", tc.status, tc.code), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				c := newChunkTestCatalog(t)
				rt := &yearPauseTransport{status: tc.status, code: tc.code}
				client := tmdb.New("key", nil, tmdb.WithTestTransport(rt))
				defer client.Close()
				c.SetTMDB(client)
				for id := 1; id <= 11; id++ {
					if _, err := c.db.ExecContext(ctx, `INSERT INTO catalog_titles(key,type,tmdb_id,title,year,released_ts,detail,browsable,popularity) VALUES(?,'movie',?,'Example',2001,?,1,1,10)`, int64(core.MovieKey(int64(id))), id, time.Date(2001, 1, 15, 0, 0, 0, 0, time.UTC).Unix()); err != nil {
						t.Fatal(err)
					}
				}
				fetch := func(id int64) {
					t.Helper()
					if !c.startYearFetch(ctx, core.MovieKey(id)) {
						t.Fatal("year worker did not start")
					}
					if idle := c.background.Idle(); idle != nil {
						<-idle
					}
				}
				checked := func(first int) int {
					t.Helper()
					var n int
					if err := c.db.QueryRowContext(ctx, `SELECT count(*) FROM catalog_titles WHERE tmdb_id>=? AND year_checked_at<>0`, first).Scan(&n); err != nil {
						t.Fatal(err)
					}
					return n
				}
				var initial int32 = 1
				if tc.status == 401 {
					// A single authentication failure still allows the next request.
					if _, err := client.MovieDetails(ctx, 100); err == nil || errors.Is(err, tmdb.ErrUnavailable) {
						t.Fatalf("first refusal: %v", err)
					}
					time.Sleep(time.Second)
					initial++
				}
				fetch(1)
				if c.yearPaused() != (tc.status == 429) || checked(1) != map[int]int{429: 0, 401: 1}[tc.status] {
					t.Errorf("first response: paused %v, checked %d", c.yearPaused(), checked(1))
				}
				for id := int64(2); id <= 11; id++ {
					fetch(id)
				}
				if !c.yearPaused() || checked(2) != 0 || rt.calls.Load() != initial {
					t.Errorf("during pause: paused %v, checked %d, calls %d", c.yearPaused(), checked(2), rt.calls.Load())
				}
				_, err := client.MovieDetails(ctx, 12)
				var he *tmdb.HTTPError
				if !errors.Is(err, tmdb.ErrUnavailable) || !errors.As(err, &he) || he.StatusCode != tc.status || he.TMDBCode != tc.code || err.Error() != fmt.Sprintf("tmdb: HTTP %d: try later", tc.status) {
					t.Errorf("pause error %v", err)
				}
				time.Sleep(tc.delay)
				if c.yearPaused() {
					t.Fatal("year worker still paused")
				}
				// A definite 404 for each remaining movie records a completed check.
				for id := int64(2); id <= 11; id++ {
					fetch(id)
				}
				if checked(2) != 10 || rt.calls.Load() != initial+10 {
					t.Fatalf("after pause: checked %d, calls %d", checked(2), rt.calls.Load())
				}
			})
		})
	}
}
