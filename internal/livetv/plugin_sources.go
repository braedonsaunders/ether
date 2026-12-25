package livetv

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	const sqliteDDL = `CREATE TABLE livetv_source_catalog (source_id TEXT PRIMARY KEY, updated_ms BIGINT NOT NULL, data BLOB NOT NULL);`
	const postgresDDL = `CREATE TABLE livetv_source_catalog (source_id TEXT PRIMARY KEY, updated_ms BIGINT NOT NULL, data BYTEA NOT NULL);`
	store.Register("livetv", 45, sqliteDDL)
	store.RegisterDialect("livetv", 45, store.Postgres, postgresDDL)
}

// LiveTVRefScheme is the opaque URL scheme emitted to plugins granted
// permissions.livetv: "read". Raw provider URLs and credentials never leave
// Ether; playback resolves the reference back through the owning source.
const LiveTVRefScheme = "livetv-ref"

const (
	// minPluginCatalogRefresh clamps on-demand provider catalog fetches
	// triggered by includeExcluded plugin reads so plugins cannot hammer an
	// IPTV provider.
	minPluginCatalogRefresh = 15 * time.Minute
	maxPluginCatalogBytes   = 64 << 20
)

// PluginSourceGroup is one sanitized provider group on a grantable IPTV source.
type PluginSourceGroup struct {
	Name     string `json:"name"`
	Channels int    `json:"channels"`
	Adult    bool   `json:"adult,omitempty"`
	Excluded bool   `json:"excluded,omitempty"`
}

// PluginSourceInfo is a credential-free IPTV source summary for plugins.
type PluginSourceInfo struct {
	ID           string              `json:"id"`
	Name         string              `json:"name"`
	Kind         string              `json:"kind"`
	Priority     int                 `json:"priority,omitempty"`
	ChannelCount int                 `json:"channelCount"`
	Groups       []PluginSourceGroup `json:"groups,omitempty"`
	UpdatedAt    string              `json:"updatedAt,omitempty"`
}

// PluginChannelsOptions filters channels returned by PluginSourceChannels.
type PluginChannelsOptions struct {
	Groups          []string `json:"groups,omitempty"`
	IncludeExcluded bool     `json:"includeExcluded,omitempty"`
	IncludeDisabled bool     `json:"includeDisabled,omitempty"`
	IncludeAdult    bool     `json:"includeAdult,omitempty"`
	MaxAgeSec       int      `json:"maxAgeSec,omitempty"`
}

// PluginChannelInfo is a credential-free IPTV channel with an opaque StreamRef.
type PluginChannelInfo struct {
	ID        string `json:"id"`
	SourceID  string `json:"sourceId"`
	Name      string `json:"name"`
	Group     string `json:"group,omitempty"`
	Number    string `json:"number,omitempty"`
	Logo      string `json:"logo,omitempty"`
	GuideID   string `json:"guideId,omitempty"`
	TvgName   string `json:"tvgName,omitempty"`
	Adult     bool   `json:"adult,omitempty"`
	Excluded  bool   `json:"excluded,omitempty"`
	Enabled   bool   `json:"enabled"`
	StreamRef string `json:"streamRef"`
}

type sourceCatalogSnapshot struct {
	UpdatedAt time.Time      `json:"updatedAt"`
	Entries   []catalogEntry `json:"entries"`
}

type catalogEntry struct {
	EntryID   string            `json:"entryId"`
	ChannelID string            `json:"channelId,omitempty"`
	StreamID  string            `json:"streamId,omitempty"`
	Name      string            `json:"name"`
	Group     string            `json:"group,omitempty"`
	Number    string            `json:"number,omitempty"`
	Logo      string            `json:"logo,omitempty"`
	GuideID   string            `json:"guideId,omitempty"`
	TvgName   string            `json:"tvgName,omitempty"`
	URL       string            `json:"url"`
	Headers   map[string]string `json:"headers,omitempty"`
	Adult     bool              `json:"adult,omitempty"`
	Excluded  bool              `json:"excluded,omitempty"`
}

// FormatLiveTVRefURL builds an opaque livetv-ref://<sourceId>/<entryId> URI.
func FormatLiveTVRefURL(sourceID, entryID string) string {
	return LiveTVRefScheme + "://" + url.PathEscape(strings.TrimSpace(sourceID)) + "/" + url.PathEscape(strings.TrimSpace(entryID))
}

// ParseLiveTVRefURL strictly parses a livetv-ref://<sourceId>/<entryId> URI.
// Rejects userinfo, query strings, fragments, unexpected prefixes, and empty parts.
func ParseLiveTVRefURL(raw string) (sourceID, entryID string, ok bool) {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, LiveTVRefScheme+"://") {
		return "", "", false
	}
	u, err := url.Parse(trimmed)
	if err != nil || !strings.EqualFold(u.Scheme, LiveTVRefScheme) || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", "", false
	}
	host := u.Host
	if host == "" {
		return "", "", false
	}
	path := strings.TrimPrefix(u.EscapedPath(), "/")
	if path == "" || strings.Contains(path, "/") {
		return "", "", false
	}
	sid, err := url.PathUnescape(host)
	if err != nil || strings.TrimSpace(sid) == "" || strings.ContainsAny(sid, "/\\") {
		return "", "", false
	}
	eid, err := url.PathUnescape(path)
	if err != nil || strings.TrimSpace(eid) == "" || strings.ContainsAny(eid, "/\\") {
		return "", "", false
	}
	if !validLiveTVRefEntryID(eid) {
		return "", "", false
	}
	return sid, eid, true
}

func validLiveTVRefEntryID(eid string) bool {
	switch {
	case strings.HasPrefix(eid, "ch:"):
		return len(eid) > 3
	case strings.HasPrefix(eid, "xt:"):
		return isAllASCIIDigits(eid[3:])
	case strings.HasPrefix(eid, "m3u:"):
		return len(eid) > 4
	default:
		return false
	}
}

func isLiveTVRefStreamURL(raw string) bool {
	_, _, ok := ParseLiveTVRefURL(raw)
	return ok
}

// isGrantableIPTVSource permits only enabled, non-plugin, channel-bearing
// IPTV sources (xtream or m3u). Prevents plugin recursion and blocks disabled
// or guide-only/virtual sources.
func isGrantableIPTVSource(s *Service, src Source) (string, bool) {
	if src.Disabled || sourcePluginID(src) != "" || src.Kind == legacyStremioKind || src.Kind == "plex" {
		return "", false
	}
	if src.Auth != nil && src.Auth.Type == "xtream" {
		return "xtream", true
	}
	kind := s.SourceKindOf(src)
	if kind == "xtream" || kind == "m3u" {
		return kind, true
	}
	if src.HasPlaylist && strings.TrimSpace(src.Kind) == "" {
		return "m3u", true
	}
	return "", false
}

// PluginSources returns sanitized summaries for the requested grantable IPTV
// sources, preserving the caller's sourceIDs order.
func (s *Service) PluginSources(ctx context.Context, sourceIDs []string) ([]PluginSourceInfo, error) {
	if len(sourceIDs) == 0 {
		return []PluginSourceInfo{}, nil
	}
	all, err := s.Sources(ctx)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]Source, len(all))
	for _, src := range all {
		byID[src.ID] = src
	}
	out := make([]PluginSourceInfo, 0, len(sourceIDs))
	seen := make(map[string]bool, len(sourceIDs))
	for _, rawID := range sourceIDs {
		id := strings.TrimSpace(rawID)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		src, ok := byID[id]
		if !ok {
			continue
		}
		kind, grantable := isGrantableIPTVSource(s, src)
		if !grantable {
			continue
		}
		groups := make([]PluginSourceGroup, 0, len(src.Groups))
		for _, g := range src.Groups {
			groups = append(groups, PluginSourceGroup{
				Name:     g.Name,
				Channels: g.Channels,
				Adult:    g.Adult,
				Excluded: g.Excluded,
			})
		}
		updated := ""
		if !src.UpdatedAt.IsZero() {
			updated = src.UpdatedAt.UTC().Format(time.RFC3339)
		}
		out = append(out, PluginSourceInfo{
			ID:           src.ID,
			Name:         src.Name,
			Kind:         kind,
			Priority:     src.Priority,
			ChannelCount: src.ChannelCount,
			Groups:       groups,
			UpdatedAt:    updated,
		})
	}
	return out, nil
}

// PluginSourceChannels returns sanitized channel metadata and opaque
// livetv-ref:// stream references for one grantable IPTV source.
func (s *Service) PluginSourceChannels(ctx context.Context, sourceID string, opts PluginChannelsOptions) ([]PluginChannelInfo, error) {
	sourceID = strings.TrimSpace(sourceID)
	src, err := s.storedSourceByID(ctx, sourceID)
	if err != nil {
		return nil, err
	}
	if _, ok := isGrantableIPTVSource(s, src); !ok {
		return nil, core.ErrNotAvailable
	}

	groupFilter := make(map[string]bool, len(opts.Groups))
	for _, g := range opts.Groups {
		if norm := normGroup(g); norm != "" {
			groupFilter[norm] = true
		}
	}
	matchesGroup := func(name string) bool {
		if len(groupFilter) == 0 {
			return true
		}
		return groupFilter[normGroup(name)]
	}
	allowsAdult := func(adult bool, group string) bool {
		if !adult || opts.IncludeAdult {
			return true
		}
		// Explicitly naming an adult group in Groups opts into it.
		return len(groupFilter) > 0 && groupFilter[normGroup(group)]
	}

	stored, err := s.SourceChannels(ctx, sourceID)
	if err != nil {
		return nil, err
	}

	if !opts.IncludeExcluded {
		out := make([]PluginChannelInfo, 0, len(stored))
		for _, ch := range stored {
			if !ch.Enabled && !opts.IncludeDisabled {
				continue
			}
			if !matchesGroup(ch.Group) || !allowsAdult(ch.ProviderAdult, ch.Group) {
				continue
			}
			out = append(out, PluginChannelInfo{
				ID:        ch.ID,
				SourceID:  sourceID,
				Name:      ch.Name,
				Group:     ch.Group,
				Number:    ch.Number,
				Logo:      ch.Logo,
				GuideID:   ch.GuideID,
				TvgName:   ch.TvgName,
				Adult:     ch.ProviderAdult,
				Excluded:  false,
				Enabled:   ch.Enabled,
				StreamRef: FormatLiveTVRefURL(sourceID, "ch:"+ch.ID),
			})
		}
		return out, nil
	}

	snap := s.loadSourceCatalogForPlugin(ctx, src, opts.MaxAgeSec)
	if snap == nil || len(snap.Entries) == 0 {
		// Fall back to stored channels if catalog snapshot is unavailable.
		optsNoExcl := opts
		optsNoExcl.IncludeExcluded = false
		return s.PluginSourceChannels(ctx, sourceID, optsNoExcl)
	}

	storedByID := make(map[string]Channel, len(stored))
	for _, ch := range stored {
		storedByID[ch.ID] = ch
	}

	out := make([]PluginChannelInfo, 0, len(snap.Entries))
	for _, entry := range snap.Entries {
		ch, isStored := storedByID[entry.ChannelID]
		enabled := true
		chID := entry.ChannelID
		if chID == "" {
			chID = stableID(sourceID, "cat", entry.EntryID)
		}
		refEntry := entry.EntryID
		if isStored {
			enabled = ch.Enabled
			chID = ch.ID
			refEntry = "ch:" + ch.ID
		}
		if !enabled && !opts.IncludeDisabled {
			continue
		}
		group := entry.Group
		name := entry.Name
		number := entry.Number
		logo := entry.Logo
		guideID := entry.GuideID
		tvgName := entry.TvgName
		adult := entry.Adult
		if isStored {
			if ch.Group != "" {
				group = ch.Group
			}
			if ch.Name != "" {
				name = ch.Name
			}
			if ch.Number != "" {
				number = ch.Number
			}
			if ch.Logo != "" {
				logo = ch.Logo
			}
			if ch.GuideID != "" {
				guideID = ch.GuideID
			}
			if ch.TvgName != "" {
				tvgName = ch.TvgName
			}
			adult = ch.ProviderAdult
		}
		if !matchesGroup(group) || !allowsAdult(adult, group) {
			continue
		}
		out = append(out, PluginChannelInfo{
			ID:        chID,
			SourceID:  sourceID,
			Name:      name,
			Group:     group,
			Number:    number,
			Logo:      logo,
			GuideID:   guideID,
			TvgName:   tvgName,
			Adult:     adult,
			Excluded:  !isStored && entry.Excluded,
			Enabled:   enabled,
			StreamRef: FormatLiveTVRefURL(sourceID, refEntry),
		})
	}
	return out, nil
}

func (s *Service) loadSourceCatalogForPlugin(ctx context.Context, src Source, maxAgeSec int) *sourceCatalogSnapshot {
	snap, _ := s.loadSourceCatalog(ctx, src.ID)
	needRefresh := snap == nil
	if !needRefresh && maxAgeSec > 0 {
		maxAge := time.Duration(maxAgeSec) * time.Second
		if maxAge < minPluginCatalogRefresh {
			maxAge = minPluginCatalogRefresh
		}
		if s.o.Now().Sub(snap.UpdatedAt) >= maxAge {
			needRefresh = true
		}
	}
	if !needRefresh {
		return snap
	}
	val, err, _ := s.pluginCatalogFlight.Do(src.ID, func() (any, error) {
		if latest, lerr := s.loadSourceCatalog(ctx, src.ID); lerr == nil && latest != nil {
			if maxAgeSec <= 0 {
				return latest, nil
			}
			maxAge := time.Duration(maxAgeSec) * time.Second
			if maxAge < minPluginCatalogRefresh {
				maxAge = minPluginCatalogRefresh
			}
			if s.o.Now().Sub(latest.UpdatedAt) < maxAge {
				return latest, nil
			}
		}
		fresh, rerr := s.refreshSourceCatalogOnly(ctx, src)
		if rerr != nil {
			return nil, rerr
		}
		return fresh, nil
	})
	if err == nil {
		if fresh, ok := val.(*sourceCatalogSnapshot); ok && fresh != nil {
			return fresh
		}
	}
	// Fall back to the stale snapshot on transient provider failure.
	return snap
}

func (s *Service) refreshSourceCatalogOnly(ctx context.Context, src Source) (*sourceCatalogSnapshot, error) {
	kind, ok := isGrantableIPTVSource(s, src)
	if !ok {
		return nil, core.ErrNotAvailable
	}
	var full []Channel
	var err error
	if kind == "xtream" {
		if src.Auth == nil || src.Auth.Type != "xtream" {
			return nil, core.ErrNotAvailable
		}
		x := newXtreamAPI(s, src.Auth)
		acct, _, aerr := x.account(ctx, s.o.Now())
		if aerr != nil {
			return nil, aerr
		}
		var cats []xtreamCategory
		if err = x.get(ctx, "get_live_categories", &cats); err != nil {
			return nil, err
		}
		var streams []xtreamStream
		if err = x.get(ctx, "get_live_streams", &streams); err != nil {
			return nil, err
		}
		old, err := s.sourceStreamIDs(ctx, src.ID)
		if err != nil {
			return nil, err
		}
		full = xtreamChannels(src.ID, x.base, src.Auth, xtreamOutput(src.Auth.Output, acct.Formats), cats, streams, old)
	} else {
		rawPlaylist := src.Playlist
		var playlistBase *url.URL
		if strings.TrimSpace(rawPlaylist) == "" && src.PlaylistURL != "" {
			rawPlaylist, playlistBase, err = s.readURLWith(ctx, src.PlaylistURL, maxPlaylistBytes, src.Auth.header(), "playlist")
			if err != nil {
				return nil, err
			}
		}
		if strings.TrimSpace(rawPlaylist) == "" {
			return nil, core.ErrNotAvailable
		}
		full, _, err = parseM3U(strings.NewReader(rawPlaylist), src.ID)
		if err != nil {
			return nil, err
		}
		for i := range full {
			full[i].Logo = resolveFeedArtwork(playlistBase, full[i].Logo)
		}
	}
	groups := catalogGroupsFromSource(src, full)
	return s.saveSourceCatalog(ctx, src.ID, kind == "xtream", full, groups), nil
}

func catalogGroupsFromSource(src Source, cs []Channel) []SourceGroup {
	groups := sourceGroups(cs)
	excluded := make(map[string]bool, len(src.ExcludeGroups))
	for _, name := range src.ExcludeGroups {
		excluded[normGroup(name)] = true
	}
	for i := range groups {
		key := normGroup(groups[i].Name)
		if excluded[key] || (src.HideAdult && groups[i].Adult) {
			groups[i].Excluded = true
		}
	}
	return groups
}

func (s *Service) saveSourceCatalog(ctx context.Context, sourceID string, isXtream bool, full []Channel, groups []SourceGroup) *sourceCatalogSnapshot {
	if s == nil || sourceID == "" {
		return nil
	}
	excluded := make(map[string]bool, len(groups))
	adultGroup := make(map[string]bool, len(groups))
	for _, g := range groups {
		key := normGroup(g.Name)
		if g.Excluded {
			excluded[key] = true
		}
		if g.Adult {
			adultGroup[key] = true
		}
	}
	entries := make([]catalogEntry, 0, len(full))
	seen := make(map[string]bool, len(full))
	for _, ch := range full {
		rawURL := strings.TrimSpace(ch.StreamURL)
		var headers map[string]string
		if len(ch.StreamSources) > 0 {
			for _, st := range ch.StreamSources {
				if st.Enabled && validHTTP(st.URL) {
					rawURL = strings.TrimSpace(st.URL)
					headers = CleanInputHeaders(st.Headers)
					break
				}
			}
		}
		if !validHTTP(rawURL) {
			continue
		}
		sid := streamIDOf(rawURL)
		entryID := ""
		if isXtream && sid != "" && isAllASCIIDigits(sid) {
			entryID = "xt:" + sid
		} else {
			entryID = "m3u:" + stableID(sourceID, "m3u-entry", rawURL)
		}
		if seen[entryID] {
			continue
		}
		seen[entryID] = true
		key := normGroup(ch.Group)
		entries = append(entries, catalogEntry{
			EntryID:   entryID,
			ChannelID: ch.ID,
			StreamID:  sid,
			Name:      ch.Name,
			Group:     ch.Group,
			Number:    ch.Number,
			Logo:      ch.Logo,
			GuideID:   ch.GuideID,
			TvgName:   ch.TvgName,
			URL:       rawURL,
			Headers:   headers,
			Adult:     ch.adult || ch.ProviderAdult || adultGroup[key],
			Excluded:  excluded[key],
		})
	}
	now := time.Now().UTC()
	if s.o.Now != nil {
		now = s.o.Now().UTC()
	}
	snap := &sourceCatalogSnapshot{UpdatedAt: now, Entries: entries}

	if s.o.DB != nil {
		if blob, err := s.encodeSourceCatalog(sourceID, snap); err == nil {
			_, err = s.o.DB.ExecContext(ctx,
				`INSERT INTO livetv_source_catalog (source_id, updated_ms, data) VALUES (?, ?, ?)
				 ON CONFLICT(source_id) DO UPDATE SET updated_ms=excluded.updated_ms, data=excluded.data`,
				sourceID, now.UnixMilli(), blob,
			)
			if err != nil && s.o.Logger != nil {
				s.o.Logger.Warn("Live TV source catalog save failed", "sourceId", sourceID, "error", err)
			}
		} else if s.o.Logger != nil {
			s.o.Logger.Warn("Live TV source catalog encode failed", "sourceId", sourceID, "error", err)
		}
	}

	s.pluginCatalogMu.Lock()
	if s.pluginCatalog == nil {
		s.pluginCatalog = map[string]*sourceCatalogSnapshot{}
	}
	s.pluginCatalog[sourceID] = snap
	s.pluginCatalogMu.Unlock()
	return snap
}

func (s *Service) loadSourceCatalog(ctx context.Context, sourceID string) (*sourceCatalogSnapshot, error) {
	s.pluginCatalogMu.RLock()
	cached := s.pluginCatalog[sourceID]
	s.pluginCatalogMu.RUnlock()
	if cached != nil {
		return cached, nil
	}
	if s.o.DB == nil {
		return nil, core.ErrNotFound
	}
	var blob []byte
	err := s.o.DB.QueryRowContext(ctx, `SELECT data FROM livetv_source_catalog WHERE source_id=?`, sourceID).Scan(&blob)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, core.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	snap, err := s.decodeSourceCatalog(sourceID, blob)
	if err != nil {
		return nil, err
	}
	s.pluginCatalogMu.Lock()
	if s.pluginCatalog == nil {
		s.pluginCatalog = map[string]*sourceCatalogSnapshot{}
	}
	s.pluginCatalog[sourceID] = snap
	s.pluginCatalogMu.Unlock()
	return snap, nil
}

func (s *Service) forgetSourceCatalog(sourceID string) {
	s.pluginCatalogMu.Lock()
	delete(s.pluginCatalog, sourceID)
	s.pluginCatalogMu.Unlock()
}

func (s *Service) encodeSourceCatalog(sourceID string, snap *sourceCatalogSnapshot) ([]byte, error) {
	raw, err := json.Marshal(snap)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write(raw); err != nil {
		_ = gz.Close()
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	encoded := base64.StdEncoding.EncodeToString(buf.Bytes())
	sealed, err := config.SealWith(s.o.Sealer, encoded, "livetv_source_catalog", sourceID)
	if err != nil {
		return nil, err
	}
	return []byte(sealed), nil
}

func (s *Service) decodeSourceCatalog(sourceID string, blob []byte) (*sourceCatalogSnapshot, error) {
	opened, _, err := config.OpenWith(s.o.Sealer, string(blob), "livetv_source_catalog", sourceID)
	if err != nil {
		return nil, err
	}
	compressed, err := base64.StdEncoding.DecodeString(opened)
	if err != nil {
		return nil, err
	}
	gr, err := gzip.NewReader(io.LimitReader(bytes.NewReader(compressed), maxPluginCatalogBytes))
	if err != nil {
		return nil, err
	}
	defer gr.Close()
	raw, err := io.ReadAll(io.LimitReader(gr, maxPluginCatalogBytes))
	if err != nil {
		return nil, err
	}
	var snap sourceCatalogSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return nil, err
	}
	return &snap, nil
}

// resolveLiveTVRef resolves an opaque livetv-ref://<targetSourceID>/<entryID>
// back to its real upstream URL and headers at tune time. Immediately rejects
// playback if the owning plugin's grant for targetSourceID has been revoked or
// if the target source is disabled or plugin-backed.
func (s *Service) resolveLiveTVRef(ctx context.Context, c Channel, targetSourceID, entryID string) (string, http.Header, error) {
	if c.SourceID != "" {
		ownerSrc, err := s.storedSourceByID(ctx, c.SourceID)
		if err != nil {
			return "", nil, core.ErrNotAvailable
		}
		if pluginID := sourcePluginID(ownerSrc); pluginID != "" {
			r := s.kindRegistry()
			r.mu.RLock()
			authz := r.pluginLiveTVAuthorizer
			r.mu.RUnlock()
			if authz == nil || !authz(ctx, pluginID, targetSourceID) {
				return "", nil, core.ErrNotAvailable
			}
		}
	}

	targetSrc, err := s.storedSourceByID(ctx, targetSourceID)
	if err != nil {
		return "", nil, core.ErrNotAvailable
	}
	if _, ok := isGrantableIPTVSource(s, targetSrc); !ok {
		return "", nil, core.ErrNotAvailable
	}

	var resolvedURL string
	var entryHeaders map[string]string
	switch {
	case strings.HasPrefix(entryID, "ch:"):
		chID := entryID[3:]
		ch, err := s.Channel(ctx, chID)
		if err != nil || ch.SourceID != targetSourceID {
			return "", nil, core.ErrNotAvailable
		}
		for _, st := range ch.StreamSources {
			if st.Enabled && validHTTP(st.URL) {
				resolvedURL = strings.TrimSpace(st.URL)
				entryHeaders = CleanInputHeaders(st.Headers)
				break
			}
		}
		if resolvedURL == "" && validHTTP(ch.StreamURL) {
			resolvedURL = strings.TrimSpace(ch.StreamURL)
		}
	case strings.HasPrefix(entryID, "xt:"):
		streamID := entryID[3:]
		if !isAllASCIIDigits(streamID) || targetSrc.Auth == nil || targetSrc.Auth.Type != "xtream" {
			return "", nil, core.ErrNotAvailable
		}
		base := strings.TrimRight(strings.TrimSpace(targetSrc.Auth.Server), "/")
		var allowed []string
		if targetSrc.Account != nil {
			allowed = targetSrc.Account.Formats
		}
		outFmt := xtreamOutput(targetSrc.Auth.Output, allowed)
		resolvedURL = base + "/live/" + url.PathEscape(targetSrc.Auth.Username) + "/" + url.PathEscape(targetSrc.Auth.Password) + "/" + streamID + "." + outFmt
	case strings.HasPrefix(entryID, "m3u:"):
		snap, _ := s.loadSourceCatalog(ctx, targetSourceID)
		find := func(sn *sourceCatalogSnapshot) (string, map[string]string, bool) {
			if sn == nil {
				return "", nil, false
			}
			for _, e := range sn.Entries {
				if e.EntryID == entryID && validHTTP(e.URL) {
					return strings.TrimSpace(e.URL), CleanInputHeaders(e.Headers), true
				}
			}
			return "", nil, false
		}
		var found bool
		resolvedURL, entryHeaders, found = find(snap)
		if !found && (strings.TrimSpace(targetSrc.Playlist) != "" || targetSrc.PlaylistURL != "") {
			val, rerr, _ := s.pluginCatalogFlight.Do(targetSourceID, func() (any, error) {
				return s.refreshSourceCatalogOnly(ctx, targetSrc)
			})
			if rerr == nil {
				if fresh, ok := val.(*sourceCatalogSnapshot); ok {
					resolvedURL, entryHeaders, found = find(fresh)
				}
			}
		}
		if !found {
			return "", nil, core.ErrNotAvailable
		}
	default:
		return "", nil, core.ErrNotAvailable
	}

	if !validHTTP(resolvedURL) {
		return "", nil, core.ErrNotAvailable
	}
	headers, err := s.upstreamHeaders(ctx, Channel{SourceID: targetSourceID}, StreamSource{
		URL:          resolvedURL,
		AuthSourceID: targetSourceID,
		Headers:      entryHeaders,
	})
	if err != nil {
		return "", nil, err
	}
	return resolvedURL, headers, nil
}
