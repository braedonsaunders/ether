package livetv

import (
	"context"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// LiveTVRefScheme is the opaque URL scheme emitted to plugins granted
// permissions.livetv: "read". Raw provider URLs and credentials never leave
// Ether; playback resolves the reference back through the owning source.
const LiveTVRefScheme = "livetv-ref"

const (
	defaultPluginChannelsLimit = 500
	maxPluginChannelsLimit     = 1000
)

// PluginSourceGroup is one sanitized provider group on a grantable IPTV source.
type PluginSourceGroup struct {
	Name     string `json:"name"`
	Channels int    `json:"channels"`
	Adult    bool   `json:"adult,omitempty"`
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

// PluginChannelsOptions filters and paginates channels returned by
// PluginSourceChannels.
type PluginChannelsOptions struct {
	Groups          []string `json:"groups,omitempty"`
	IncludeDisabled bool     `json:"includeDisabled,omitempty"`
	Limit           int      `json:"limit,omitempty"`
	Cursor          string   `json:"cursor,omitempty"`
}

// PluginChannelsPage is an ID-sorted page of sanitized channels. NextCursor
// is empty when there are no further matching channels.
type PluginChannelsPage struct {
	Channels   []PluginChannelInfo `json:"channels"`
	NextCursor string              `json:"nextCursor"`
	Truncated  bool                `json:"truncated"`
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
	Enabled   bool   `json:"enabled"`
	StreamRef string `json:"streamRef"`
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
	return strings.HasPrefix(eid, "ch:") && len(eid) > 3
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

func (s *Service) channelIsAdultForPlugin(ch Channel, src Source) bool {
	if ch.ProviderAdult || ch.adult || adultGroupName.MatchString(ch.Group) {
		return true
	}
	key := normGroup(ch.Group)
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

func (s *Service) channelRestrictedForPlugin(ctx context.Context, ch Channel, src Source, includeAdult bool) bool {
	if ch.Private || ch.PINLocked || len(ch.PINLockedTitles) > 0 || strings.TrimSpace(ch.Rating) != "" {
		return true
	}
	if s.channelIsAdultForPlugin(ch, src) && !includeAdult {
		return true
	}
	return strings.TrimSpace(s.channelContentRating(ctx, ch, nil)) != ""
}

// PluginSources returns sanitized summaries for the requested grantable IPTV
// sources, preserving the caller's sourceIDs order. Excluded groups are
// omitted; adult groups are included only when the owner enabled includeAdult.
func (s *Service) PluginSources(ctx context.Context, sourceIDs []string, includeAdult bool) ([]PluginSourceInfo, error) {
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
			if g.Excluded || (g.Adult && !includeAdult) {
				continue
			}
			groups = append(groups, PluginSourceGroup{
				Name:     g.Name,
				Channels: g.Channels,
				Adult:    g.Adult,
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

// PluginSourceChannels returns a sorted, cursor-paginated page of sanitized
// channels imported in Ether with opaque livetv-ref://<sourceId>/ch:<id>
// references. Excluded provider groups, private channels, PIN-locked
// channels, age-rated channels, and (unless the owner granted includeAdult)
// adult channels are omitted.
func (s *Service) PluginSourceChannels(ctx context.Context, sourceID string, includeAdult bool, opts PluginChannelsOptions) (PluginChannelsPage, error) {
	sourceID = strings.TrimSpace(sourceID)
	src, err := s.storedSourceByID(ctx, sourceID)
	if err != nil {
		return PluginChannelsPage{}, err
	}
	if _, ok := isGrantableIPTVSource(s, src); !ok {
		return PluginChannelsPage{}, core.ErrNotAvailable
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

	stored, err := s.SourceChannels(ctx, sourceID)
	if err != nil {
		return PluginChannelsPage{}, err
	}

	eligible := make([]Channel, 0, len(stored))
	for _, ch := range stored {
		if !ch.Enabled && !opts.IncludeDisabled {
			continue
		}
		if !matchesGroup(ch.Group) {
			continue
		}
		if s.channelRestrictedForPlugin(ctx, ch, src, includeAdult) {
			continue
		}
		eligible = append(eligible, ch)
	}
	sort.Slice(eligible, func(i, j int) bool { return eligible[i].ID < eligible[j].ID })

	if opts.Cursor != "" {
		idx := sort.Search(len(eligible), func(i int) bool { return eligible[i].ID > opts.Cursor })
		eligible = eligible[idx:]
	}

	limit := opts.Limit
	if limit <= 0 {
		limit = defaultPluginChannelsLimit
	}
	if limit > maxPluginChannelsLimit {
		limit = maxPluginChannelsLimit
	}
	truncated := len(eligible) > limit
	if truncated {
		eligible = eligible[:limit]
	}

	out := make([]PluginChannelInfo, 0, len(eligible))
	for _, ch := range eligible {
		logo := ch.Logo
		if liveTVLogoUsesSourceHost(src, logo) {
			logo = ""
		}
		out = append(out, PluginChannelInfo{
			ID:        ch.ID,
			SourceID:  sourceID,
			Name:      ch.Name,
			Group:     ch.Group,
			Number:    ch.Number,
			Logo:      logo,
			GuideID:   ch.GuideID,
			TvgName:   ch.TvgName,
			Adult:     s.channelIsAdultForPlugin(ch, src),
			Enabled:   ch.Enabled,
			StreamRef: FormatLiveTVRefURL(sourceID, "ch:"+ch.ID),
		})
	}
	page := PluginChannelsPage{
		Channels:  out,
		Truncated: truncated,
	}
	if truncated && len(out) > 0 {
		page.NextCursor = out[len(out)-1].ID
	}
	return page, nil
}

// liveTVLogoUsesSourceHost reports whether a channel logo is served from the
// configured playlist or Xtream server. Those URLs may include the provider's
// login in the path, so exposing them as artwork can leak credentials.
func liveTVLogoUsesSourceHost(src Source, logo string) bool {
	logoHost := liveTVURLHostname(logo)
	if logoHost == "" {
		return false
	}
	if liveTVURLHostname(src.PlaylistURL) == logoHost {
		return true
	}
	if src.Auth != nil && liveTVURLHostname(src.Auth.Server) == logoHost {
		return true
	}
	for _, login := range src.Logins {
		if liveTVURLHostname(login.PlaylistURL) == logoHost {
			return true
		}
	}
	return false
}

func liveTVURLHostname(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	return strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
}

// LiveTVRefTargetsAdult reports whether rawRef is a livetv-ref:// pointing at
// a channel that counts as adult on its grantable IPTV source. Used during
// plugin channel import so ProviderAdult propagates even when the plugin emits
// the channel in an ordinary group or omits an explicit adult flag.
func (s *Service) LiveTVRefTargetsAdult(ctx context.Context, rawRef string) bool {
	targetSourceID, entryID, ok := ParseLiveTVRefURL(rawRef)
	if !ok || !strings.HasPrefix(entryID, "ch:") {
		return false
	}
	targetSrc, err := s.storedSourceByID(ctx, targetSourceID)
	if err != nil {
		return false
	}
	if _, ok := isGrantableIPTVSource(s, targetSrc); !ok {
		return false
	}
	ch, err := s.Channel(ctx, entryID[3:])
	if err != nil || ch.SourceID != targetSourceID {
		return false
	}
	return s.channelIsAdultForPlugin(ch, targetSrc)
}

// resolveLiveTVRef resolves an opaque livetv-ref://<targetSourceID>/ch:<id>
// back to its real upstream URL, headers, and owning auth source ID at tune
// time. Strictly requires the playing channel to belong to an enabled plugin
// source holding an active owner grant for targetSourceID, and enforces
// viewer restrictions (private, PIN, age rating, and owner adult-channel grant).
//
// In v1, only the referenced channel's first enabled HTTP(S) input is opened;
// its own backup inputs are not used yet.
func (s *Service) resolveLiveTVRef(ctx context.Context, c Channel, targetSourceID, entryID string) (string, http.Header, string, map[string]string, error) {
	ownerSourceID := strings.TrimSpace(c.SourceID)
	if ownerSourceID == "" {
		return "", nil, "", nil, core.ErrNotAvailable
	}
	ownerSrc, err := s.storedSourceByID(ctx, ownerSourceID)
	if err != nil || ownerSrc.Disabled {
		return "", nil, "", nil, core.ErrNotAvailable
	}
	pluginID := sourcePluginID(ownerSrc)
	if pluginID == "" {
		return "", nil, "", nil, core.ErrNotAvailable
	}
	r := s.kindRegistry()
	r.mu.RLock()
	authz := r.pluginLiveTVAuthorizer
	r.mu.RUnlock()
	if authz == nil {
		return "", nil, "", nil, core.ErrNotAvailable
	}
	allowed, includeAdult := authz(ctx, pluginID, targetSourceID)
	if !allowed {
		return "", nil, "", nil, core.ErrNotAvailable
	}

	targetSrc, err := s.storedSourceByID(ctx, targetSourceID)
	if err != nil {
		return "", nil, "", nil, core.ErrNotAvailable
	}
	if _, ok := isGrantableIPTVSource(s, targetSrc); !ok {
		return "", nil, "", nil, core.ErrNotAvailable
	}
	if !strings.HasPrefix(entryID, "ch:") {
		return "", nil, "", nil, core.ErrNotAvailable
	}
	chID := entryID[3:]
	ch, err := s.Channel(ctx, chID)
	if err != nil || ch.SourceID != targetSourceID {
		return "", nil, "", nil, core.ErrNotAvailable
	}
	if s.channelRestrictedForPlugin(ctx, ch, targetSrc, includeAdult) {
		return "", nil, "", nil, core.ErrNotAvailable
	}
	// The owner's adult grant only lets the plugin import the channel. Carry
	// that classification onto the plugin-owned channel so viewer age limits
	// still apply when it is listed or tuned. Recheck here as a target may have
	// become adult after the plugin channel was last refreshed.
	if s.channelIsAdultForPlugin(ch, targetSrc) && !s.adultChannel(ctx, c) {
		return "", nil, "", nil, core.ErrNotAvailable
	}

	var chosen StreamSource
	found := false
	for _, st := range ch.StreamSources {
		if st.Enabled && validHTTP(st.URL) {
			chosen = st
			chosen.URL = strings.TrimSpace(st.URL)
			chosen.Headers = CleanInputHeaders(st.Headers)
			found = true
			break
		}
	}
	if !found && len(ch.StreamSources) == 0 && validHTTP(ch.StreamURL) {
		chosen = StreamSource{
			ID:      stableID(ch.ID, "playlist"),
			URL:     strings.TrimSpace(ch.StreamURL),
			Enabled: true,
		}
		found = true
	}
	if !found || !validHTTP(chosen.URL) {
		return "", nil, "", nil, core.ErrNotAvailable
	}
	effectiveAuthSourceID := providerSourceID(ch, chosen)
	headers, err := s.upstreamHeaders(ctx, ch, chosen)
	if err != nil {
		return "", nil, "", nil, err
	}
	return chosen.URL, headers, effectiveAuthSourceID, chosen.Headers, nil
}
