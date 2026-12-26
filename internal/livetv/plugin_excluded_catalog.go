package livetv

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	// Sealed per-source catalog of excluded-group channels retained only while
	// at least one enabled plugin has the owner's "Include excluded groups"
	// switch enabled for that source. Deleted immediately when unused.
	store.Register("livetv", 45, `CREATE TABLE livetv_excluded_catalog(source_id TEXT PRIMARY KEY, updated_ms BIGINT NOT NULL, data TEXT NOT NULL);`)
}

const (
	excludedCatalogCooldown        = 15 * time.Minute
	excludedCatalogCacheTTL        = 2 * time.Minute
	maxExcludedCatalogCacheEntries = 16
	excludedCatalogFetchTimeout    = 60 * time.Second
)

type cachedExcludedCatalog struct {
	doc       *excludedCatalogDoc
	updatedMS int64
	lastUsed  time.Time
}

type excludedCatalogDoc struct {
	Kind    string                 `json:"kind"` // "xtream" or "m3u"
	Entries []excludedCatalogEntry `json:"entries"`
}

type excludedCatalogEntry struct {
	RefID     string `json:"refId"` // "xt:<streamID>" or "m3u:<hex16>"
	Name      string `json:"name"`
	Group     string `json:"group,omitempty"`
	Number    string `json:"number,omitempty"`
	Logo      string `json:"logo,omitempty"`
	GuideID   string `json:"guideId,omitempty"`
	TvgName   string `json:"tvgName,omitempty"`
	Adult     bool   `json:"adult,omitempty"`
	StreamURL string `json:"streamUrl"`
}

func (s *Service) pluginNeedsExcludedCatalog(ctx context.Context, sourceID string) (bool, error) {
	sourceID = strings.TrimSpace(sourceID)
	if sourceID == "" {
		return false, nil
	}
	r := s.kindRegistry()
	r.mu.RLock()
	fn := r.pluginLiveTVExcludedNeed
	r.mu.RUnlock()
	if fn == nil {
		return false, nil
	}
	return fn(ctx, sourceID)
}

func (s *Service) armExcludedCatalogTimerLocked(now time.Time) {
	if s.excludedCatalogTimer != nil {
		s.excludedCatalogTimer.Stop()
		s.excludedCatalogTimer = nil
	}
	if len(s.excludedCatalogCache) == 0 {
		return
	}
	var soonest time.Duration
	first := true
	for _, entry := range s.excludedCatalogCache {
		rem := excludedCatalogCacheTTL - now.Sub(entry.lastUsed)
		if rem <= 0 {
			rem = 0
		}
		if first || rem < soonest {
			soonest = rem
			first = false
		}
	}
	if soonest <= 0 {
		soonest = time.Millisecond
	}
	s.excludedCatalogTimer = time.AfterFunc(soonest, s.sweepExpiredExcludedCatalogs)
}

func (s *Service) sweepExpiredExcludedCatalogs() {
	now := s.o.Now()
	s.excludedCatalogMu.Lock()
	defer s.excludedCatalogMu.Unlock()
	s.excludedCatalogTimer = nil
	for id, entry := range s.excludedCatalogCache {
		if now.Sub(entry.lastUsed) >= excludedCatalogCacheTTL {
			delete(s.excludedCatalogCache, id)
		}
	}
	s.armExcludedCatalogTimerLocked(now)
}

func (s *Service) invalidateExcludedCatalogCache(sourceID string) {
	sourceID = strings.TrimSpace(sourceID)
	if sourceID == "" {
		return
	}
	s.excludedCatalogMu.Lock()
	delete(s.excludedCatalogCache, sourceID)
	s.armExcludedCatalogTimerLocked(s.o.Now())
	s.excludedCatalogMu.Unlock()
}

func (s *Service) clearExcludedCatalogCache() {
	s.excludedCatalogMu.Lock()
	if s.excludedCatalogTimer != nil {
		s.excludedCatalogTimer.Stop()
		s.excludedCatalogTimer = nil
	}
	s.excludedCatalogCache = nil
	s.excludedCatalogMu.Unlock()
}

func (s *Service) cacheExcludedCatalog(sourceID string, doc *excludedCatalogDoc, updatedMS int64, now time.Time) {
	if sourceID == "" || doc == nil {
		return
	}
	s.excludedCatalogMu.Lock()
	defer s.excludedCatalogMu.Unlock()
	if s.excludedCatalogCache == nil {
		s.excludedCatalogCache = map[string]*cachedExcludedCatalog{}
	}
	for id, entry := range s.excludedCatalogCache {
		if now.Sub(entry.lastUsed) >= excludedCatalogCacheTTL {
			delete(s.excludedCatalogCache, id)
		}
	}
	if _, exists := s.excludedCatalogCache[sourceID]; !exists && len(s.excludedCatalogCache) >= maxExcludedCatalogCacheEntries {
		var oldestID string
		var oldestAt time.Time
		for id, entry := range s.excludedCatalogCache {
			if oldestID == "" || entry.lastUsed.Before(oldestAt) {
				oldestID = id
				oldestAt = entry.lastUsed
			}
		}
		if oldestID != "" {
			delete(s.excludedCatalogCache, oldestID)
		}
	}
	s.excludedCatalogCache[sourceID] = &cachedExcludedCatalog{
		doc:       doc,
		updatedMS: updatedMS,
		lastUsed:  now,
	}
	s.armExcludedCatalogTimerLocked(now)
}

func (s *Service) saveExcludedCatalog(ctx context.Context, sourceID string, doc excludedCatalogDoc) (int64, error) {
	sourceID = strings.TrimSpace(sourceID)
	if sourceID == "" {
		return 0, nil
	}
	slices.SortFunc(doc.Entries, func(a, b excludedCatalogEntry) int {
		return strings.Compare(a.RefID, b.RefID)
	})
	raw, err := json.Marshal(doc)
	if err != nil {
		return 0, fmt.Errorf("livetv: marshal excluded catalog %s: %w", sourceID, err)
	}
	sealed, err := config.SealWith(s.o.Sealer, string(raw), "livetv_excluded_catalog", "data", sourceID)
	if err != nil {
		return 0, fmt.Errorf("livetv: seal excluded catalog %s: %w", sourceID, err)
	}
	updatedMS := s.o.Now().UnixMilli()
	_, err = s.o.DB.ExecContext(ctx,
		`INSERT INTO livetv_excluded_catalog(source_id, updated_ms, data) VALUES(?,?,?)
		 ON CONFLICT(source_id) DO UPDATE SET updated_ms=excluded.updated_ms, data=excluded.data`,
		sourceID, updatedMS, sealed,
	)
	if err != nil {
		return 0, err
	}
	s.invalidateExcludedCatalogCache(sourceID)
	return updatedMS, nil
}

func (s *Service) loadExcludedCatalog(ctx context.Context, sourceID string) (*excludedCatalogDoc, bool, error) {
	sourceID = strings.TrimSpace(sourceID)
	if sourceID == "" {
		return nil, false, nil
	}
	now := s.o.Now()
	s.excludedCatalogMu.Lock()
	for id, entry := range s.excludedCatalogCache {
		if now.Sub(entry.lastUsed) >= excludedCatalogCacheTTL {
			delete(s.excludedCatalogCache, id)
		}
	}
	cached := s.excludedCatalogCache[sourceID]
	s.armExcludedCatalogTimerLocked(now)
	s.excludedCatalogMu.Unlock()

	if cached != nil {
		var dbUpdatedMS int64
		err := s.o.DB.QueryRowContext(ctx, `SELECT updated_ms FROM livetv_excluded_catalog WHERE source_id=?`, sourceID).Scan(&dbUpdatedMS)
		if errors.Is(err, sql.ErrNoRows) {
			s.invalidateExcludedCatalogCache(sourceID)
			return nil, false, nil
		}
		if err != nil {
			return nil, false, err
		}
		if dbUpdatedMS == cached.updatedMS {
			touch := s.o.Now()
			s.excludedCatalogMu.Lock()
			if cur := s.excludedCatalogCache[sourceID]; cur == cached {
				cur.lastUsed = touch
				s.armExcludedCatalogTimerLocked(touch)
			}
			s.excludedCatalogMu.Unlock()
			return cached.doc, true, nil
		}
	}

	var updatedMS int64
	var stored string
	err := s.o.DB.QueryRowContext(ctx, `SELECT updated_ms, data FROM livetv_excluded_catalog WHERE source_id=?`, sourceID).Scan(&updatedMS, &stored)
	if errors.Is(err, sql.ErrNoRows) {
		s.invalidateExcludedCatalogCache(sourceID)
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	plain, _, err := config.OpenWith(s.o.Sealer, stored, "livetv_excluded_catalog", "data", sourceID)
	if err != nil {
		return nil, false, fmt.Errorf("livetv: open excluded catalog %s: %w", sourceID, err)
	}
	var doc excludedCatalogDoc
	if err := json.Unmarshal([]byte(plain), &doc); err != nil {
		return nil, false, fmt.Errorf("livetv: decode excluded catalog %s: %w", sourceID, err)
	}
	s.cacheExcludedCatalog(sourceID, &doc, updatedMS, s.o.Now())
	return &doc, true, nil
}

func (s *Service) deleteExcludedCatalog(ctx context.Context, sourceID string) error {
	sourceID = strings.TrimSpace(sourceID)
	if sourceID == "" {
		return nil
	}
	s.clearExcludedCatalogCooldown(sourceID)
	s.invalidateExcludedCatalogCache(sourceID)
	_, err := s.o.DB.ExecContext(ctx, `DELETE FROM livetv_excluded_catalog WHERE source_id=?`, sourceID)
	return err
}

func (s *Service) clearExcludedCatalogCooldown(sourceID string) {
	s.excludedFetchMu.Lock()
	delete(s.excludedFetchCooldown, sourceID)
	s.excludedFetchMu.Unlock()
}

// PrunePluginExcludedCatalogs deletes sealed excluded-group catalogs for any
// source that no enabled plugin currently has excluded-group access granted to.
// Read errors are returned and never treated as "not needed".
func (s *Service) PrunePluginExcludedCatalogs(ctx context.Context) error {
	rows, err := s.o.DB.QueryContext(ctx, `SELECT source_id FROM livetv_excluded_catalog`)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	var firstErr error
	for _, id := range ids {
		needed, err := s.pluginNeedsExcludedCatalog(ctx, id)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if needed {
			continue
		}
		if err := s.deleteExcludedCatalog(ctx, id); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func excludedChannelStreamURL(c Channel) string {
	for _, st := range c.StreamSources {
		if st.Enabled && validHTTP(st.URL) {
			return strings.TrimSpace(st.URL)
		}
	}
	if validHTTP(c.StreamURL) {
		return strings.TrimSpace(c.StreamURL)
	}
	return ""
}

func m3uExcludedRefKey(guideID, name, group string) string {
	norm := func(v string) string {
		return strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(v))), " ")
	}
	return norm(guideID) + "\x00" + norm(name) + "\x00" + norm(group)
}

func buildExcludedCatalogDoc(kind string, dropped []Channel) excludedCatalogDoc {
	doc := excludedCatalogDoc{Kind: kind}
	switch kind {
	case "xtream":
		seen := make(map[string]bool, len(dropped))
		for _, c := range dropped {
			rawURL := excludedChannelStreamURL(c)
			if rawURL == "" {
				continue
			}
			sid := streamIDOf(rawURL)
			if sid == "" || seen[sid] {
				continue
			}
			seen[sid] = true
			doc.Entries = append(doc.Entries, excludedCatalogEntry{
				RefID:     "xt:" + sid,
				Name:      c.Name,
				Group:     c.Group,
				Number:    c.Number,
				Logo:      c.Logo,
				GuideID:   c.GuideID,
				TvgName:   c.TvgName,
				Adult:     c.ProviderAdult || c.adult || adultGroupName.MatchString(c.Group) || adultGroupName.MatchString(c.Name),
				StreamURL: rawURL,
			})
		}
	case "m3u":
		counts := make(map[string]int, len(dropped))
		type candidate struct {
			c      Channel
			rawURL string
			key    string
		}
		cands := make([]candidate, 0, len(dropped))
		for _, c := range dropped {
			rawURL := excludedChannelStreamURL(c)
			if rawURL == "" {
				continue
			}
			key := m3uExcludedRefKey(c.GuideID, c.Name, c.Group)
			counts[key]++
			cands = append(cands, candidate{c: c, rawURL: rawURL, key: key})
		}
		for _, cand := range cands {
			// Omit ambiguous duplicates rather than risk opening the wrong stream.
			if counts[cand.key] != 1 {
				continue
			}
			h := sha256.Sum256([]byte(cand.key))
			refID := "m3u:" + hex.EncodeToString(h[:8])
			doc.Entries = append(doc.Entries, excludedCatalogEntry{
				RefID:     refID,
				Name:      cand.c.Name,
				Group:     cand.c.Group,
				Number:    cand.c.Number,
				Logo:      cand.c.Logo,
				GuideID:   cand.c.GuideID,
				TvgName:   cand.c.TvgName,
				Adult:     cand.c.ProviderAdult || cand.c.adult || adultGroupName.MatchString(cand.c.Group) || adultGroupName.MatchString(cand.c.Name),
				StreamURL: cand.rawURL,
			})
		}
	}
	sort.Slice(doc.Entries, func(i, j int) bool {
		return doc.Entries[i].RefID < doc.Entries[j].RefID
	})
	return doc
}

func findExcludedEntry(doc excludedCatalogDoc, refID string) (excludedCatalogEntry, bool) {
	i := sort.Search(len(doc.Entries), func(i int) bool {
		return doc.Entries[i].RefID >= refID
	})
	if i < len(doc.Entries) && doc.Entries[i].RefID == refID {
		return doc.Entries[i], true
	}
	return excludedCatalogEntry{}, false
}

func excludedEntryIsAdult(entry excludedCatalogEntry, e authEntry) bool {
	if entry.Adult || adultGroupName.MatchString(entry.Group) || adultGroupName.MatchString(entry.Name) {
		return true
	}
	if len(e.adultGroups) == 0 {
		return false
	}
	return e.adultGroups[normGroup(entry.Group)]
}

func excludedEntryIsAdultForSource(entry excludedCatalogEntry, src Source) bool {
	if entry.Adult || adultGroupName.MatchString(entry.Group) || adultGroupName.MatchString(entry.Name) {
		return true
	}
	key := normGroup(entry.Group)
	if key == "" {
		return false
	}
	for _, g := range src.Groups {
		if g.Adult && normGroup(g.Name) == key {
			return true
		}
	}
	return false
}

func (s *Service) excludedFetchCoolingDown(sourceID string, now time.Time) bool {
	s.excludedFetchMu.Lock()
	defer s.excludedFetchMu.Unlock()
	last, ok := s.excludedFetchCooldown[sourceID]
	return ok && now.Sub(last) < excludedCatalogCooldown
}

func (s *Service) markExcludedFetchAttempt(sourceID string, now time.Time) {
	s.excludedFetchMu.Lock()
	if s.excludedFetchCooldown == nil {
		s.excludedFetchCooldown = map[string]time.Time{}
	}
	s.excludedFetchCooldown[sourceID] = now
	s.excludedFetchMu.Unlock()
}

// refreshExcludedCatalogOnDemand performs at most one provider lineup fetch per
// 15-minute cooldown window per source (including on errors and misses), never
// touching livetv_channels or fetching the XMLTV guide. The shared fetch runs
// under a detached bounded context so cancelling the first caller does not fail
// waiting callers or prematurely consume the cooldown window.
func (s *Service) refreshExcludedCatalogOnDemand(ctx context.Context, sourceID string) (*excludedCatalogDoc, bool, error) {
	sourceID = strings.TrimSpace(sourceID)
	if sourceID == "" {
		return nil, false, nil
	}
	type result struct {
		doc    *excludedCatalogDoc
		loaded bool
	}
	// Always go through DoChan before checking cooldown so callers arriving
	// while an attempt is already in flight join it instead of exiting early
	// once markExcludedFetchAttempt has run.
	ch := s.excludedFetchGroup.DoChan(sourceID, func() (any, error) {
		now := s.o.Now()
		if s.excludedFetchCoolingDown(sourceID, now) {
			return result{}, nil
		}
		// Record the attempt before hitting the provider so failures and
		// missing entries share the same 15-minute cooldown.
		s.markExcludedFetchAttempt(sourceID, now)

		baseCtx := s.serviceContext()
		if baseCtx == nil {
			baseCtx = context.Background()
		}
		fetchCtx, cancel := context.WithTimeout(baseCtx, excludedCatalogFetchTimeout)
		defer cancel()

		src, err := s.storedSourceByID(fetchCtx, sourceID)
		if err != nil {
			return result{}, err
		}
		kind, ok := isGrantableIPTVSource(s, src)
		if !ok {
			return result{}, nil
		}
		var cs []Channel
		switch kind {
		case "xtream":
			if src.Auth == nil || src.Auth.Type != "xtream" {
				return result{}, nil
			}
			x := newXtreamAPI(s, src.Auth)
			acct, _, err := x.account(fetchCtx, now)
			if err != nil {
				return result{}, err
			}
			var cats []xtreamCategory
			if err := x.get(fetchCtx, "get_live_categories", &cats); err != nil {
				return result{}, err
			}
			var streams []xtreamStream
			if err := x.get(fetchCtx, "get_live_streams", &streams); err != nil {
				return result{}, err
			}
			cs = xtreamChannels(src.ID, x.base, src.Auth, xtreamOutput(src.Auth.Output, acct.Formats), cats, streams, nil)
		case "m3u":
			playlist := src.Playlist
			var playlistBase *url.URL
			if src.PlaylistURL != "" {
				playlist, playlistBase, err = s.readURLWith(fetchCtx, src.PlaylistURL, maxPlaylistBytes, src.Auth.header(), "playlist")
				if err != nil {
					return result{}, err
				}
			}
			if strings.TrimSpace(playlist) == "" {
				return result{}, nil
			}
			cs, _, err = parseM3U(strings.NewReader(playlist), src.ID)
			if err != nil {
				return result{}, err
			}
			for i := range cs {
				cs[i].Logo = resolveFeedArtwork(playlistBase, cs[i].Logo)
			}
		default:
			return result{}, nil
		}
		known := map[string]bool{}
		for _, g := range src.Groups {
			known[normGroup(g.Name)] = true
		}
		_, drop := computeExcludedGroups(&src, cs, known)
		var dropped []Channel
		if len(drop) > 0 {
			for _, c := range cs {
				if drop[normGroup(c.Group)] {
					dropped = append(dropped, c)
				}
			}
		}
		doc := buildExcludedCatalogDoc(kind, dropped)
		needed, err := s.pluginNeedsExcludedCatalog(fetchCtx, sourceID)
		if err != nil {
			return result{}, err
		}
		if !needed {
			return result{}, nil
		}
		updatedMS, err := s.saveExcludedCatalog(fetchCtx, sourceID, doc)
		if err != nil {
			return result{}, err
		}
		s.cacheExcludedCatalog(sourceID, &doc, updatedMS, s.o.Now())
		return result{doc: &doc, loaded: true}, nil
	})
	select {
	case res := <-ch:
		if res.Err != nil {
			return nil, false, res.Err
		}
		r := res.Val.(result)
		return r.doc, r.loaded, nil
	case <-ctx.Done():
		return nil, false, ctx.Err()
	}
}
