package experience

import (
	"context"
	"fmt"
	"math/rand/v2"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

var _ frontend.LibraryShuffler = (*Service)(nil)

// pluginShuffleOrder is a plugin catalogue that says when the index its
// shuffled order walks is there. An update builds it after the server listens.
type pluginShuffleOrder interface {
	ShuffleReady(ctx context.Context) bool
}

func (s *Service) pluginShuffleReady(ctx context.Context) bool {
	order, ok := s.d.PluginLibraries.(pluginShuffleOrder)
	return ok && order.ShuffleReady(ctx)
}

// ShufflesLibrary reports a plugin library whose Random order covers it
// whole. A plugin collection keeps its own row order.
func (s *Service) ShufflesLibrary(ctx context.Context, viewID string) bool {
	id, err := strconv.ParseInt(viewID, 10, 64)
	if err != nil || !s.pluginShuffleReady(ctx) {
		return false
	}
	lib, err := s.d.PluginLibraries.Library(ctx, core.LibraryID(id))
	return err == nil && lib.Source == core.LibraryPlugin
}

// shuffledPluginQuery turns Random into one seeded order of the library, so
// that the pages of a listing together show every title once.
func (s *Service) shuffledPluginQuery(ctx context.Context, v *core.User, lib core.Library, q frontend.ItemQuery) frontend.ItemQuery {
	if q.Sort != core.SortRandom {
		return q
	}
	q.Sort, q.Desc = "", false
	// Without a scope the next page could not find this one's order.
	scope := core.BrowseScope(ctx)
	if scope != "" && s.pluginShuffles != nil && lib.Source == core.LibraryPlugin && strings.TrimSpace(q.Filter.Query) == "" && s.pluginShuffleReady(ctx) {
		viewer := int64(0)
		if v != nil {
			viewer = v.ID
		}
		q.Sort = core.ShuffleSort(s.pluginShuffles.seed(fmt.Sprintf("%d:%d:%s", viewer, lib.ID, scope), q.Offset))
	}
	return q
}

const (
	maxPluginShuffles = 1024
	pluginShuffleTTL  = 30 * time.Minute
)

type pluginShuffle struct {
	seed int64
	at   time.Time
}

// pluginShuffleSeeds keeps a listing's seed while an app pages through it. A
// first page draws a new one.
type pluginShuffleSeeds struct {
	mu    sync.Mutex
	seeds map[string]pluginShuffle
}

func (p *pluginShuffleSeeds) seed(key string, offset int) int64 {
	seed := rand.Int64()
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	kept, ok := p.seeds[key]
	if ok && offset > 0 && now.Sub(kept.at) < pluginShuffleTTL {
		seed = kept.seed
	}
	if !ok && len(p.seeds) >= maxPluginShuffles {
		oldest, at := "", now
		for k, state := range p.seeds {
			if !state.at.After(at) {
				oldest, at = k, state.at
			}
		}
		delete(p.seeds, oldest)
	}
	if p.seeds == nil {
		p.seeds = make(map[string]pluginShuffle)
	}
	p.seeds[key] = pluginShuffle{seed, now}
	return seed
}
