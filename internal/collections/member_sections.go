package collections

import (
	"context"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// sectionKeyRange is the key range sectionKeys keeps for a Movies or TV
// section: every movie key, or every show key, and nothing else.
func sectionKeyRange(typ core.MediaType) (lo, hi core.RatingKey, ok bool) {
	switch typ {
	case core.TypeMovie:
		return core.MovieKey(0), core.ShowKey(0), true
	case core.TypeShow:
		return core.ShowKey(0), core.SeasonKey(0, 0), true
	}
	return 0, 0, false
}

// sectionMemberKey caches one section of a mixed collection's stored
// membership, apart from the full membership in Service.members.
type sectionMemberKey struct {
	id      int64
	section core.MediaType
}

// publishedMembers reports whether ms is the build row publishes, the test
// membersForRaw applies to a cached set on a published read.
func publishedMembers(ms *memberSet, row *specRow) bool {
	return ms != nil && ms.builtAt.Equal(row.lastBuilt) && (row.buildHash == "" || ms.hash == row.buildHash)
}

func (s *Service) cachedSection(id int64, section core.MediaType) *memberSet {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sectionMembers[sectionMemberKey{id, section}]
}

func (s *Service) storeSection(id int64, section core.MediaType, ms *memberSet) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sectionMembers == nil {
		s.sectionMembers = make(map[sectionMemberKey]*memberSet)
	}
	s.sectionMembers[sectionMemberKey{id, section}] = ms
}

// sectionMemberSets answers a published read of a mixed collection's Movies
// or TV section from that section's stored members alone. A cold listing
// used to load the whole membership (every plugin clip of a mixed
// collection seen from the Movies tab) only for sectionKeys to discard it.
// The result has entries only for rows it answered; the rest keep the
// normal member cache. A cached full membership still answers its row, and
// the section sets never enter Service.members.
func (s *Service) sectionMemberSets(ctx context.Context, rows []*specRow, sections []core.MediaType) ([]*memberSet, error) {
	if len(sections) == 0 || !core.PublishedCollectionReads(ctx) {
		return nil, nil
	}
	var out []*memberSet
	var missing [2][]int // row indexes to load, by section
	for i, row := range rows {
		if i >= len(sections) || !sectionFirst(row.spec, sections[i]) || row.lastBuilt.IsZero() {
			continue
		}
		if _, dynamic := etherSource(row.spec); dynamic {
			continue
		}
		if publishedMembers(s.cached(row.id), row) {
			continue
		}
		if out == nil {
			out = make([]*memberSet, len(rows))
		}
		if ms := s.cachedSection(row.id, sections[i]); publishedMembers(ms, row) {
			out[i] = ms
			continue
		}
		g := 0
		if sections[i] == core.TypeShow {
			g = 1
		}
		missing[g] = append(missing[g], i)
	}
	for g, indexes := range missing {
		if len(indexes) == 0 {
			continue
		}
		section := core.TypeMovie
		if g == 1 {
			section = core.TypeShow
		}
		ids := make([]int64, 0, len(indexes))
		for _, i := range indexes {
			ids = append(ids, rows[i].id)
		}
		keys, unshared, err := s.loadSectionMembersMany(ctx, ids, section)
		if err != nil {
			return nil, err
		}
		for _, i := range indexes {
			row := rows[i]
			ms := s.newMemberSet(row.spec, keys[row.id], unshared[row.id], row.lastBuilt, row.changedAt, row.buildHash)
			if row.spec.Refresh == RefreshLive {
				ms.loadedAt = row.lastBuilt
			}
			s.storeSection(row.id, section, ms)
			out[i] = ms
		}
	}
	return out, nil
}

// loadSectionMembersMany reads the stored members of ids whose keys fall in
// section, in member order. The (spec_id, key) index seeks straight to the
// section, so the rows read are the section's members, never the others.
// Section members carry no plugin item token, so no token resolution
// applies; a repeated key keeps its first position as resolution would.
func (s *Service) loadSectionMembersMany(ctx context.Context, ids []int64, section core.MediaType) (map[int64][]core.RatingKey, map[int64]map[core.RatingKey]bool, error) {
	keysByID := make(map[int64][]core.RatingKey, len(ids))
	unsharedByID := make(map[int64]map[core.RatingKey]bool)
	lo, hi, ok := sectionKeyRange(section)
	if !ok || len(ids) == 0 {
		return keysByID, unsharedByID, nil
	}
	source, encoded, err := collectionIDSet(s.db, ids)
	if err != nil {
		return nil, nil, err
	}
	hint := ""
	if store.DialectOf(s.db) != store.Postgres {
		hint = " INDEXED BY " + catalog.CollectionMemberKeyIndex
	}
	rows, err := s.db.QueryContext(ctx, `SELECT m.spec_id,m.key,m.shared FROM collections_members m`+hint+`
		WHERE m.spec_id IN (`+source+`) AND m.key>=? AND m.key<? ORDER BY m.spec_id,m.pos`, encoded, int64(lo), int64(hi))
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	type specKey struct {
		id  int64
		key core.RatingKey
	}
	seen := make(map[specKey]bool)
	for rows.Next() {
		var id, k int64
		var shared int
		if err := rows.Scan(&id, &k, &shared); err != nil {
			return nil, nil, err
		}
		key := core.RatingKey(k)
		if seen[specKey{id, key}] {
			continue
		}
		seen[specKey{id, key}] = true
		keysByID[id] = append(keysByID[id], key)
		if shared == 0 {
			if unsharedByID[id] == nil {
				unsharedByID[id] = make(map[core.RatingKey]bool)
			}
			unsharedByID[id][key] = true
		}
	}
	return keysByID, unsharedByID, rows.Err()
}
