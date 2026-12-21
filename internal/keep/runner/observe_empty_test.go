package runner

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
)

// Real-Debrid can answer an empty account with 204 and a count of zero.
// That states the list as [] does: over two readings one kept copy is lost,
// and three at once freeze the account's losses. A 204 with no count, or
// another one, says nothing about a copy.
func TestObserveEmptyAccount(t *testing.T) {
	for _, tc := range []struct {
		name, body, count string
		status, titles    int
		gone, frozen      bool
	}{
		{"an empty array", "[]", "0", 200, 1, true, false},
		{"204 with count 0", "", "0", 204, 1, true, false},
		{"204 with repeated count 0", "", "0, 0", 204, 1, true, false},
		{"204 with another count", "", "5", 204, 1, false, false},
		{"204 with a count that is no number", "", "none", 204, 1, false, false},
		{"204 without a count", "", "", 204, 1, false, false},
		{"three titles, an empty array", "[]", "0", 200, 3, false, true},
		{"three titles, 204 with count 0", "", "0", 204, 3, false, true},
		{"three titles, 204 without a count", "", "", 204, 3, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			ctx := t.Context()
			p := config.DebridProvider{ID: "p", Kind: config.DebridRealDebrid, Enabled: true, APIKey: "test-key-123"}
			fp := (debrid.Account{User: "owner"}).KeepFingerprint(p, nil)
			tr := observationTransport(func(r *http.Request) (*http.Response, error) {
				status, body, header := 200, `{"username":"owner","type":"premium"}`, http.Header{}
				if r.URL.Path == "/torrents" {
					status, body = tc.status, tc.body
					if tc.count != "" {
						header.Set("X-Total-Count", tc.count)
					}
				}
				return &http.Response{Request: r, StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			svc := debrid.NewService(config.Debrid{Providers: []config.DebridProvider{p}}, debrid.Options{Now: h.clock.now,
				ProviderOptions: debrid.ProviderOptions{BaseURL: "https://provider.invalid", HTTPClient: &http.Client{Transport: tr}}})
			t.Cleanup(func() { svc.Close() })
			h.rec = &Reconcile{Observe: svc.ObserveKeepAccount}
			h.step = func(_ context.Context, j keep.Job) Result {
				return Result{Verdict: Matched, Publish: func(ctx context.Context, s *keep.Store, cur keep.Job) error {
					route := keep.Route{ProviderID: "p", AccountFP: fp, ItemID: fmt.Sprint(j.ID), Origin: keep.OriginMatched, Status: keep.RoutePresent, Selection: keep.Selection{All: true}}
					return s.Publish(ctx, cur, keep.Hold{Protocol: "torrent", ContentKey: fmt.Sprintf("%040d", j.ID)}, route, keep.Binding{BoundBy: keep.BoundByMatch, FilePath: "movie", FileSize: 1024})
				}}
			}
			var jobs []keep.Job
			for n := range tc.titles {
				jobs = append(jobs, h.job(int64(n+1), keep.Job{}))
			}
			h.start()
			sleep := h.settle()
			for range 2 {
				h.elapse(sleep)
				sleep = h.settle()
			}
			h.quiet(sleep)
			for _, j := range jobs {
				b := must(h.view.Bindings(ctx, j.KeepID))[0]
				if r := must(h.view.AllRoutes(ctx, b.HoldID))[0]; (r.Status == keep.RouteGone) != tc.gone {
					t.Errorf("title %d: %s after %d misses", j.KeepID, r.Status, r.Misses)
				}
			}
			var frozen int
			check(t, h.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_account_freezes`).Scan(&frozen))
			if (frozen != 0) != tc.frozen {
				t.Errorf("%d frozen accounts, want %t", frozen, tc.frozen)
			}
		})
	}
}
