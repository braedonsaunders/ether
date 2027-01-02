package playstate

import "context"

// Known distinguishes a tombstone or expired record from a play that
// predated takeover support. Only the latter can use the legacy route.
func (s *PlayStore) Known(ctx context.Context, kind, id string) (bool, error) {
	var known bool
	err := s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM clusterplayback_plays WHERE kind=? AND (session=? OR alias=?))", kind, id, id).Scan(&known)
	return known, err
}
