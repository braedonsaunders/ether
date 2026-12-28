package livetv

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

// homeRecentWindow is how long a watched channel leads the Home live row.
const homeRecentWindow = 7 * 24 * time.Hour

// recentHomeIDs lists the channels u watched last, the latest first. It reads
// the stored viewing history, so every server of a cluster answers the same
// and a cleared history leaves none.
func (s *Service) recentHomeIDs(ctx context.Context, u *core.User) ([]string, error) {
	if u == nil || u.ID <= 0 {
		return nil, nil
	}
	return reqmemo.Do(ctx, "livetv-home-recent:"+strconv.FormatInt(u.ID, 10), func() ([]string, error) {
		plays, prefix := "stats_plays", ""
		if store.DialectOf(s.o.DB) == store.SQLite {
			// Read only this viewer's last week, whatever the planner knows
			// about the number of channels.
			plays += " INDEXED BY stats_plays_history_user"
			prefix = store.SQLiteOnly
		}
		rows, err := s.o.DB.QueryContext(ctx, prefix+`SELECT channel_id FROM `+plays+`
			WHERE user_id=? AND started>=? AND attempt_ms IS NULL AND channel_id<>''
			AND (pictured=1 OR bytes>0 OR watched_ms>0)
			GROUP BY channel_id ORDER BY MAX(started) DESC,channel_id LIMIT ?`,
			u.ID, s.o.Now().Add(-homeRecentWindow).Unix(), homeChannelLimit)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return nil, err
			}
			ids = append(ids, id)
		}
		return ids, rows.Err()
	})
}

// recentFirst puts the channels u watched last before the Home selection.
// Without a readable history the row keeps the selection's order.
func (s *Service) recentFirst(ctx context.Context, u *core.User, selection []string) []string {
	recent, err := s.recentHomeIDs(ctx, u)
	if err != nil || len(recent) == 0 {
		return selection
	}
	ids := make([]string, 0, len(recent)+len(selection))
	seen := make(map[string]bool, len(recent)+len(selection))
	for _, list := range [][]string{recent, selection} {
		for _, id := range list {
			if !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
	}
	return ids
}

// recentHomeRevision changes with the channels u watched last or their order.
// It is empty without any.
func (s *Service) recentHomeRevision(ctx context.Context, u *core.User) string {
	recent, err := s.recentHomeIDs(ctx, u)
	if err != nil || len(recent) == 0 {
		return ""
	}
	sum := sha256.Sum256([]byte(strings.Join(recent, "\x00")))
	return "-" + hex.EncodeToString(sum[:])
}
