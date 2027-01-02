package collections

import (
	"context"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// namedReadChunk bounds the keys one read of named titles binds.
const namedReadChunk = 500

// ruleSnapshot reads the catalogue an evaluation uses: with a catalogue
// source, the titles its rules could match (catalogueRulesFilter), judged and
// let go piece by piece (catalogueSieve), plus the titles named by its
// sources, pushdown and providers. Titles the filter leaves out fail the
// rules, so the evaluation keeps what it would keep reading the whole
// catalogue.
//
// Under match "any" with per-viewer rules a title may match for a viewer
// alone, so every catalogue title is judged; an upcoming or mixed
// spec also reads every title released after now, since refreshing it can
// change what it matches.
func (s *Service) ruleSnapshot(ctx context.Context, sv *catalogueSieve, hasCatalog bool, named []core.RatingKey) (*snapshot, error) {
	snap := &snapshot{entries: map[core.RatingKey]*entry{}, builtAt: sv.now}
	sv.named = make(map[core.RatingKey]bool, len(named))
	var keys []core.RatingKey
	for _, k := range named {
		if k.IsPluginKey() || sv.named[k] || (k.Kind() != core.KindMovie && k.Kind() != core.KindShow) {
			continue
		}
		sv.named[k] = true
		keys = append(keys, k)
	}
	if hasCatalog {
		if err := s.sieveCatalogue(ctx, sv, snap); err != nil {
			return nil, err
		}
	}
	// Preview cards omit credits. Only person rules need them to determine
	// membership, including when the rule appears in the exclusions.
	more, err := s.namedCatalogue(ctx, keys, sv.now, factsOf(append(slices.Clone(sv.rules), sv.excludes...)).Credits)
	if err != nil {
		return nil, err
	}
	in := newInterner()
	for _, item := range more {
		e := entryFromTitle(item.title, in, sv.now)
		e.detail = e.detail || item.detailed
		snap.order = append(snap.order, e)
	}
	// The catalogue's order: most popular first, then key.
	slices.SortFunc(snap.order, func(a, b *entry) int {
		if a.pop != b.pop {
			if a.pop > b.pop {
				return -1
			}
			return 1
		}
		return compareKeys(a.key, b.key)
	})
	for _, e := range snap.order {
		snap.entries[e.key] = e
	}
	return snap, nil
}

// namedCatalogue reads the browsable catalogue titles among keys, which
// must be movie or show keys, namedReadChunk at a time by primary key.
func (s *Service) namedCatalogue(ctx context.Context, keys []core.RatingKey, now time.Time, withCredits bool) ([]catalogItem, error) {
	keys = slices.Clone(keys)
	slices.Sort(keys)
	keys = slices.Compact(keys)
	var items []catalogItem
	for start := 0; start < len(keys); start += namedReadChunk {
		part := keys[start:min(start+namedReadChunk, len(keys))]
		args := make([]any, len(part))
		for i, k := range part {
			args[i] = int64(k)
		}
		read, err := s.mirror.SnapshotWhere(ctx, now, "t.key IN ("+store.Placeholders(len(part))+")", args, withCredits)
		if err != nil {
			return nil, err
		}
		for _, item := range read {
			items = append(items, catalogItem{item.Title, item.Detailed})
		}
	}
	return items, nil
}

type catalogItem struct {
	title    core.Title
	detailed bool
}

func compareKeys(a, b core.RatingKey) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}
