package resolver

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	failedHealthTTL   = 2 * time.Minute
	failedUncachedTTL = 30 * time.Minute
)

// Failed sources are skipped briefly, so retries reach lower-ranked releases
// instead of probing the same DMCA'd articles again. This is not MarkBad: a new
// provider, a repair or a recovered feed can make the source usable later.
func (s *Service) noteFailedHealth(releaseID string) {
	if releaseID == "" {
		return
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failedHealth == nil {
		s.failedHealth = make(map[string]time.Time)
	}
	if len(s.failedHealth) >= 10_000 {
		for id, at := range s.failedHealth {
			if now.Sub(at) >= failedHealthTTL {
				delete(s.failedHealth, id)
			}
		}
		if len(s.failedHealth) >= 10_000 {
			clear(s.failedHealth)
		}
	}
	s.failedHealth[releaseID] = now
}

func (s *Service) recentlyFailedHealth(releaseID string) bool {
	s.mu.RLock()
	at, ok := s.failedHealth[releaseID]
	s.mu.RUnlock()
	return ok && s.now().Sub(at) < failedHealthTTL
}

func uncachedTorrentKeys(rel core.Release) []string {
	var keys []string
	if rel.ID != "" {
		keys = append(keys, rel.ID)
	}
	if h := strings.ToLower(strings.TrimSpace(rel.InfoHash)); h != "" {
		keys = append(keys, "bt:"+h)
	}
	return keys
}

// noteUncachedTorrent remembers a confirmed debrid cache miss briefly so
// repeated Plays with an already-prepared fallback do not re-run provider
// trial adds for the same higher-ranked uncached release on every start.
func (s *Service) noteUncachedTorrent(rel core.Release) {
	if s == nil || protocolOf(rel) != core.ProtocolTorrent || rel.OpensOnDemand() {
		return
	}
	keys := uncachedTorrentKeys(rel)
	if len(keys) == 0 {
		return
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failedUncached == nil {
		s.failedUncached = make(map[string]time.Time)
	}
	if len(s.failedUncached) >= 10_000 {
		for k, at := range s.failedUncached {
			if now.Sub(at) >= failedUncachedTTL {
				delete(s.failedUncached, k)
			}
		}
		if len(s.failedUncached) >= 10_000 {
			clear(s.failedUncached)
		}
	}
	for _, k := range keys {
		s.failedUncached[k] = now
	}
}

func (s *Service) recentlyUncachedTorrent(rel core.Release) bool {
	if s == nil || protocolOf(rel) != core.ProtocolTorrent || rel.OpensOnDemand() {
		return false
	}
	s.cfgMu.RLock()
	hasLocal := s.localCacheHas
	s.cfgMu.RUnlock()
	if hasLocal != nil && rel.ID != "" && hasLocal(rel.ID) {
		return false
	}
	now := s.now()
	s.mu.RLock()
	for _, k := range uncachedTorrentKeys(rel) {
		if at, ok := s.failedUncached[k]; ok && now.Sub(at) < failedUncachedTTL {
			s.mu.RUnlock()
			return true
		}
	}
	s.mu.RUnlock()
	if rel.InfoHash != "" {
		s.route.mu.Lock()
		signals, ok := s.route.signals.(interface{ KnownUncached(string) bool })
		s.route.mu.Unlock()
		if ok && signals.KnownUncached(rel.InfoHash) {
			return true
		}
	}
	return false
}

func titleSourceKeys(titleKey core.RatingKey, rel core.Release) []string {
	if !titleKey.Valid() {
		return nil
	}
	var keys []string
	if rel.ID != "" {
		keys = append(keys, versionSourceKey(titleKey, rel.ID))
	}
	if h := strings.ToLower(strings.TrimSpace(rel.InfoHash)); h != "" {
		keys = appendUniqueKey(keys, versionSourceKey(titleKey, "bt:"+h))
	}
	return keys
}

func (s *Service) recentlyFailedForTitle(titleKey core.RatingKey, rel core.Release) bool {
	if s == nil || !titleKey.Valid() {
		return false
	}
	for _, k := range titleSourceKeys(titleKey, rel) {
		if s.recentlyFailedHealth(k) || s.recentlyFailedGrabKey(k) {
			return true
		}
	}
	return false
}

func init() {
	store.Register("resolver", 2, `
CREATE TABLE resolver_verified (
  release_id TEXT PRIMARY KEY,
  checked_at INTEGER NOT NULL
);`)
	// Version 0 records predate per-volume sampling. Leave them in place and
	// recheck lazily when requested.
	store.Register("resolver", 6, `ALTER TABLE resolver_verified ADD COLUMN sample_version INTEGER NOT NULL DEFAULT 0;`)
}

// checkHealth runs the health checker unless the release passed a check
// within healthTTL. Health checks dominate time-to-playable, and a release
// that was fine an hour ago almost always still is; if it isn't, playback
// fails over mid-stream and MarkBad drops it from the cache.
func (s *Service) checkHealth(ctx context.Context, releaseID string, nzb []byte) (bool, error) {
	ok, _, err := s.checkHealthCached(ctx, releaseID, nzb)
	return ok, err
}

// checkHealthCached is checkHealth that also reports whether the answer
// came from the verified cache rather than a check that just ran.
func (s *Service) checkHealthCached(ctx context.Context, releaseID string, nzb []byte) (ok, cached bool, err error) {
	return s.checkHealthCachedKeys(ctx, releaseID, []string{releaseID}, nzb)
}

func (s *Service) checkHealthCachedKeys(ctx context.Context, releaseID string, verifyKeys []string, nzb []byte) (ok, cached bool, err error) {
	if s.health == nil {
		return true, true, nil
	}
	if len(verifyKeys) == 0 && releaseID != "" {
		verifyKeys = []string{releaseID}
	}
	if s.recentlyVerifiedKeys(ctx, verifyKeys) {
		return true, true, nil
	}
	ok, err = s.runHealthCheck(ctx, releaseID, nzb)
	if ok && err == nil && ctx.Value(speculativeHealthKey{}) == nil {
		s.markVerifiedKeys(ctx, verifyKeys)
		if key := exactPlaybackHealthKey(releaseID, nzb); !slices.Contains(verifyKeys, key) {
			s.markVerified(ctx, key)
		}
	}
	return ok, false, err
}

func exactPlaybackHealthKey(releaseID string, payload []byte) string {
	return fmt.Sprintf("playback-payload:%s:%x", releaseID, sha256.Sum256(payload))
}

type playbackHealthKey struct {
	releaseID string
	payload   [sha256.Size]byte
	pinned    bool
}

// runHealthCheck shares overlapping foreground checks of the exact payload.
// A canceled leading check hands ownership back to a caller still waiting.
func (s *Service) runHealthCheck(ctx context.Context, releaseID string, payload []byte) (bool, error) {
	check := func(ctx context.Context) (bool, error) {
		return core.CheckReleaseHealth(ctx, s.health, releaseID, payload)
	}
	if !playbackSearch(ctx) || releaseID == "" {
		return check(ctx)
	}
	key := playbackHealthKey{releaseID, sha256.Sum256(payload), core.IsOwnerPinnedRelease(ctx, releaseID)}
	return s.healthFlights.Do(ctx, key, check)
}

// VerifyPlaybackResolution admits payloads acquired outside normal ranked
// validation, including optimistic starts and direct failover alternates.
func (s *Service) VerifyPlaybackResolution(ctx context.Context, res *core.Resolution) error {
	if res.HealthVerified || s.health == nil {
		return nil
	}
	id := res.Release.ID
	bad := s.isBadRelease(res.Release) || s.recentlyFailedRelease(res.Release)
	if !core.IsOwnerPinnedRelease(ctx, id) {
		if bad {
			return core.ErrArticleMissing
		}
		if err := s.checkReleaseChoice(ctx, res.Release, res.NZB); err != nil {
			return err
		}
	}
	if bad {
		// A manual retry after a known failure needs a fresh verdict.
		ok, err := s.runHealthCheck(ctx, id, res.NZB)
		if !ok && err == nil {
			err = core.ErrArticleMissing
		}
		return err
	}
	keys := []string{exactPlaybackHealthKey(id, res.NZB)}
	ok, _, err := s.checkHealthCachedKeys(ctx, id, keys, res.NZB)
	if err != nil {
		return err
	}
	if !ok {
		return core.ErrArticleMissing
	}
	return nil
}

// CheckDeferredPlaybackHealth queues a full verdict after a successful
// opening read, using the existing post-start budget and provider priority.
func (s *Service) CheckDeferredPlaybackHealth(res *core.Resolution) {
	if res != nil && res.DeferredPlaybackHealth && !res.HealthVerified {
		s.optimisticCheck(res.Release, res.NZB)
	}
}

// markVerified records a passed health check for the verified cache.
func (s *Service) markVerified(ctx context.Context, releaseID string) {
	if s.healthTTL <= 0 || releaseID == "" {
		return
	}
	now := s.now()
	s.mu.Lock()
	s.boundVerifiedLocked(now)
	s.verified[releaseID] = now
	delete(s.verifiedMiss, releaseID)
	delete(s.failedHealth, releaseID)
	delete(s.failedUncached, releaseID)
	delete(s.failedGrabs, releaseID)
	s.mu.Unlock()
	s.persistBookkeeping(ctx, func(ctx context.Context) {
		if s.db != nil {
			_, _ = s.db.ExecContext(ctx, `INSERT INTO resolver_verified(release_id, checked_at, sample_version) VALUES (?, ?, 1)
			ON CONFLICT(release_id) DO UPDATE SET checked_at=excluded.checked_at, sample_version=excluded.sample_version`, releaseID, now.Unix())
		}
	})
}

func (s *Service) recentlyVerified(ctx context.Context, releaseID string) bool {
	if s.healthTTL <= 0 || releaseID == "" {
		return false
	}
	now := s.now()
	s.mu.RLock()
	at, ok := s.verified[releaseID]
	missed, known := s.verifiedMiss[releaseID]
	s.mu.RUnlock()
	if !ok && known && now.Sub(missed) < verifiedMissTTL && !now.Before(missed) {
		return false
	}
	if !ok && s.db != nil {
		var unix int64
		err := s.db.QueryRowContext(ctx, `SELECT checked_at FROM resolver_verified WHERE release_id=? AND sample_version=1`, releaseID).Scan(&unix)
		switch {
		case err == nil && now.Sub(time.Unix(unix, 0)) < s.healthTTL:
			at, ok = time.Unix(unix, 0), true
			s.mu.Lock()
			s.boundVerifiedLocked(now)
			s.verified[releaseID] = at
			delete(s.verifiedMiss, releaseID)
			s.mu.Unlock()
		case err == nil || errors.Is(err, sql.ErrNoRows):
			// Absent or expired: remember the miss briefly, so ranking
			// many feed releases does not ask the table again per
			// request. markVerified clears it on this node; a check
			// passed on another node is seen once the miss expires.
			s.mu.Lock()
			if ctx.Err() == nil {
				s.cacheVerifiedMissLocked(releaseID, now)
			}
			s.mu.Unlock()
		}
	}
	return ok && now.Sub(at) < s.healthTTL
}

// verifiedMissTTL bounds how long a "not recently verified" answer is
// reused without reading resolver_verified.
const verifiedMissTTL = 2 * time.Minute

// verifiedAmong is recentlyVerified for every release in ids, reading the
// table once per 500 ids instead of once per release: ranking a search with
// hundreds of results must not issue a query for each of them.
func (s *Service) verifiedAmong(ctx context.Context, ids []string) map[string]bool {
	if s.healthTTL <= 0 || len(ids) == 0 {
		return nil
	}
	now := s.now()
	out := make(map[string]bool, len(ids))
	var missing []string
	s.mu.RLock()
	for _, id := range ids {
		if id == "" {
			continue
		}
		if at, ok := s.verified[id]; ok {
			out[id] = now.Sub(at) < s.healthTTL
		} else if missed, known := s.verifiedMiss[id]; known && now.Sub(missed) < verifiedMissTTL && !now.Before(missed) {
			out[id] = false
		} else {
			missing = append(missing, id)
		}
	}
	s.mu.RUnlock()
	if s.db == nil || len(missing) == 0 {
		return out
	}
	slices.Sort(missing)
	missing = slices.Compact(missing)
	found := map[string]time.Time{}
	var read []string
	for start := 0; start < len(missing); start += 500 {
		batch := missing[start:min(start+500, len(missing))]
		args := make([]any, len(batch))
		for i, id := range batch {
			args[i] = id
		}
		rows, err := s.db.QueryContext(ctx, `SELECT release_id, checked_at FROM resolver_verified WHERE sample_version=1 AND release_id IN (`+store.Placeholders(len(batch))+`)`, args...)
		if err != nil {
			continue
		}
		for rows.Next() {
			var id string
			var unix int64
			if err = rows.Scan(&id, &unix); err != nil {
				break
			}
			found[id] = time.Unix(unix, 0)
		}
		closeErr := rows.Close()
		if err == nil && closeErr == nil && rows.Err() == nil {
			read = append(read, batch...)
		}
	}
	s.mu.Lock()
	if len(found) > 0 {
		s.boundVerifiedLocked(now)
	}
	for id, at := range found {
		out[id] = now.Sub(at) < s.healthTTL
		if out[id] {
			s.verified[id] = at
			delete(s.verifiedMiss, id)
		}
	}
	if ctx.Err() != nil {
		read = nil
	}
	for _, id := range read {
		s.cacheVerifiedMissLocked(id, now)
	}
	s.mu.Unlock()
	return out
}

func (s *Service) cacheVerifiedMissLocked(id string, now time.Time) {
	if at, ok := s.verified[id]; ok && now.Sub(at) < s.healthTTL {
		return
	}
	if s.verifiedMiss == nil {
		s.verifiedMiss = map[string]time.Time{}
	}
	boundMap(s.verifiedMiss, maxVerifiedEntries, func(at time.Time) bool { return now.Sub(at) >= verifiedMissTTL })
	s.verifiedMiss[id] = now
}

func (s *Service) forgetVerified(ctx context.Context, releaseID string) {
	if s.invalidated != nil {
		s.invalidated(ctx, releaseID)
	}
	s.mu.Lock()
	delete(s.verified, releaseID)
	s.mu.Unlock()
	if s.db != nil {
		_, _ = s.db.ExecContext(ctx, `DELETE FROM resolver_verified WHERE release_id=?`, releaseID)
	}
}

// boundVerifiedLocked keeps the in-memory verified map below its cap; the
// table remains the source of truth, so evicted entries are re-read on
// demand. Callers hold s.mu.
func (s *Service) boundVerifiedLocked(now time.Time) {
	ttl := s.healthTTL
	boundMap(s.verified, maxVerifiedEntries, func(at time.Time) bool { return ttl <= 0 || now.Sub(at) >= ttl })
}
