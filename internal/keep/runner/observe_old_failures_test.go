package runner

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/vault"
)

// TestObserveOldFailures: a large account that has long held 41 failed items
// of kept titles, read for the first times by a server that knows the rule.
// Five of the titles have a second, finished copy. The first reading changes
// no title, the second shows the 36 others as failed and tells each once. No
// reading starts a job, runs one again, adds anything or asks more than a
// reading of a healthy account, and each one is saved.
func TestObserveOldFailures(t *testing.T) {
	const total, bad, twice = 1238, 41, 5
	for i := range 6 {
		p := failingAccounts[i%3] // Real-Debrid, AllDebrid, TorBox
		// Of a hundred titles they are too many at once: the second reading
		// freezes the account, and none is shown as failed.
		kept, lost, frozen := 200, bad-twice, 0
		if i >= 3 {
			kept, lost, frozen = 100, 0, 1
		}
		t.Run(fmt.Sprintf("%s, %d titles", p.kind, kept), func(t *testing.T) {
			h := newHarness(t)
			ctx := t.Context()
			must(vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: h.db}))
			must(h.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS resolver_pins(rating_key BIGINT PRIMARY KEY, release_id TEXT NOT NULL, release_json TEXT NOT NULL, pinned_at BIGINT NOT NULL, last_status TEXT NOT NULL DEFAULT '', fallback INTEGER NOT NULL DEFAULT 0)`))
			must(h.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS catalog_titles(key BIGINT PRIMARY KEY, type TEXT NOT NULL DEFAULT 'movie', title TEXT NOT NULL DEFAULT '', year INTEGER NOT NULL DEFAULT 0, show_title TEXT NOT NULL DEFAULT '', season INTEGER NOT NULL DEFAULT 0, episode INTEGER NOT NULL DEFAULT 0)`))
			for i := 1; i <= kept; i++ {
				must(h.db.ExecContext(ctx, `INSERT INTO vault_releases(key,kind,name,title_key,tmdb,year,season,episode,size,segments,pack,off,len,crc,holders,source,added,last_used,private,profile_fp,info) VALUES(?,'torrent','n','t',0,0,0,0,0,0,'',0,0,7,'','',0,0,0,'','{}')`, fmt.Sprintf("bt:%040x", i)))
			}
			// The last items are the second copies of titles lost+1 to bad.
			hashOf := func(i int) string {
				if i > total-twice {
					i += bad - total
				}
				return fmt.Sprintf("%040x", i)
			}
			var sent []string
			healthy := true
			tr := observationTransport(func(r *http.Request) (*http.Response, error) {
				sent = append(sent, r.Method+" "+r.URL.Path)
				status, body, header := 200, "", http.Header{}
				if r.URL.Path == p.path {
					q := r.URL.Query()
					from, limit := 0, total
					if s := q.Get("limit"); s != "" {
						limit, _ = strconv.Atoi(s)
						from, _ = strconv.Atoi(q.Get("offset"))
						if page, _ := strconv.Atoi(q.Get("page")); page > 1 {
							from = (page - 1) * limit
						}
					}
					var rows []string
					for i := from + 1; i <= min(from+limit, total); i++ {
						state := "good"
						if i <= bad && !healthy {
							state = "failed"
						}
						rows = append(rows, fmt.Sprintf(p.row, fmt.Sprint(i), hashOf(i), p.states[state]))
					}
					header.Set("X-Total-Count", fmt.Sprint(total))
					body = fmt.Sprintf(p.list, strings.Join(rows, ","))
				} else {
					status, body = p.serve(r, "good")
				}
				return &http.Response{Request: r, StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			cfg := config.DebridProvider{ID: "p", Kind: p.kind, Enabled: true, APIKey: "key"}
			svc := debrid.NewService(config.Debrid{Providers: []config.DebridProvider{cfg}}, debrid.Options{Now: h.clock.now, ProviderOptions: debrid.ProviderOptions{BaseURL: "https://provider.invalid", HTTPClient: &http.Client{Transport: tr}}})
			t.Cleanup(func() { svc.Close() })
			o := svc.ObserveKeepAccount(ctx, "p", h.clock.database)
			if o.Err != nil || o.AccountFP == "" {
				t.Fatal(o.Err)
			}
			h.rec = &Reconcile{Observe: svc.ObserveKeepAccount}
			h.step = func(_ context.Context, j keep.Job) Result {
				return Result{Verdict: Matched, Publish: func(ctx context.Context, s *keep.Store, j keep.Job) error {
					hash := fmt.Sprintf("%040x", j.KeepID)
					route := keep.Route{ProviderID: "p", AccountFP: o.AccountFP, ItemID: fmt.Sprint(j.KeepID), Origin: keep.OriginMatched, Status: keep.RoutePresent, Selection: keep.Selection{All: true}}
					return s.Publish(ctx, j, keep.Hold{Protocol: "torrent", ContentKey: hash, VaultKey: "bt:" + hash}, route, keep.Binding{BoundBy: keep.BoundByMatch, FilePath: "Signal.mkv", FileSize: 1024})
				}}
			}
			for i := range kept {
				h.job(int64(i+1), keep.Job{})
			}
			h.start()
			next := h.settle()
			must(h.db.ExecContext(ctx, `UPDATE keep_bindings SET payload_crc=7`))
			for i := total - twice + 1; i <= total; i++ {
				must(h.db.ExecContext(ctx, `INSERT INTO keep_routes(hold_id,provider_id,account_fp,selection,item_id,origin,status,seen_at,updated_at,next_due)
 SELECT r.hold_id,r.provider_id,r.account_fp,r.selection,?,r.origin,r.status,r.seen_at,r.updated_at,r.next_due FROM keep_routes r JOIN keep_holds h ON h.id=r.hold_id WHERE h.content_key=?`, fmt.Sprint(i), hashOf(i)))
			}
			count := func(query string) (n int) {
				check(t, h.db.QueryRowContext(ctx, query).Scan(&n))
				return n
			}
			runs := func() (n int) {
				h.mu.Lock()
				defer h.mu.Unlock()
				for _, v := range h.visits {
					n += v
				}
				return n
			}
			jobs, ran := count(`SELECT COUNT(*) FROM keep_jobs`), runs()
			if ran != kept {
				t.Fatalf("%d jobs ran", ran)
			}
			// The history asks which accounts are in use.
			h.s.IndexList(func() keep.ListAccounts { return keep.ListAccounts{Configured: map[string]string{"p": o.CredentialFP}} })
			// saved: the reading's own row and every finished copy moved on.
			saved := func() [2]int {
				return [2]int{count(`SELECT COALESCE(MAX(complete_at),0) FROM keep_account_reads`), count(`SELECT MIN(seen_at) FROM keep_routes WHERE CAST(item_id AS INTEGER)>41`)}
			}
			read := func() []string {
				t.Helper()
				sent = nil
				before := saved()
				for range 20 { // the kept list has turns of its own
					h.elapse(next)
					if next = h.settle(); len(sent) > 0 {
						if now := saved(); now[0] <= before[0] || now[1] <= before[1] {
							t.Fatalf("the reading was not saved: %v, before it %v", now, before)
						}
						return sent
					}
				}
				t.Fatal("no reading")
				return nil
			}
			usual := read() // every copy finished
			healthy = false
			for reading, want := range []int{0, lost, lost, lost} {
				if got := read(); !slices.Equal(got, usual) {
					t.Errorf("reading %d sent %v, a healthy one %v", reading+1, got, usual)
				}
				states := map[string]int{}
				for _, k := range must(h.view.Page(ctx, 0, kept, keep.Evidence{Configured: map[string]string{"p": o.CredentialFP}})).Keeps {
					states[k.Rows[0].State.String()]++
				}
				if states["needs-you/failed-on-account"] != want || states["ready"] != kept-want {
					t.Errorf("reading %d: %v, want %d failed", reading+1, states, want)
				}
				if n, r := count(`SELECT COUNT(*) FROM keep_jobs`), runs(); n != jobs || r != ran {
					t.Errorf("reading %d: %d jobs and %d runs, had %d and %d", reading+1, n, r, jobs, ran)
				}
				if n, f := count(`SELECT COUNT(*) FROM keep_dispatches`), count(`SELECT COUNT(*) FROM keep_account_freezes`); n != 0 || f != frozen {
					t.Errorf("reading %d: %d adds, %d freezes", reading+1, n, f)
				}
				told := map[int]int{}
				rows := must(h.db.QueryContext(ctx, `SELECT title_key,times FROM keep_history WHERE event='lost'`))
				for rows.Next() {
					var title, times int
					check(t, rows.Scan(&title, &times))
					told[title] += times
				}
				check(t, rows.Err())
				check(t, rows.Close())
				for i := 1; i <= kept; i++ {
					once := 0
					if i <= want {
						once = 1
					}
					if n := told[int(core.MovieKey(int64(i)))]; n != once {
						t.Errorf("reading %d: title %d told lost %d times, want %d", reading+1, i, n, once)
					}
				}
				if n := count(`SELECT COUNT(*) FROM keep_history WHERE event='found-again'`); n != 0 {
					t.Errorf("reading %d: %d titles told found again", reading+1, n)
				}
			}
			h.quiet(next)
		})
	}
}
