package match

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/store"
)

// oddService is one account of kind whose requests go to rest, except the
// ones answers names by their path (a list path without an id only).
func oddService(t *testing.T, s Sources, kind string, rest providerTransport, answers func(*http.Request) (int, string)) *debrid.Service {
	t.Helper()
	transport := providerTransport(func(r *http.Request) (*http.Response, error) {
		code, body := answers(r)
		if body == "" {
			return rest(r)
		}
		h := http.Header{}
		if r.URL.Path == "/torrents" {
			h.Set("X-Total-Count", fmt.Sprint(strings.Count(body, `"status"`)))
		}
		return &http.Response{Request: r, StatusCode: code, Header: h, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	svc := debrid.NewService(config.Debrid{RemoveUncached: true, Providers: []config.DebridProvider{{ID: "one", Kind: kind, Enabled: true, APIKey: "test-key-123"}}},
		debrid.Options{DB: store.OpenTest(t), InstallID: s.InstallID, ProviderOptions: debrid.ProviderOptions{BaseURL: "https://provider.invalid", HTTPClient: &http.Client{Transport: transport}, ReadyPolls: 1, PollInterval: time.Millisecond}})
	t.Cleanup(svc.Close)
	check(t, svc.SetKeepAdds(true, kind))
	return svc
}

// The search Play makes before an add takes the first row it can use and
// skips the others. Keep has read the account by its own rule before that: an
// item of the wanted hash in a state it cannot judge is asked for by its id, and
// is used or holds the title back. A listing none of whose rows it can read shows
// nothing: on Real-Debrid and Offcloud, where the add asks that listing, and on
// AllDebrid, whose upload reads it, no add leaves. On the first two an item whose
// id alone cannot be read holds its title back too. TorBox adds nothing it
// already has, so no such row stops an add there.
func TestOddRowSendsNoAdd(t *testing.T) {
	hash := rankedHash(0)
	magnet := "magnet:?xt=urn:btih:" + hash
	wrap := map[string]string{
		config.DebridRealDebrid: "[%s]",
		config.DebridAllDebrid:  `{"status":"success","data":{"magnets":[%s]}}`,
		config.DebridTorBox:     `{"success":true,"data":[%s,{"id":5,"hash":"ffffffffffffffffffffffffffffffffffffffff","download_state":"completed"}]}`,
		config.DebridOffcloud:   "[%s]",
	}
	paths := map[string]string{config.DebridRealDebrid: "/torrents", config.DebridAllDebrid: "/v4.1/magnet/status", config.DebridTorBox: "/torrents/mylist", config.DebridOffcloud: "/cloud/history"}
	for _, tc := range []struct{ kind, name, row string }{
		{config.DebridTorBox, "a state of another type", `{"id":77,"hash":"` + hash + `","download_state":7}`},
		{config.DebridTorBox, "a state it does not know", `{"id":77,"hash":"` + hash + `","download_state":"new"}`},
		{config.DebridTorBox, "an id of another type", `{"id":[],"hash":"` + hash + `","download_state":"completed"}`},
		{config.DebridTorBox, "a hash of another type", `{"id":77,"hash":7,"download_state":"completed"}`},
		{config.DebridTorBox, "no hash", `{"id":77,"download_state":"completed"}`},
		{config.DebridOffcloud, "a state of another type", `{"requestId":"77","originalLink":"` + magnet + `","status":7}`},
		{config.DebridOffcloud, "a state it does not know", `{"requestId":"77","originalLink":"` + magnet + `","status":"new"}`},
		{config.DebridOffcloud, "an id of another type", `{"requestId":7,"originalLink":"` + magnet + `","status":"downloaded"}`},
		{config.DebridOffcloud, "a link of another type", `{"requestId":"77","originalLink":7,"status":"downloaded"}`},
		{config.DebridOffcloud, "a magnet without a hash", `{"requestId":"77","originalLink":"magnet:?dn=x","status":"downloaded"}`},
		{config.DebridOffcloud, "no link", `{"requestId":"77","status":"downloaded"}`},
		{config.DebridRealDebrid, "a state of another type", `{"id":"77","hash":"` + hash + `","status":7}`},
		{config.DebridRealDebrid, "an id of another type", `{"id":7,"hash":"` + hash + `","status":"downloaded"}`},
		{config.DebridRealDebrid, "a hash of another type", `{"id":"77","hash":7,"status":"downloaded"}`},
		{config.DebridAllDebrid, "a state of another type", `{"id":77,"hash":"` + hash + `","statusCode":"new"}`},
		{config.DebridAllDebrid, "a hash of another type", `{"id":77,"hash":7,"statusCode":4}`},
	} {
		t.Run(tc.kind+"/"+tc.name, func(t *testing.T) {
			s, j := execution(t)
			s.Download = func() bool { return true }
			adds := 0
			svc := oddService(t, s, tc.kind, scriptedProvider(t, s, j, tc.kind, "ready", &adds), func(r *http.Request) (int, string) {
				if r.URL.Path == paths[tc.kind] && r.URL.Query().Get("id") == "" {
					return 200, fmt.Sprintf(wrap[tc.kind], tc.row)
				}
				return 0, ""
			})
			s.Inventories, s.Add = svc.KeepInventories, svc.AcquireForKeep
			// The leader reads by the database's clock.
			ctx := debrid.WithKeepReadings(t.Context(), func(context.Context) (time.Time, error) { return executionTime, nil }, nil)
			r := s.NewPass().Run(ctx, j)
			if tc.kind == config.DebridTorBox && !strings.Contains(tc.name, "state") {
				if adds != 1 || r.Settle == nil {
					t.Fatalf("%d adds: %v %v %+v", adds, r.Verdict, r.Err, r.Settle)
				}
				return
			}
			unread := r.Verdict == runner.AccountUnreadable || tc.kind == config.DebridAllDebrid && errors.Is(r.Err, debrid.ErrListIncomplete)
			used := strings.Contains(tc.name, "state") && r.Verdict == runner.Matched
			if adds != 0 || r.Settle != nil || r.Publish != nil && !used || !unread && !used {
				t.Fatalf("%d adds: %v %v %+v", adds, r.Verdict, r.Err, r.Settle)
			}
		})
	}
}

// A finished add whose file gets no link: the add stays open, and the
// reconciler finds the finished item on the account. The title is then bound
// from the listing, which asks for no link: the link is asked for once.
func TestRefusedLinkIsAskedForOnce(t *testing.T) {
	links := map[string]string{config.DebridRealDebrid: "/unrestrict/link", config.DebridAllDebrid: "/v4/link/unlock", config.DebridTorBox: "/torrents/requestdl"}
	for kind, path := range links {
		t.Run(kind, func(t *testing.T) {
			ctx := t.Context()
			s, j := execution(t)
			now := executionTime
			s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return now, nil })
			s.Download = func() bool { return false }
			adds, asked := 0, 0
			listing := map[string]string{
				config.DebridRealDebrid: `[{"id":"77","hash":"%s","status":"downloaded"}]`,
				config.DebridAllDebrid:  `{"status":"success","data":{"magnets":[{"id":77,"hash":"%s","statusCode":4}]}}`,
				config.DebridTorBox:     `{"success":true,"data":[{"id":77,"hash":"%s","download_state":"completed","download_present":true,"download_finished":true}]}`,
			}[kind]
			svc := oddService(t, s, kind, scriptedProvider(t, s, j, kind, "ready", &adds), func(r *http.Request) (int, string) {
				switch {
				case r.URL.Path == path && kind == config.DebridAllDebrid:
					asked++
					return 200, `{"status":"error","error":{"code":"LINK_DOWN","message":"x"}}`
				case r.URL.Path == path:
					asked++
					return 404, `{"error":"unknown_ressource","error_code":7}`
				case adds > 0 && r.URL.Query().Get("id") == "" && (r.URL.Path == "/torrents" || r.URL.Path == "/v4.1/magnet/status" || r.URL.Path == "/torrents/mylist"):
					return 200, fmt.Sprintf(listing, rankedHash(0))
				}
				return 0, ""
			})
			s.Inventories, s.Add = svc.KeepInventories, svc.AcquireForKeep
			r := s.NewPass().Run(ctx, j)
			j = settle(t, s, j, r)
			rows := must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))
			if adds != 1 || asked != 1 || len(rows) != 1 || r.Settle.Receipt.ItemID != "77" || r.Settle.Receipt.Outcome != keep.ReceiptUncertain {
				t.Fatalf("%d adds, %d link requests, %d rows, receipt %+v, %v", adds, asked, len(rows), r.Settle.Receipt, r.Err)
			}
			claimed(t, svc, rows[0]) // a server's first reading comes a minute after the send
			src := ReconcileSources{Configured: svc.KeepAccountConfigured, Observe: svc.ObserveKeepAccount, Lookup: svc.LookupKeepItem, Claim: svc.ReadKeepClaim, Clock: s.Store.DatabaseTime}
			for range 3 {
				now = now.Add(time.Hour)
				rows = must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))
				if len(rows) == 0 {
					break
				}
				in, err := src.Pass()(ctx, rows[0])
				check(t, err)
				if in.Reading.Item != keep.ItemUsable {
					t.Fatalf("the reconciler reads %+v", in.Reading)
				}
				must(s.Store.SettleDispatch(ctx, keep.Settler{Node: "node"}, in, runner.Continuation(runner.Result{})))
			}
			r = s.NewPass().Run(ctx, leaseJob(t, s, must(s.Store.Job(ctx, j.ID))))
			if r.Release != nil {
				defer r.Release()
			}
			if r.Settle == nil || r.Settle.Publication == nil || adds != 1 || asked != 1 {
				t.Fatalf("%v %v, %d adds, %d link requests", r.Verdict, r.Err, adds, asked)
			}
		})
	}
}
