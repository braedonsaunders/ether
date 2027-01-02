package resolver

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/stream"
	"github.com/braedonsaunders/ether/internal/vault"
)

// A kept copy lacks volumes. Its first articles read well, so its record said healthy,
// and every start forgot the failure: the next day the page offered it as ready again.
func TestABrokenKeptCopyStaysKnownAsBroken(t *testing.T) {
	run := newScopeRun(t, "sqlite")
	ctx := t.Context()
	broken := rel("idx1-rel", "Movie.2020.1080p.WEB-DL.x264-OTHER", 7000)
	broken.IndexerID, broken.Protocol = "idx1", core.ProtocolUsenet
	good := rel("good", "Movie.2020.1080p.WEB-DL.x264-GRP", 8000)
	good.Protocol = core.ProtocolUsenet
	title := &core.Title{Key: core.MovieKey(9020), Type: core.TypeMovie, Title: "Movie", Year: 2020, Runtime: 2 * time.Hour}
	req := core.ResolveRequest{Title: title, Client: core.ClientCaps{Protocol: "plex", MaxHeight: 2160}}
	cfg := testCfg()
	cfg.Resolver.SameQualityAlternatives = 2
	cfg.Usenet.Providers = []config.UsenetProvider{{ID: "main", Host: "news.example", Enabled: true}}
	now := time.Now()
	start := func() {
		t.Helper()
		if run.s != nil {
			_ = run.s.Close()
		}
		run.s = New(&fakeIndexer{releases: []core.Release{broken, good}}, run.v, run.db, cfg, Options{Vault: run.lib, Verifier: run.v,
			ProviderScope: func() (string, bool) { return run.scope, run.locked }, Now: func() time.Time { return now }})
		t.Cleanup(func() { _ = run.s.Close() })
		// The plugins join: each one adds its indexer and asks for fresh searches.
		joined := cfg
		joined.Indexers = append(joined.Indexers[:len(joined.Indexers):len(joined.Indexers)], config.Indexer{ID: "plugin", URL: "plugin://films", Enabled: true})
		run.s.UpdateConfig(joined)
		run.s.SourcesChanged(ctx)
	}
	page := func(ctx context.Context) string {
		t.Helper()
		rows, err := run.s.VersionSlots(ctx, req, core.MaxVariants, true)
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range rows {
			if v.Release.ID == broken.ID {
				return string(v.Availability)
			}
		}
		return "not listed"
	}
	expect := func(when string, playable bool) {
		t.Helper()
		if done := run.s.RefillSearchCache(title); done != nil {
			<-done
		}
		// The second page is the list the resolver keeps between two reads.
		for read, got := range []string{page(ctx), page(core.WithColdDetail(core.WithLocalResponse(ctx), title.Key)), page(core.WithLocalResponse(ctx))} {
			if got == "not listed" || (got == string(core.VersionUnavailable)) == playable {
				t.Errorf("%s, read %d: the broken copy is offered as %q", when, read+1, got)
			}
		}
	}
	start()
	expect("before the first play", true)

	learned, extra := run.s.learnReleaseContent(ctx, title.Key, broken, []byte(scopedNZB))
	// The page was read before the copy failed: press, page, press, page.
	run.s.recordFailedValidation(ctx, learned, validation{healthChecked: true, extraContentKeys: extra,
		err: fmt.Errorf("%w: rar set lacks volumes: %w", stream.ErrIncomplete, core.ErrReleaseRejected)})
	if _, err := run.lib.(vault.HealthScope).MarkHealthyRead(ctx, run.key); err != nil {
		t.Fatal(err)
	}
	if got := run.state(run.key); got != "2/S1" {
		t.Errorf("the kept record says %s after the failure, want dead on these accounts", got)
	}
	if got := page(core.WithLocalResponse(ctx)); got != string(core.VersionUnavailable) {
		t.Errorf("the page after the failure still offers the copy as %q", got)
	}
	expect("after the failure", false)
	start()
	expect("after a restart", false)
	now = now.Add(3 * 24 * time.Hour)
	expect("three days later", false)
	start()
	expect("three days later, after a restart", false)

	// Another account may hold the missing volumes.
	run.setScope("S2")
	cfg.Usenet.Providers = append(cfg.Usenet.Providers, config.UsenetProvider{ID: "second", Host: "news2.example", Enabled: true})
	run.s.UpdateConfig(cfg)
	expect("with another account", true)
	start()
	expect("with another account, after a restart", true)
	if got := run.state(run.key); got != "2/S1" {
		t.Errorf("the kept record says %s, want what the old accounts said", got)
	}
	if err := vault.MarkPlaybackMissing(ctx, run.lib, run.key, "S2", false); err != nil {
		t.Fatal(err)
	}
	expect("missing on the new accounts too", false)
	if err := vault.MarkChecked(ctx, run.lib, run.key, vault.HealthOK, "S2"); err != nil {
		t.Fatal(err)
	}
}
