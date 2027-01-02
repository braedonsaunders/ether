package plex

import (
	"context"
	"strings"
)

const collectionShelfPrefix = "collection.grid."

// collectionShelf reports whether a stored shelf is the list of a collection
// (collectionSnapshotIdentity).
func collectionShelf(id string) bool { return strings.HasPrefix(id, collectionShelfPrefix) }

// storedCollectionShelf finds the list of a collection that was stored last, when this
// server has not read the collection since it started, and nothing has changed since.
func (s *Server) storedCollectionShelf(ctx context.Context, scope, id, identity, revision string) (generation string, ok bool) {
	db := s.runtimeDB()
	if db == nil {
		return "", false
	}
	s.shelfMu.Lock()
	_, known := s.shelfCuts[identity]
	s.shelfMu.Unlock()
	if known {
		return "", false
	}
	var stored string
	err := db.QueryRowContext(ctx, `SELECT generation,hub_presentation FROM plex_shelf_generations
 WHERE scope=? AND hub_id=? AND hub_id<>'' AND hub_parent=0 AND expires_at>=? ORDER BY hub_published_at DESC LIMIT 1`,
		scope, id, s.now().Unix()).Scan(&generation, &stored)
	return generation, err == nil && stored == revision
}
