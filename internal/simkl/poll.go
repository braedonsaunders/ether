package simkl

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/braedonsaunders/ether/internal/rowset"
)

// At most 24 activity checks per viewer per day, out of the 500 requests
// shared by a free Simkl account's AUTH V2 integrations.
const importInterval = time.Hour

// RunImports checks for due viewers while the caller holds cluster leadership.
// The minute ticker discovers newly connected viewers and expired backoffs.
func RunImports(ctx context.Context, service func() Service, enabled func() bool, log *slog.Logger) {
	if log == nil {
		log = slog.Default()
	}
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if enabled() {
			pollImports(ctx, service(), enabled, log, time.Now())
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func pollImports(ctx context.Context, s Service, enabled func() bool, log *slog.Logger, now time.Time) {
	users, err := s.dueImports(ctx, now)
	if err != nil {
		if ctx.Err() == nil {
			log.Warn("simkl: import scan failed", "err", err)
		}
		return
	}
	for _, user := range users {
		if ctx.Err() != nil || !enabled() {
			return
		}
		if _, err := s.sync(ctx, user, true); err != nil && !errors.Is(err, ErrBusy) && ctx.Err() == nil {
			log.Warn("simkl: import failed", "viewer", user, "err", err)
		}
	}
}

func (s Service) dueImports(ctx context.Context, now time.Time) ([]int64, error) {
	ms := now.UnixMilli()
	return rowset.Values[int64](s.Tokens.DB.QueryContext(ctx, `SELECT user_id FROM simkl_tokens WHERE client_id=? AND next_import<=? AND backoff_until<=? AND lease_until<? AND last_warning<>'auth_revoked' ORDER BY next_import,user_id`, s.Auth.ClientID, ms, ms, ms))
}
