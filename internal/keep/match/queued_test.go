package match

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/store"
)

// A provider answer that made something is never settled as one that
// made nothing: TorBox answering a cached-only add with a queue entry
// leaves the dispatch open for reconciliation while that entry is not
// proven removed.
func TestExecuteQueuedAnswerStaysOpen(t *testing.T) {
	ctx := t.Context()
	s, j := execution(t)
	s.Download = func() bool { return false }
	adds := 0
	scripted := scriptedProvider(t, s, j, config.DebridTorBox, "pending", &adds)
	transport := providerTransport(func(r *http.Request) (*http.Response, error) {
		resp, err := scripted(r)
		if err == nil && adds > 0 && r.URL.Path == "/queued/getqueued" {
			resp.Body = io.NopCloser(strings.NewReader(fmt.Sprintf(`{"success":true,"data":[{"id":555,"hash":"%s","type":"torrent"}]}`, rankedHash(0))))
		}
		return resp, err
	})
	cfg := config.Debrid{CachedOnly: true, Providers: []config.DebridProvider{{ID: "p0", Kind: config.DebridTorBox, Enabled: true, APIKey: "test-key-123"}}}
	svc := debrid.NewService(cfg, debrid.Options{DB: store.OpenTest(t), InstallID: s.InstallID, ProviderOptions: debrid.ProviderOptions{BaseURL: "https://provider.invalid", HTTPClient: &http.Client{Transport: transport}, ReadyPolls: 1, PollInterval: time.Millisecond}})
	t.Cleanup(svc.Close)
	svc.SetKeepAdds(true, config.DebridTorBox)
	s.Inventories, s.Add = svc.KeepInventories, svc.AcquireForKeep
	r := s.NewPass().Run(ctx, j)
	if adds != 1 {
		t.Fatalf("sent %d: %+v", adds, r)
	}
	if r.Settle != nil {
		settle(t, s, j, r)
	}
	open := must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))
	if len(open) != 1 || open[0].QueueID != "555" {
		got := must(s.Store.Job(ctx, j.ID))
		t.Fatalf("the queued add has no open dispatch: %+v; job %s %s %s; err %v", open, got.Status, got.Outcome, got.Reason, r.Err)
	}
	// While it is open no other candidate is added: one open add per title.
	j = leaseJob(t, s, must(s.Store.Job(ctx, j.ID)))
	r = s.NewPass().Run(ctx, j)
	if adds != 1 || r.Verdict != runner.Downloading {
		t.Fatalf("another add while the queue entry is followed: sent %d, %+v", adds, r)
	}
}
