package collections

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("collections", 22, "SELECT 1;")
	store.RegisterApply("collections", 22, migrateContentScope)
}

func migrateContentScope(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `SELECT id,spec_json FROM collections_specs`)
	if err != nil {
		return err
	}
	defer rows.Close()
	docs := make(map[int64]string)
	for rows.Next() {
		var id int64
		var raw string
		if err := rows.Scan(&id, &raw); err != nil {
			return err
		}
		var doc map[string]json.RawMessage
		if err := json.Unmarshal([]byte(raw), &doc); err != nil {
			return err
		}
		if _, exists := doc["contentScope"]; exists {
			continue
		}
		var mediaType string
		if rawType := doc["mediaType"]; rawType != nil {
			if err := json.Unmarshal(rawType, &mediaType); err != nil {
				return err
			}
		}
		doc["contentScope"], err = json.Marshal(scopeForType(mediaType))
		if err != nil {
			return err
		}
		encoded, err := json.Marshal(doc)
		if err != nil {
			return err
		}
		docs[id] = string(encoded)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for id, doc := range docs {
		if _, err := tx.ExecContext(ctx, `UPDATE collections_specs SET spec_json=? WHERE id=?`, doc, id); err != nil {
			return err
		}
	}
	return nil
}

func scopeForType(mediaType string) []string {
	switch mediaType {
	case MediaMixed:
		return []string{MediaMovie, MediaShow}
	case MediaShow:
		return []string{MediaShow}
	default:
		return []string{MediaMovie}
	}
}

// normalizeScope projects exact library selections onto the catalogue types
// used by sources and by Plex/Vela section delivery.
func (s *Service) normalizeScope(ctx context.Context, sp *core.CollectionSpec) {
	Normalize(sp)
	if !sp.HasLibraryScope() || s.librarySections == nil {
		return
	}
	libraries := s.librarySections(ctx)
	var movie, show bool
	for _, scope := range sp.ContentScope {
		typ := core.MediaType(scope)
		if id, exact := core.ParseCollectionLibraryScope(scope); exact {
			typ = libraries[int(id)]
		}
		movie = movie || typ == core.TypeMovie
		show = show || typ == core.TypeShow
	}
	switch {
	case movie && !show:
		sp.MediaType = MediaMovie
	case show && !movie:
		sp.MediaType = MediaShow
	default:
		sp.MediaType = MediaMixed
	}
}

// WithScopeMembers supplies membership for an exact catalogue library.
func WithScopeMembers(fn func(context.Context, core.LibraryID, []core.RatingKey) (map[core.RatingKey]bool, error)) Option {
	return func(s *Service) { s.scopeMembers = fn }
}

func (s *Service) scopedMembers(ctx context.Context, sp core.CollectionSpec, keys []core.RatingKey) (map[core.RatingKey]bool, error) {
	if !sp.HasLibraryScope() {
		return nil, nil
	}
	members := make(map[core.RatingKey]bool)
	for _, scope := range sp.ContentScope {
		switch scope {
		case MediaMovie, MediaShow:
			for _, key := range keys {
				if scope == MediaMovie && key.Kind() == core.KindMovie ||
					scope == MediaShow && (key.Kind() == core.KindShow || key.Kind() == core.KindSeason || key.Kind() == core.KindEpisode) {
					members[key] = true
				}
			}
		default:
			id, _ := core.ParseCollectionLibraryScope(scope)
			if s.scopeMembers == nil {
				return nil, core.ErrNotAvailable
			}
			found, err := s.scopeMembers(ctx, id, keys)
			if err != nil {
				return nil, err
			}
			for key := range found {
				members[key] = true
			}
		}
	}
	return members, nil
}

type describeScopeKey struct{}

// WithDescribeScope carries the owner's picker selection through the draft tool.
func WithDescribeScope(ctx context.Context, mediaType string, scope []string) context.Context {
	return context.WithValue(ctx, describeScopeKey{}, core.CollectionSpec{MediaType: mediaType, ContentScope: scope})
}
