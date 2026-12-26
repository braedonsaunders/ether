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

const excludedCatalogCooldown = 15 * time.Minute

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

func (s *Service) pluginNeedsExcludedCatalog(ctx context.Context, sourceID string) bool {
	sourceID = strings.TrimSpace(sourceID)
	if sourceID == "" {
		return false
	}
	r := s.kindRegistry()
	r.mu.RLock()
	fn := r.pluginLiveTVExcludedNeed
	r.mu.RUnlock()
	if fn == nil {
		return false
	}
	return fn(ctx, sourceID)
}

func (s *Service) saveExcludedCatalog(ctx context.Context, sourceID string, doc excludedCatalogDoc) error {
	sourceID = strings.TrimSpace(sourceID)
	if sourceID == "" {
		return nil
	}
	slices.SortFunc(doc.Entries, func(a, b excludedCatalogEntry) int {
		return strings.Compare(a.RefID, b.RefID)
	})
	raw, err := json.Marshal(doc)
	if err != nil {
		return fmt.Errorf("livetv: marshal excluded catalog %s: %w", sourceID, err)
	}
	sealed, err := config.SealWith(s.o.Sealer, string(raw), "livetv_excluded_catalog", "data", sourceID)
	if err != nil {
		return fmt.Errorf("livetv: seal excluded catalog %s: %w", sourceID, err)
	}
	_, err = s.o.DB.ExecContext(ctx,
		`INSERT INTO livetv_excluded_catalog(source_id, updated_ms, data) VALUES(?,?,?)
		 ON CONFLICT(source_id) DO UPDATE SET updated_ms=excluded.updated_ms, data=excluded.data`,
		sourceID, s.o.Now().UnixMilli(), sealed,
	)
	return err
}

func (s *Service) loadExcludedCatalog(ctx context.Context, sourceID string) (excludedCatalogDoc, bool, error) {
	sourceID = strings.TrimSpace(sourceID)
	if sourceID == "" {
		return excludedCatalogDoc{}, false, nil
	}
	var stored string
	err := s.o.DB.QueryRowContext(ctx, `SELECT data FROM livetv_excluded_catalog WHERE source_id=?`, sourceID).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		return excludedCatalogDoc{}, false, nil
	}
	if err != nil {
		return excludedCatalogDoc{}, false, err
	}
	plain, _, err := config.OpenWith(s.o.Sealer, stored, "livetv_excluded_catalog", "data", sourceID)
	if err != nil {
		return excludedCatalogDoc{}, false, fmt.Errorf("livetv: open excluded catalog %s: %w", sourceID, err)
	}
	var doc excludedCatalogDoc
	if err := json.Unmarshal([]byte(plain), &doc); err != nil {
		return excludedCatalogDoc{}, false, fmt.Errorf("livetv: decode excluded catalog %s: %w", sourceID, err)
	}
	return doc, true, nil
}

func (s *Service) deleteExcludedCatalog(ctx context.Context, sourceID string) error {
	sourceID = strings.TrimSpace(sourceID)
	if sourceID == "" {
		return nil
	}
	s.clearExcludedCatalogCooldown(sourceID)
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
		if s.pluginNeedsExcludedCatalog(ctx, id) {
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
// touching livetv_channels or fetching the XMLTV guide.
func (s *Service) refreshExcludedCatalogOnDemand(ctx context.Context, sourceID string) (excludedCatalogDoc, bool, error) {
	sourceID = strings.TrimSpace(sourceID)
	if sourceID == "" {
		return excludedCatalogDoc{}, false, nil
	}
	if s.excludedFetchCoolingDown(sourceID, s.o.Now()) {
		return excludedCatalogDoc{}, false, nil
	}
	type result struct {
		doc    excludedCatalogDoc
		loaded bool
	}
	v, err, _ := s.excludedFetchGroup.Do(sourceID, func() (any, error) {
		now := s.o.Now()
		if s.excludedFetchCoolingDown(sourceID, now) {
			return result{}, nil
		}
		// Record the attempt before hitting the provider so failures and
		// missing entries share the same 15-minute cooldown.
		s.markExcludedFetchAttempt(sourceID, now)

		src, err := s.storedSourceByID(ctx, sourceID)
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
			acct, _, err := x.account(ctx, now)
			if err != nil {
				return result{}, err
			}
			var cats []xtreamCategory
			if err := x.get(ctx, "get_live_categories", &cats); err != nil {
				return result{}, err
			}
			var streams []xtreamStream
			if err := x.get(ctx, "get_live_streams", &streams); err != nil {
				return result{}, err
			}
			cs = xtreamChannels(src.ID, x.base, src.Auth, xtreamOutput(src.Auth.Output, acct.Formats), cats, streams, nil)
		case "m3u":
			playlist := src.Playlist
			var playlistBase *url.URL
			if src.PlaylistURL != "" {
				playlist, playlistBase, err = s.readURLWith(ctx, src.PlaylistURL, maxPlaylistBytes, src.Auth.header(), "playlist")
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
		if !s.pluginNeedsExcludedCatalog(ctx, sourceID) {
			return result{}, nil
		}
		if err := s.saveExcludedCatalog(ctx, sourceID, doc); err != nil {
			return result{}, err
		}
		return result{doc: doc, loaded: true}, nil
	})
	if err != nil {
		return excludedCatalogDoc{}, false, err
	}
	res := v.(result)
	return res.doc, res.loaded, nil
}
