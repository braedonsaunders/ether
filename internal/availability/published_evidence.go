package availability

import (
	"context"
	"fmt"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
)

type publishedEvidenceReader interface {
	PublishedDiscoveryEvidence(context.Context, []core.RatingKey, []core.RatingKey, core.Filter) (map[core.RatingKey]core.PublishedDiscoveryEvidence, error)
}

type publishedEvidenceMemoKey struct{}

type publishedEvidenceScope struct {
	memo                 *core.SearchMemo
	gateRevision         string
	visibilityGeneration uint64
}

type publishedEvidenceMemo struct {
	mu   sync.Mutex
	keys map[core.RatingKey]core.PublishedDiscoveryEvidence
}

// readPublishedEvidence lets later checks in the same search reuse raw gate
// evidence. Title policy, scope, dates and playback pins are still evaluated
// for each projection. Fresh policy proofs use an unmarked context.
func (s *Service) readPublishedEvidence(ctx context.Context, reader publishedEvidenceReader, shows, releases []core.RatingKey, f core.Filter) (map[core.RatingKey]core.PublishedDiscoveryEvidence, error) {
	scope, _ := ctx.Value(publishedEvidenceMemoKey{}).(publishedEvidenceScope)
	if scope.memo == nil {
		return reader.PublishedDiscoveryEvidence(ctx, shows, releases, f)
	}
	id := fmt.Sprintf("published-discovery:%p:%s:%d:%s:%d:%d:%d:%d:%d:%t:%t:%t",
		s, scope.gateRevision, scope.visibilityGeneration, f.GatePolicy, f.GateRev, f.GateNow, f.ShowGateCutoff, f.EpisodeGateCutoff, f.GateSeedCutoff, f.GateShowAired, f.DigitalDiscovery, f.DigitalDateEvidence)
	value, ok := scope.memo.Load(id)
	if !ok {
		value = scope.memo.LoadOrStore(id, &publishedEvidenceMemo{keys: make(map[core.RatingKey]core.PublishedDiscoveryEvidence)})
	}
	batch := value.(*publishedEvidenceMemo)
	batch.mu.Lock()
	defer batch.mu.Unlock()
	missing := func(keys []core.RatingKey) []core.RatingKey {
		var out []core.RatingKey
		for _, key := range keys {
			if _, checked := batch.keys[key]; !checked {
				out = append(out, key)
			}
		}
		return out
	}
	newShows, newReleases := missing(shows), missing(releases)
	if len(newShows)+len(newReleases) > 0 {
		found, err := reader.PublishedDiscoveryEvidence(ctx, newShows, newReleases, f)
		if err != nil {
			return nil, err
		}
		for _, keys := range [][]core.RatingKey{newShows, newReleases} {
			for _, key := range keys {
				batch.keys[key] = found[key]
			}
		}
	}
	found := make(map[core.RatingKey]core.PublishedDiscoveryEvidence, len(shows)+len(releases))
	for _, keys := range [][]core.RatingKey{shows, releases} {
		for _, key := range keys {
			found[key] = batch.keys[key]
		}
	}
	return found, nil
}
