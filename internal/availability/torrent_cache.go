package availability

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	const component = "availability_torrent_file_evidence"
	store.RegisterAfter(component, "availability_gate", "catalog_theatrical_evidence")
	// Recheck legacy hash-only evidence for movies still awaiting home release.
	const legacyHit = `protocol='torrent' AND (reason='Cached by a configured debrid provider'
 OR (check_result='verified' AND reason='Source passed a saved check'))`
	migration := func(d store.Dialect) string {
		homeDate := `COALESCE((SELECT MIN(released_ts) FROM catalog_home_release_dates WHERE key=h.key AND kind IN (4,5)),
 CASE WHEN h.theatrical=-1 AND NOT EXISTS (SELECT 1 FROM catalog_home_release_dates WHERE key=h.key) THEN h.earliest_ts ELSE 0 END)`
		awaitingHome := `SELECT h.key FROM catalog_home_release h JOIN catalog_titles t ON t.key=h.key
 WHERE t.type='movie' AND ((h.theatrical=1 AND ` + homeDate + `=0)
 OR ` + homeDate + `>(` + store.ClockMillisSQL(d) + `)/1000)`
		return `
DELETE FROM availability_gate
 WHERE closed=0
 AND rating_key IN (` + awaitingHome + `)
 AND EXISTS (SELECT 1 FROM availability_releases
  WHERE rating_key=availability_gate.rating_key AND source_id=availability_gate.source_id AND ` + legacyHit + `)
 AND NOT EXISTS (SELECT 1 FROM availability_releases
  WHERE rating_key=availability_gate.rating_key AND state='verified' AND NOT (` + legacyHit + `));
UPDATE availability_releases SET state='observed',reason='',verified_at=0,first_verified=0,
 checked_id='',check_at=0,check_result='',check_scope='',next_check=0
 WHERE ` + legacyHit + ` AND rating_key IN (` + awaitingHome + `);
`
	}
	store.Register(component, 1, migration(store.SQLite))
	store.RegisterDialect(component, 1, store.Postgres, migration(store.Postgres))
}

func (s *Service) hasTorrentCacheCheck() bool {
	return s.d.CacheCheckFiles != nil || s.d.CacheCheck != nil
}

func (s *Service) checkTorrentCache(ctx context.Context, hashes []string) (map[string]bool, map[string][][]debrid.File, bool) {
	if s.d.CacheCheckFiles != nil {
		return s.d.CacheCheckFiles(ctx, hashes)
	}
	cached, definitive := s.d.CacheCheck(ctx, hashes)
	return cached, nil, definitive
}

func cachedTorrentRejection(title core.Title, target *core.ReleaseTarget, lists [][]debrid.File, now time.Time) string {
	if len(lists) == 0 {
		home := title.HomeVideoReleased
		if title.Type == core.TypeMovie && (home.After(now) || (home.IsZero() && title.TheatricalReleaseKnown)) {
			return "Could not check which files are in this copy"
		}
		return ""
	}
	if cachedTorrentFilesMatch(lists, target) {
		return ""
	}
	return "This copy has no matching video file"
}

func cachedTorrentFilesMatch(lists [][]debrid.File, target *core.ReleaseTarget) bool {
	if target == nil {
		return false
	}
	for _, files := range lists {
		if file, err := debrid.ChooseFile(files, target); err == nil && file.Path != "" {
			return true
		}
	}
	return false
}
