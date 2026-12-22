package match

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/store"
)

// finishedItem answers kind's listing and detail reads with item 77, the
// finished item of content rankedHash(0) holding only file name. listed
// false leaves it out of the listing; a rival is item 88, finished content
// rankedHash(1) with the wanted file.
func finishedItem(kind string, r *http.Request, name string, listed, rival bool) (string, http.Header) {
	h, q, id := http.Header{}, r.URL.Query(), "77"
	hash, wanted := rankedHash(0), name
	if q.Get("id") == "88" || strings.HasSuffix(r.URL.Path, "/88") || strings.Contains(r.URL.Path, "/88/") {
		id, hash, wanted = "88", rankedHash(1), "Signal.S01E02.mkv"
	}
	rows := func(format string) string {
		var out []string
		if listed {
			out = append(out, fmt.Sprintf(format, "77", rankedHash(0)))
		}
		if rival {
			out = append(out, fmt.Sprintf(format, "88", rankedHash(1)))
		}
		return strings.Join(out, ",")
	}
	switch kind {
	case config.DebridTorBox:
		const row = `{"id":%s,"hash":"%s","download_present":true,"download_finished":true,"download_state":"completed"`
		if r.URL.Path == "/torrents/mylist" && q.Get("id") == "" {
			return `{"success":true,"data":[` + rows(row+`}`) + `]}`, h
		} else if r.URL.Path == "/torrents/mylist" {
			return fmt.Sprintf(`{"success":true,"data":`+row+`,"files":[{"id":1,"name":"%s","size":1000000000}]}}`, id, hash, wanted), h
		}
	case config.DebridRealDebrid:
		if r.URL.Path == "/torrents" && (q.Get("page") == "" || q.Get("page") == "1") {
			list := rows(`{"id":"%s","hash":"%s","status":"downloaded","bytes":1000000000,"progress":100}`)
			h.Set("X-Total-Count", fmt.Sprint(strings.Count(list, "hash")))
			return "[" + list + "]", h
		} else if strings.HasPrefix(r.URL.Path, "/torrents/info/") {
			return fmt.Sprintf(`{"id":"%s","hash":"%s","status":"downloaded","files":[{"id":1,"path":"/%s","bytes":1000000000,"selected":1}],"links":["https://rd.example/file"]}`, id, hash, wanted), h
		}
	case config.DebridAllDebrid:
		const row = `{"id":%s,"hash":"%s","statusCode":4}`
		if r.URL.Path == "/v4.1/magnet/status" {
			_ = r.ParseForm()
			if want := r.Form.Get("id"); want != "" {
				if want == "88" {
					hash = rankedHash(1)
				}
				return fmt.Sprintf(`{"status":"success","data":{"magnets":[`+row+`]}}`, want, hash), h
			}
			return `{"status":"success","data":{"magnets":[` + rows(row) + `]}}`, h
		} else if r.URL.Path == "/v4/magnet/files" {
			if b, _ := io.ReadAll(r.Body); strings.Contains(string(b)+r.URL.RawQuery, "88") {
				id, wanted = "88", "Signal.S01E02.mkv"
			}
			return fmt.Sprintf(`{"status":"success","data":{"magnets":[{"id":"%s","files":[{"n":"%s","s":1000000000,"l":"https://alldebrid.com/f/file"}]}]}}`, id, wanted), h
		}
	case config.DebridOffcloud:
		switch {
		case r.URL.Path == "/cloud/history":
			return "[" + rows(`{"requestId":"%s","status":"downloaded","originalLink":"magnet:?xt=urn:btih:%s"}`) + "]", h
		case r.URL.Path == "/cloud/status":
			return `{"status":"downloaded"}`, h
		case strings.HasPrefix(r.URL.Path, "/cloud/explore/"):
			return fmt.Sprintf(`[{"id":"1","path":"%s","size":1000000000,"url":"https://cdn.example/file"}]`, wanted), h
		}
	}
	return "", h
}

// A finished add decides itself, whatever the search shows by then: usable
// content binds as this job's add, content Keep cannot use ends the add as
// failed and spends its release, and the item stays on the account. The
// same for an automatic job and a pick, on every provider Keep can add to.
func TestFinishedAddDecidesItself(t *testing.T) {
	type row struct {
		name          string
		rows          []core.Release // the search once the item has finished
		rival, hidden bool           // another finished copy listed; the item missing from the listing
	}
	cases := []row{
		{"still in the search", rankedRows(3), false, false},
		{"search empty", nil, false, false},
		{"another candidate left", rankedRows(3)[1:], false, false},
		{"another release on the account", rankedRows(3)[1:], true, false},
		{"not in the listing", nil, false, true},
	}
	for _, kind := range []string{config.DebridTorBox, config.DebridRealDebrid, config.DebridAllDebrid, config.DebridOffcloud} {
		for _, picked := range []bool{false, true} {
			for _, usable := range []bool{true, false} {
				for _, tc := range cases {
					if tc.hidden && (kind == config.DebridTorBox || kind == config.DebridOffcloud) {
						// TorBox learns the item of a queue entry from the listing,
						// and Offcloud names an item's content only there.
						continue
					}
					t.Run(fmt.Sprintf("%s/picked %v/usable %v/%s", kind, picked, usable, tc.name), func(t *testing.T) {
						finishedAdd(t, kind, picked, usable, tc.rows, tc.rival, tc.hidden)
					})
				}
			}
		}
	}
}

func finishedAdd(t *testing.T, kind string, picked, usable bool, rows []core.Release, rival, hidden bool) {
	ctx := t.Context()
	s, j := execution(t)
	if picked {
		j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(rankedRows(1)[0]).encode()
		j = must(s.Store.UpdateJob(ctx, j))
	}
	s.Download = func() bool { return true }
	adds, deletes := 0, 0
	var finished atomic.Bool
	scripted := scriptedProvider(t, s, j, kind, "pending", &adds)
	name := "Signal.S01E05.mkv"
	if usable {
		name = "Signal.S01E02.mkv"
	}
	transport := providerTransport(func(r *http.Request) (*http.Response, error) {
		if removal(r) {
			deletes++
		}
		if finished.Load() {
			if body, h := finishedItem(kind, r, name, !hidden, rival); body != "" {
				return &http.Response{Request: r, StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader(body))}, nil
			}
		}
		return scripted(r)
	})
	var clock atomic.Int64
	clock.Store(executionTime.UnixNano())
	cfg := config.Debrid{Providers: []config.DebridProvider{{ID: "one", Kind: kind, Enabled: true, APIKey: "test-key-123"}}}
	svc := debrid.NewService(cfg, debrid.Options{DB: store.OpenTest(t), InstallID: s.InstallID, Now: func() time.Time { return time.Unix(0, clock.Load()).UTC() },
		ProviderOptions: debrid.ProviderOptions{BaseURL: "https://provider.invalid", HTTPClient: &http.Client{Transport: transport}, ReadyPolls: 1, PollInterval: time.Millisecond}})
	t.Cleanup(svc.Close)
	check(t, svc.SetKeepAdds(true, kind))
	s.Inventories, s.Add, s.Claim = svc.KeepInventories, svc.AcquireForKeep, svc.ReadKeepClaim
	j = finish(t, s, j, s.NewPass().Run(ctx, j))
	open := must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))
	if adds != 1 || len(open) != 1 || open[0].State != keep.DispatchPending {
		t.Fatalf("followed add: sent %d, open %+v, job %+v", adds, open, j)
	}
	finished.Store(true)
	s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) { return slices.Clone(rows), nil }
	now := open[0].ReadAt
	for range 4 {
		now = now.Add(time.Hour)
		clock.Store(now.UnixNano())
		s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return now, nil })
		src := ReconcileSources{Configured: svc.KeepAccountConfigured, Observe: svc.ObserveKeepAccount, Lookup: svc.LookupKeepItem, Claim: svc.ReadKeepClaim, Clock: s.Store.DatabaseTime}
		in, _ := src.Pass()(ctx, open[0])
		must(s.Store.SettleDispatch(ctx, keep.Settler{Node: "leader"}, in, runner.Continuation(runner.Result{})))
		j = leaseJob(t, s, must(s.Store.Job(ctx, j.ID)))
		j = finish(t, s, j, s.NewPass().Run(ctx, j))
		if open = must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey)); len(open) == 0 {
			break
		}
	}
	if len(open) != 0 || adds != 1 || j.Adds != 1 || deletes != 0 {
		t.Fatalf("open %+v, sent %d, deletes %d, job %s %s, adds %d, attempts %+v", open, adds, deletes, j.Status, j.Outcome, j.Adds, j.Attempts)
	}
	b := must(s.Store.Bindings(ctx, j.KeepID))[0]
	if !usable {
		if b.HoldID != 0 || !keep.Spent(j.Attempts, "r000", "") || picked != (j.Status == keep.JobFailed) {
			t.Fatalf("unusable: binding %+v, job %+v", b, j)
		}
		return
	}
	by := keep.BoundByMatch
	if picked {
		by = keep.BoundByPick
	}
	if j.Status != keep.JobDone || b.ReleaseID != "r000" || b.BoundBy != by || must(s.Store.Hold(ctx, b.HoldID)).ContentKey != rankedHash(0) || must(s.Store.AllRoutes(ctx, b.HoldID))[0].ItemID != "77" {
		t.Fatalf("usable: job %+v, binding %+v", j, b)
	}
}
