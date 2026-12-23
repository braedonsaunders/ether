package runner

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/keep"
)

// TestObserveOutage: every provider that can say an item failed. Five of six
// kept items fail at once and the sixth leaves the list for good. The second
// reading freezes the account and nothing is lost. When the five are back the
// freeze ends, also where nothing can prove that the sixth is gone.
func TestObserveOutage(t *testing.T) {
	for _, p := range failingAccounts {
		if p.noFailure {
			continue
		}
		t.Run(p.kind, func(t *testing.T) {
			h := newHarness(t)
			ctx := t.Context()
			lists, state := 0, "failed"
			h.account(t, p.kind, observationTransport(func(r *http.Request) (*http.Response, error) {
				code, body := p.serve(r, "good")
				if r.URL.Path == p.path {
					var rows []string
					for i := 1; i <= 5; i++ {
						rows = append(rows, fmt.Sprintf(p.row, fmt.Sprint(i), fmt.Sprintf("%040x", i), p.states[state]))
					}
					body = fmt.Sprintf(p.list, strings.Join(rows, ","))
					if r.URL.Query().Get("id") == "" {
						lists++
					} else {
						code, body = 404, `{"success":false,"error":"ITEM_NOT_FOUND","data":null}`
					}
				}
				return &http.Response{Request: r, StatusCode: code, Header: http.Header{"X-Total-Count": {"5"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
			}))
			for i := 1; i <= 6; i++ {
				h.job(int64(i), keep.Job{})
			}
			h.start()
			next := h.settle()
			for reading, want := range []bool{false, true, true, false} {
				if reading == 3 {
					state = "good"
				}
				for before := lists; lists == before; next = h.settle() {
					h.elapse(next)
				}
				var frozen bool
				var present int
				check(t, h.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM keep_account_freezes),(SELECT COUNT(*) FROM keep_routes WHERE status='present')`).Scan(&frozen, &present))
				if frozen != want || present != 6 {
					t.Errorf("reading %d: frozen=%v, want %v, %d of 6 copies are there", reading+1, frozen, want, present)
				}
			}
		})
	}
}
