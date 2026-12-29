package runner

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/lane"
)

type observationTransport func(*http.Request) (*http.Response, error)

func (f observationTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A clean walk can nominate a missing torrent. Only the exact answer
// from each such walk can prove it gone, never an absent queue entry.
func TestObserveExact(t *testing.T) {
	const hash = "0123456789012345678901234567890123456789"
	const gone = `{"success":true,"error":"ITEM_NOT_FOUND","data":{}}`
	const finished = `{"id":1,"hash":"` + hash + `","download_state":"cached","download_present":true,"download_finished":true}`
	other := `{"id":2,"hash":"` + strings.Repeat("c", 40) + `","download_state":"cached","download_present":true,"download_finished":true}`
	for _, tc := range []struct {
		name           string
		rounds         []string
		checks, misses int
	}{
		{"two exact answers", []string{"gone", "gone"}, 2, 2},
		{"bad id", []string{"gone", "422"}, 2, 1},
		{"unrelated 404", []string{"404", "gone"}, 2, 1},
		{"plan refused", []string{"gone", "refused"}, 2, 1},
		{"healthy", []string{"listed", "listed"}, 0, 0},
		{"partial HTTP page", []string{"206", "206"}, 0, 0},
		{"partial HTTP queue", []string{"queue 204", "gone"}, 1, 1},
		{"partial list", []string{"gone", "partial"}, 1, 1},
		{"partial queue", []string{"gone", "queue error"}, 1, 1},
		{"known id returns", []string{"gone", "present", "gone"}, 3, 1},
		{"partial positive", []string{"gone", "partial positive", "gone"}, 2, 1},
		{"queue promotion", []string{"gone", "queued", "promoted", "gone"}, 2, 1},
		{"different queue namespace", []string{"other queue", "gone"}, 2, 2},
		{"new unverified copy", []string{"gone", "new id", "gone"}, 3, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			ctx := t.Context()
			p := config.DebridProvider{ID: "p", Kind: config.DebridTorBox, Enabled: true, APIKey: "test-key-123"}
			fp := (debrid.Account{User: "owner"}).KeepFingerprint(p, nil)
			round, checks := 0, 0
			var state string
			tr := observationTransport(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodGet || lane.Of(r.Context()).Lane != lane.BackgroundKept {
					t.Errorf("unexpected %s %s or lane", r.Method, r.URL.Path)
				}
				status, body := 200, `{"success":true,"data":[]}`
				switch r.URL.Path {
				case "/user/me":
					if round >= len(tc.rounds) {
						return nil, fmt.Errorf("unexpected extra reading")
					}
					state = tc.rounds[round]
					round++
					body = `{"success":true,"data":{"email":"owner","plan":1}}`
				case "/queued/getqueued":
					switch state {
					case "queued", "other queue":
						h := hash
						if state == "other queue" {
							h = strings.Repeat("b", 40)
						}
						body = `{"success":true,"data":[{"id":1,"type":"torrent","hash":"` + h + `"}]}`
					case "queue 204":
						status, body = 204, ""
					case "queue error", "partial positive":
						body = `{"success":true,"data":{}}`
					}
				case "/torrents/mylist":
					if id := r.URL.Query().Get("id"); id == "9" {
						// The new copy's files are not answered.
						status, body = 503, `{"success":false,"error":"DATABASE_ERROR","data":null}`
					} else if id != "" {
						if id != "1" || r.URL.Query().Get("bypass_cache") != "true" {
							t.Errorf("wrong lookup %q", id)
						}
						checks++
						status, body = 404, gone
						switch state {
						case "refused":
							status, body = 403, `{"success":false,"error":"PLAN_RESTRICTED_FEATURE","data":null}`
						case "422":
							status, body = 422, `{"success":false,"error":"VALIDATION_ERROR","data":[]}`
						case "404":
							body = `{"success":false,"error":"DOWNLOAD_NOT_FOUND","data":null}`
						case "present":
							status, body = 200, `{"success":true,"data":`+finished+`}`
						}
					} else {
						body = `{"success":true,"data":[` + other + `]}` // the account is not empty
						switch state {
						case "206":
							status = 206
						case "partial":
							body = `{"success":true,"data":null}`
						case "listed", "partial positive":
							body = `{"success":true,"data":[` + finished + `]}`
						case "promoted":
							body = `{"success":true,"data":[{"id":9,"hash":"` + hash + `","download_state":"downloading"}]}`
						case "new id":
							body = `{"success":true,"data":[` + strings.Replace(finished, `"id":1`, `"id":9`, 1) + `]}`
						}
					}
				default:
					return nil, fmt.Errorf("unexpected path %s", r.URL.Path)
				}
				return &http.Response{Request: r, StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			opts := debrid.ProviderOptions{BaseURL: "https://provider.invalid", HTTPClient: &http.Client{Transport: tr}}
			svc := debrid.NewService(config.Debrid{Providers: []config.DebridProvider{p}}, debrid.Options{Now: h.clock.now, ProviderOptions: opts})
			t.Cleanup(func() { svc.Close() })
			h.rec = &Reconcile{Observe: svc.ObserveKeepAccount,
				RemovalStarted: func(context.Context, string, string, string) (bool, error) { return false, nil }}
			h.step = func(context.Context, keep.Job) Result {
				return Result{Verdict: Matched, Publish: func(ctx context.Context, s *keep.Store, j keep.Job) error {
					route := keep.Route{ProviderID: "p", AccountFP: fp, ItemID: "1", Origin: keep.OriginMatched, Status: keep.RoutePresent, Selection: keep.Selection{All: true}}
					return s.Publish(ctx, j, keep.Hold{Protocol: "torrent", ContentKey: hash}, route, keep.Binding{BoundBy: keep.BoundByMatch, FilePath: "movie", FileSize: 1024})
				}}
			}
			j := h.job(1, keep.Job{})
			h.start()
			sleep := h.settle()
			for range tc.rounds {
				h.elapse(sleep)
				sleep = h.settle()
			}
			h.quiet(sleep)
			if state == "refused" && sleep.wait != 24*time.Hour {
				t.Fatal("wrong retry after refusal", sleep.wait)
			}
			b := must(h.view.Bindings(ctx, j.KeepID))[0]
			r := must(h.view.AllRoutes(ctx, b.HoldID))[0]
			if round != len(tc.rounds) || checks != tc.checks || r.Misses != tc.misses || (r.Status == keep.RouteGone) != (tc.misses == 2) || h.visited(j.ID) != 1 {
				t.Fatalf("rounds %d, lookups %d, misses %d, status %s", round, checks, r.Misses, r.Status)
			}
		})
	}
}
