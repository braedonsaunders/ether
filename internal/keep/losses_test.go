package keep

import (
	"database/sql"
	"strings"
	"testing"
)

// Whether a title has lost its file, by what is stored of its torrent's copies.
func TestLossOf(t *testing.T) {
	at := func(n int64) sql.NullInt64 { return sql.NullInt64{Int64: n, Valid: true} }
	copyOn := func(account string, status RouteStatus, set ...func(*lossRoute)) lossRoute {
		r := lossRoute{account: account, used: true, selection: Selection{Paths: []string{"e1"}}}
		r.status = status
		for _, f := range set {
			f(&r)
		}
		return r
	}
	gone := func(n int64) func(*lossRoute) { return func(r *lossRoute) { r.gone = at(n) } }
	failed := func(n int64) func(*lossRoute) { return func(r *lossRoute) { r.firstFailed, r.failedAt = at(n), at(n) } }
	posted := func(r *lossRoute) { r.provider = UsenetProvider }
	other := func(r *lossRoute) { r.selection = Selection{Paths: []string{"e2"}} }
	unused := func(r *lossRoute) { r.used = false }
	for _, tc := range []struct {
		name   string
		routes []lossRoute
		want   string
	}{
		{"nothing recorded", nil, ""},
		{"there", []lossRoute{copyOn("a", RoutePresent)}, "has"},
		{"gone", []lossRoute{copyOn("a", RouteGone, gone(5))}, "gone a"},
		{"its NZB gone", []lossRoute{copyOn("u", RouteGone, gone(5), posted)}, "articles u"},
		{"failed", []lossRoute{copyOn("a", RouteFailed, failed(5))}, "failed a"},
		{"failed, and removed since", []lossRoute{copyOn("a", RouteGone, failed(5), gone(9))}, "failed a"},
		{"gone, another copy there", []lossRoute{copyOn("a", RouteGone, gone(5)), copyOn("b", RoutePresent)}, "has"},
		{"gone, another copy on its way", []lossRoute{copyOn("a", RouteGone, gone(5)), copyOn("b", RoutePending)}, ""},
		{"gone, another copy without the file", []lossRoute{copyOn("a", RouteGone, gone(5)), copyOn("b", RoutePresent, other)}, "gone a"},
		{"gone, another copy on an account not in use", []lossRoute{copyOn("a", RouteGone, gone(5)), copyOn("b", RoutePresent, unused)}, "gone a"},
		{"gone on an account not in use", []lossRoute{copyOn("a", RouteGone, gone(5), unused)}, ""},
		{"there on an account not in use", []lossRoute{copyOn("a", RoutePresent, unused)}, ""},
		{"never had the file", []lossRoute{copyOn("a", RouteGone, gone(5), other)}, ""},
		{"failed, then the other gone", []lossRoute{copyOn("a", RouteFailed, failed(5)), copyOn("b", RouteGone, gone(7))}, "gone b"},
		{"gone, then the other failed", []lossRoute{copyOn("a", RouteGone, gone(5)), copyOn("b", RouteFailed, failed(7))}, "failed b"},
	} {
		has, cause, account := lossOf("e1", tc.routes)
		got := strings.TrimSpace(cause + " " + account)
		if has {
			got = "has"
		}
		if got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}
