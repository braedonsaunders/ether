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

// An AllDebrid list above 1000 rows that lacks a kept item: the item is lost
// after two readings in which AllDebrid says that it has no such magnet, and
// stays when it says anything else.
func TestObserveAllDebridLongList(t *testing.T) {
	const hash = "0123456789012345678901234567890123456789"
	const gone = `{"status":"error","error":{"code":"MAGNET_INVALID_ID","message":"This magnet ID does not exist or is invalid"}}`
	const other = `{"status":"error","error":{"code":"MAGNET_UNKNOWN","message":"Something else"}}`
	var rows []string
	for i := 1; i <= 1001; i++ {
		rows = append(rows, fmt.Sprintf(`{"id":%d,"hash":"%040x","statusCode":4}`, i, i))
	}
	list := `{"status":"success","data":{"magnets":[` + strings.Join(rows, ",") + `]}}`
	for _, tc := range []struct {
		name    string
		answers []string // by id, of each reading in turn
		misses  int
	}{
		{"not there, twice", []string{gone, gone}, 2},
		{"not there, once", []string{gone, other}, 1},
		{"no certain answer", []string{other, other}, 0},
		{"still there", []string{gone, `{"status":"success","data":{"magnets":{"id":5000,"hash":"` + hash + `","statusCode":4}}}`}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			ctx := t.Context()
			p := config.DebridProvider{ID: "p", Kind: config.DebridAllDebrid, Enabled: true, APIKey: "test-key-123"}
			fp := (debrid.Account{User: "owner"}).KeepFingerprint(p, nil)
			asked := 0
			tr := observationTransport(func(r *http.Request) (*http.Response, error) {
				body := `{"status":"success","data":{"user":{"username":"owner","isPremium":true}}}`
				if r.URL.Path == "/v4.1/magnet/status" {
					body = list
					if id := r.URL.Query().Get("id"); id != "" {
						if id != "5000" || asked >= len(tc.answers) {
							return nil, fmt.Errorf("unexpected question %d for id %s", asked+1, id)
						}
						body = tc.answers[asked]
						asked++
					}
				}
				return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			svc := debrid.NewService(config.Debrid{Providers: []config.DebridProvider{p}}, debrid.Options{Now: h.clock.now,
				ProviderOptions: debrid.ProviderOptions{BaseURL: "https://provider.invalid", HTTPClient: &http.Client{Transport: tr}}})
			t.Cleanup(func() { svc.Close() })
			h.rec = &Reconcile{Observe: svc.ObserveKeepAccount}
			h.step = func(context.Context, keep.Job) Result {
				return Result{Verdict: Matched, Publish: func(ctx context.Context, s *keep.Store, j keep.Job) error {
					route := keep.Route{ProviderID: "p", AccountFP: fp, ItemID: "5000", Origin: keep.OriginMatched, Status: keep.RoutePresent, Selection: keep.Selection{All: true}}
					return s.Publish(ctx, j, keep.Hold{Protocol: "torrent", ContentKey: hash}, route, keep.Binding{BoundBy: keep.BoundByMatch, FilePath: "movie", FileSize: 1024})
				}}
			}
			j := h.job(1, keep.Job{})
			h.start()
			sleep := h.settle()
			for range tc.answers {
				h.elapse(sleep)
				sleep = h.settle()
			}
			h.quiet(sleep)
			b := must(h.view.Bindings(ctx, j.KeepID))[0]
			r := must(h.view.AllRoutes(ctx, b.HoldID))[0]
			if asked != len(tc.answers) || r.Misses != tc.misses || (r.Status == keep.RouteGone) != (tc.misses == 2) {
				t.Fatalf("%d questions, %d misses, status %s", asked, r.Misses, r.Status)
			}
		})
	}
}
