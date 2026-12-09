package resolver

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
)

type optimisticDebridIndexer struct{ fakeIndexer }

func (*optimisticDebridIndexer) FetchNZB(_ context.Context, rel core.Release) ([]byte, error) {
	return (&debrid.Payload{ReleaseID: rel.ID, InfoHash: rel.InfoHash, Path: rel.Name + ".mkv", Size: rel.Size}).Encode(), nil
}

func TestOptimisticStartPreferredOnlyUsenet(t *testing.T) {
	cfg := testCfg()
	cfg.Resolver.OptimisticStart = true
	h := backgroundBadHealth{entered: make(chan struct{}), release: make(chan struct{})}
	svc := New(&fakeIndexer{releases: movieReleases()}, h, nil, cfg, Options{})
	defer svc.Close()

	res, err := svc.Resolve(core.WithExplicitPlay(context.Background()), core.ResolveRequest{
		Title:         matrixTitle(),
		Client:        webCaps(),
		Prefer:        "sd720",
		PreferredOnly: true,
	})
	if err != nil || res == nil || res.Release.ID != "sd720" {
		t.Fatalf("optimistic preferred-only = %+v, %v", res, err)
	}
	if len(res.Alternates) != 0 {
		t.Fatalf("preferred-only alternates = %+v, want none", res.Alternates)
	}

	<-h.entered
	close(h.release)
	svc.bgWG.Wait()
	if !svc.isBad("sd720") {
		t.Fatal("background failure did not mark preferred Usenet release bad")
	}
}

func TestOptimisticStartPreferredOnlyKeepsSyncChecksForDebridAndBackground(t *testing.T) {
	t.Run("debrid stays synchronous", func(t *testing.T) {
		cfg := testCfg()
		cfg.Resolver.OptimisticStart = true
		rel := torrent(movieReleases()[1])
		var checks atomic.Int64
		idx := &optimisticDebridIndexer{fakeIndexer: fakeIndexer{releases: []core.Release{rel}}}
		svc := New(idx, fakeHealth{unhealthy: map[string]bool{rel.ID: true}, checks: &checks}, nil, cfg, Options{})
		defer svc.Close()

		res, err := svc.Resolve(core.WithExplicitPlay(context.Background()), core.ResolveRequest{
			Title:         matrixTitle(),
			Client:        webCaps(),
			Prefer:        rel.ID,
			PreferredOnly: true,
		})
		if !errors.Is(err, core.ErrNotAvailable) || res != nil {
			t.Fatalf("expected ErrNotAvailable for unhealthy preferred debrid, got %+v, %v", res, err)
		}
		if checks.Load() != 1 {
			t.Fatalf("expected synchronous health check count 1, got %d", checks.Load())
		}
	})

	t.Run("speculative usenet stays synchronous", func(t *testing.T) {
		cfg := testCfg()
		cfg.Resolver.OptimisticStart = true
		var checks atomic.Int64
		svc := New(&fakeIndexer{releases: movieReleases()}, fakeHealth{unhealthy: map[string]bool{"sd720": true}, checks: &checks}, nil, cfg, Options{})
		defer svc.Close()

		ctx, cancel := core.WithSpeculative(context.Background())
		defer cancel()
		res, err := svc.Resolve(ctx, core.ResolveRequest{
			Title:         matrixTitle(),
			Client:        webCaps(),
			Prefer:        "sd720",
			PreferredOnly: true,
		})
		if !errors.Is(err, core.ErrNotAvailable) || res != nil {
			t.Fatalf("expected ErrNotAvailable for unhealthy speculative usenet, got %+v, %v", res, err)
		}
		if checks.Load() != 1 {
			t.Fatalf("expected synchronous health check count 1, got %d", checks.Load())
		}
	})

	t.Run("background usenet stays synchronous", func(t *testing.T) {
		cfg := testCfg()
		cfg.Resolver.OptimisticStart = true
		var checks atomic.Int64
		svc := New(&fakeIndexer{releases: movieReleases()}, fakeHealth{unhealthy: map[string]bool{"sd720": true}, checks: &checks}, nil, cfg, Options{})
		defer svc.Close()

		ctx := core.WithBackgroundBudget(context.Background(), func(context.Context, string, string, int64) error { return nil })
		res, err := svc.Resolve(ctx, core.ResolveRequest{
			Title:         matrixTitle(),
			Client:        webCaps(),
			Prefer:        "sd720",
			PreferredOnly: true,
		})
		if !errors.Is(err, core.ErrNotAvailable) || res != nil {
			t.Fatalf("expected ErrNotAvailable for unhealthy background usenet, got %+v, %v", res, err)
		}
		if checks.Load() != 1 {
			t.Fatalf("expected synchronous health check count 1, got %d", checks.Load())
		}
	})
}
