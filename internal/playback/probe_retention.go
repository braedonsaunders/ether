package playback

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.RegisterAfter("playback_probe_retention", "playback_probe")
	store.Register("playback_probe_retention", 1,
		`CREATE INDEX playback_probe_updated ON playback_probe(updated_at);`)
}

// PruneProbeCache drops old derived facts. Resume selections and their
// payloads have independent lifetimes and can recreate these rows.
func (m *Manager) PruneProbeCache(ctx context.Context) (int64, error) {
	if m.deps.DB == nil {
		return 0, nil
	}
	cutoff := m.now().Add(-90 * 24 * time.Hour).UnixMilli()
	var total int64
	for _, query := range []string{
		`DELETE FROM release_probes WHERE content_key IN (
			SELECT content_key FROM release_probes WHERE updated_at<? ORDER BY updated_at LIMIT ?)`,
		`DELETE FROM release_indexes WHERE content_key IN (
			SELECT content_key FROM release_indexes WHERE updated_at<? ORDER BY updated_at LIMIT ?)`,
		`DELETE FROM playback_probe WHERE (user_id,rating_key,release_id) IN (
			SELECT user_id,rating_key,release_id FROM playback_probe WHERE updated_at<? ORDER BY updated_at LIMIT ?)`,
	} {
		n, err := store.PruneBatched(ctx, m.deps.DB, query, cutoff)
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, nil
}
