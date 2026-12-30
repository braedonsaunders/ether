package livetv

import (
	"context"
	"fmt"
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

func isGrantableIPTVAuthEntry(e authEntry) bool {
	if !e.exists || e.disabled || e.pluginOwned || e.sourceKind == legacyStremioKind || e.sourceKind == "plex" {
		return false
	}
	if e.auth != nil && e.auth.Type == "xtream" {
		return true
	}
	if e.sourceKind == "xtream" || e.sourceKind == "m3u" {
		return true
	}
	return e.hasPlaylist && e.sourceKind == ""
}

func channelIsAdultForEntry(ch Channel, e authEntry) bool {
	if ch.ProviderAdult || ch.adult || adultGroupName.MatchString(ch.Group) {
		return true
	}
	if len(e.adultGroups) == 0 {
		return false
	}
	return e.adultGroups[normGroup(ch.Group)]
}

func (s *Service) channelRestrictedForPluginEntry(ctx context.Context, ch Channel, e authEntry, includeAdult bool) bool {
	if ch.MergedInto != "" || ch.Private || ch.PINLocked || len(ch.PINLockedTitles) > 0 || strings.TrimSpace(ch.Rating) != "" {
		return true
	}
	if channelIsAdultForEntry(ch, e) && !includeAdult {
		return true
	}
	return strings.TrimSpace(s.channelContentRating(ctx, ch, nil)) != ""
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
	if ch.MergedInto != "" || ch.Private || ch.PINLocked || len(ch.PINLockedTitles) > 0 || strings.TrimSpace(ch.Rating) != "" {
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
	entry, err := s.sourceEntry(ctx, sourceID)
	if err != nil {
		return PluginChannelsPage{}, err
	}
	if !entry.exists {
		return PluginChannelsPage{}, core.ErrNotFound
	}
	if !isGrantableIPTVAuthEntry(entry) {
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

	list, snap, err := s.channelSnapshot(ctx)
	if err != nil {
		return PluginChannelsPage{}, err
	}
	// Attach compiled group ratings and source settings once so filtering does
	// not query the database or allocate caches per channel.
	ctx = s.WithOwnerGroupIndex(ctx)
	ctx = context.WithValue(ctx, exportSourcesKey{}, map[string]authEntry{sourceID: entry})
	snap.mu.Lock()
	positions := snap.bySource[sourceID]
	snap.mu.Unlock()

	limit := opts.Limit
	if limit <= 0 {
		limit = defaultPluginChannelsLimit
	}
	if limit > maxPluginChannelsLimit {
		limit = maxPluginChannelsLimit
	}
	capTop := limit + 1
	top := make([]int, 0, capTop)
	siftUp := func(pos int) {
		for pos > 0 {
			parent := (pos - 1) / 2
			if list[top[parent]].ID >= list[top[pos]].ID {
				break
			}
			top[parent], top[pos] = top[pos], top[parent]
			pos = parent
		}
	}
	siftDown := func(pos int) {
		n := len(top)
		for {
			left := 2*pos + 1
			if left >= n {
				break
			}
			largest := left
			if right := left + 1; right < n && list[top[right]].ID > list[top[left]].ID {
				largest = right
			}
			if list[top[pos]].ID >= list[top[largest]].ID {
				break
			}
			top[pos], top[largest] = top[largest], top[pos]
			pos = largest
		}
	}

	for _, i := range positions {
		if i < 0 || i >= len(list) || list[i].SourceID != sourceID {
			continue
		}
		if opts.Cursor != "" && list[i].ID <= opts.Cursor {
			continue
		}
		if len(top) >= capTop && list[i].ID >= list[top[0]].ID {
			continue
		}
		if !list[i].Enabled && !opts.IncludeDisabled {
			continue
		}
		if !matchesGroup(list[i].Group) {
			continue
		}
		if s.channelRestrictedForPluginEntry(ctx, list[i], entry, includeAdult) {
			continue
		}
		if len(top) < capTop {
			top = append(top, i)
			siftUp(len(top) - 1)
		} else {
			top[0] = i
			siftDown(0)
		}
	}

	truncated := len(top) > limit
	sort.Slice(top, func(i, j int) bool { return list[top[i]].ID < list[top[j]].ID })
	if truncated {
		top = top[:limit]
	}

	out := make([]PluginChannelInfo, 0, len(top))
	for _, idx := range top {
		ch := list[idx]
		logo := ch.Logo
		if liveTVLogoUsesHosts(entry.logoHosts, ch, logo) {
			logo = ""
		}
		out = append(out, PluginChannelInfo{
			ID:        ch.ID,
			SourceID:  sourceID,
			Name:      ch.displayName(),
			Group:     ch.Group,
			Number:    ch.Number,
			Logo:      logo,
			GuideID:   ch.GuideID,
			TvgName:   ch.TvgName,
			Adult:     channelIsAdultForEntry(ch, entry),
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

func liveTVSourceLogoHosts(src Source) map[string]bool {
	var hosts map[string]bool
	add := func(raw string) {
		if h := liveTVURLHostname(raw); h != "" {
			if hosts == nil {
				hosts = map[string]bool{}
			}
			hosts[h] = true
		}
	}
	add(src.PlaylistURL)
	if src.Auth != nil {
		add(src.Auth.Server)
	}
	for _, login := range src.Logins {
		add(login.PlaylistURL)
	}
	return hosts
}

func liveTVLogoUsesHosts(sourceHosts map[string]bool, ch Channel, logo string) bool {
	logoHost := liveTVURLHostname(logo)
	if logoHost == "" {
		return false
	}
	if sourceHosts[logoHost] {
		return true
	}
	if liveTVURLHostname(ch.StreamURL) == logoHost {
		return true
	}
	for _, st := range ch.StreamSources {
		if liveTVURLHostname(st.URL) == logoHost {
			return true
		}
	}
	return false
}

// liveTVLogoUsesSourceHost reports whether a channel logo is served from the
// configured playlist, Xtream server, or any of the channel's own stream hosts.
// Those URLs may include the provider's login in the path, so exposing them as
// artwork can leak credentials.
func liveTVLogoUsesSourceHost(src Source, ch Channel, logo string) bool {
	return liveTVLogoUsesHosts(liveTVSourceLogoHosts(src), ch, logo)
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

// Refusing a grant says nothing about the provider's health.
var errPluginLiveAccess = fmt.Errorf("%w", core.ErrNotAvailable)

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
		return "", nil, "", nil, errPluginLiveAccess
	}
	ownerSrc, err := s.storedSourceByID(ctx, ownerSourceID)
	if err != nil || ownerSrc.Disabled {
		return "", nil, "", nil, errPluginLiveAccess
	}
	pluginID := sourcePluginID(ownerSrc)
	if pluginID == "" {
		return "", nil, "", nil, errPluginLiveAccess
	}
	r := s.kindRegistry()
	r.mu.RLock()
	authz := r.pluginLiveTVAuthorizer
	r.mu.RUnlock()
	if authz == nil {
		return "", nil, "", nil, errPluginLiveAccess
	}
	allowed, includeAdult := authz(ctx, pluginID, targetSourceID)
	if !allowed {
		return "", nil, "", nil, errPluginLiveAccess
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
		return "", nil, "", nil, errPluginLiveAccess
	}
	// The owner's adult grant only lets the plugin import the channel. Carry
	// that classification onto the plugin-owned channel so viewer age limits
	// still apply when it is listed or tuned. Recheck here as a target may have
	// become adult after the plugin channel was last refreshed.
	if s.channelIsAdultForPlugin(ch, targetSrc) && !s.adultChannel(ctx, c) {
		return "", nil, "", nil, errPluginLiveAccess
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
