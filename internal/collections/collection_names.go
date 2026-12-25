package collections

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

// CollectionNames returns the collections among keys that the viewer may see, by name and
// type, without a look at their titles. One that can't be told without them, such as a
// franchise or a mixed collection as a whole, is not among them.
func (s *Service) CollectionNames(ctx context.Context, user *core.User, keys []core.RatingKey) (map[core.RatingKey]core.Collection, error) {
	bases := make(map[core.RatingKey]int64, len(keys))
	halves := make(map[core.RatingKey]core.MediaType, len(keys))
	var ids []int64
	for _, key := range keys {
		if key.Kind() != core.KindSmart || key.IsEphemeral() || key.IsHomeNetwork() {
			continue
		}
		base, section := s.collectionSection(ctx, key)
		bases[key], halves[key] = base.TMDB(), section
		ids = append(ids, base.TMDB())
	}
	rows, err := s.rowsByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make(map[core.RatingKey]core.Collection, len(bases))
	for key, id := range bases {
		row, section := rows[id], halves[key]
		if row == nil || !visible(row, user) || section != "" && (row.spec.MediaType != MediaMixed || !typeMatches(row.spec, section)) {
			continue
		}
		if c, ok := namedCollection(key, row, section); ok {
			out[key] = c
		}
	}
	return out, nil
}

// namedCollection is what can be said of a collection without its titles. ok is false when
// only they tell its type.
func namedCollection(key core.RatingKey, row *specRow, section core.MediaType) (c core.Collection, ok bool) {
	media := section
	switch {
	case row.spec.MediaType == MediaMovie:
		media = core.TypeMovie
	case row.spec.MediaType == MediaShow:
		media = core.TypeShow
	case media == "" && isPluginMediaType(row.spec.MediaType):
		media = core.MediaType(row.spec.MediaType)
	}
	return core.Collection{Key: key, Title: row.spec.Name, OwnerUserID: row.owner, Type: media}, media != ""
}
