package auth

import (
	"context"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// DurableTokenCurrent checks that an enrolled raw credential still belongs to
// the accepted active viewer in the authoritative database. It bypasses local
// token caches so another process's revocation is visible immediately. It does
// not enroll upstream credentials or validate delegations, grants or sessions.
func (s *Service) DurableTokenCurrent(ctx context.Context, token string, viewerID int64) error {
	token = strings.TrimSpace(token)
	if s == nil || s.db == nil || ctx == nil || viewerID <= 0 || token == "" || core.IsGrantCredential(token) || core.IsAPIKeyCredential(token) || IsOwnerSession(token) || strings.HasPrefix(token, delegationPrefix) {
		return core.ErrUnauthorized
	}
	var current int64
	err := s.db.QueryRowContext(ctx, `SELECT id FROM auth_users WHERE id=? AND active=1 AND id=(SELECT user_id FROM auth_tokens WHERE token_hash=?)`, viewerID, HashToken(token)).Scan(&current)
	if err != nil || current != viewerID {
		return core.ErrUnauthorized
	}
	return nil
}

// NamedPlexTokens returns which of the given token hashes (HashToken) belong to
// credentials plex.tv names for this server, as last read from it.
func (s *Service) NamedPlexTokens(ctx context.Context, hashes []string) (map[string]bool, error) {
	keys, arg := store.TextKeyRows(store.DialectOf(s.db), hashes)
	rows, err := s.db.QueryContext(ctx, `SELECT token_hash FROM auth_tokens WHERE token_hash IN (`+keys+`)`, arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	named := make(map[string]bool, len(hashes))
	for rows.Next() {
		var hash string
		if err := rows.Scan(&hash); err != nil {
			return nil, err
		}
		named[hash] = true
	}
	return named, rows.Err()
}
