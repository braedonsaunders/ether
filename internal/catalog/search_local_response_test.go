package catalog

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type waitingSearchSource struct {
	core.MetadataSource
	started chan struct{}
	release chan struct{}
}

func (s waitingSearchSource) ID() core.MetadataSourceID { return core.MetadataTVDB }
func (s waitingSearchSource) Configured() bool          { return true }
func (s waitingSearchSource) Capabilities() core.MetadataCaps {
	return core.MetadataCaps{Movies: true, Search: true}
}

func (s waitingSearchSource) Search(ctx context.Context, _ core.MetadataSearch) ([]core.MetadataHit, error) {
	close(s.started)
	select {
	case <-s.release:
		return nil, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestLocalSearchMissDoesNotWaitForMetadataSource(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, err := New(store.OpenTest(t), nil, config.Catalog{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		src := waitingSearchSource{started: make(chan struct{}), release: make(chan struct{})}
		defer close(src.release)
		c.MetadataSources().Register(src)

		// The provider stays blocked. A normal explicit search can wait for it, but
		// a local response must return its miss without waiting at all.
		ctx, pending := core.WithSearchPending(core.WithExplicitSearch(core.WithLocalResponse(WithReadWaitBudget(t.Context(), 0))))
		start := time.Now()
		items, err := c.Search(ctx, "Missing from the mirror", []core.MediaType{core.TypeMovie}, 10)
		if err != nil || len(items) != 0 {
			t.Fatalf("local miss = %v, %v", items, err)
		}
		if waited := time.Since(start); waited != 0 {
			t.Fatalf("local miss waited %v for the provider", waited)
		}
		if !pending.Pending() {
			t.Fatal("started metadata lookup should be pending")
		}
		<-src.started // the lookup in the background
	})
}
