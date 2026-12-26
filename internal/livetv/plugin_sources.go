package livetv

import (
	"context"
	"errors"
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

// PluginChannelsOptions filters and paginates channels returned by
// PluginSourceChannels.
type PluginChannelsOptions struct {
	Groups          []string `json:"groups,omitempty"`
	IncludeDisabled bool     `json:"includeDisabled,omitempty"`
	IncludeExcluded bool     `json:"includeExcluded,omitempty"`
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
	Excluded  bool   `json:"excluded,omitempty"`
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
	if strings.HasPrefix(eid, "ch:") {
		return len(eid) > 3
	}
	if strings.HasPrefix(eid, "xt:") {
		rest := eid[3:]
		return len(rest) > 0 && !strings.ContainsAny(rest, " \t\r\n/\\")
	}
	if strings.HasPrefix(eid, "m3u:") && len(eid) == 20 {
		for i := 4; i < len(eid); i++ {
			c := eid[i]
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
				return false
			}
		}
		return true
	}
	return false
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
// included only for sources in excludedSourceIDs; adult groups are included
// only when the owner enabled includeAdult.
func (s *Service) PluginSources(ctx context.Context, sourceIDs []string, excludedSourceIDs []string, includeAdult bool) ([]PluginSourceInfo, error) {
	if len(sourceIDs) == 0 {
		return []PluginSourceInfo{}, nil
	}
	excludedAllowed := make(map[string]bool, len(excludedSourceIDs))
	for _, raw := range excludedSourceIDs {
		if id := strings.TrimSpace(raw); id != "" {
			excludedAllowed[id] = true
		}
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
		allowExcl := excludedAllowed[src.ID]
		groups := make([]PluginSourceGroup, 0, len(src.Groups))
		for _, g := range src.Groups {
			if g.Excluded && !allowExcl {
				continue
			}
			isAdult := g.Adult || adultGroupName.MatchString(g.Name)
			if isAdult && !includeAdult {
				continue
			}
			groups = append(groups, PluginSourceGroup{
				Name:     g.Name,
				Channels: g.Channels,
				Adult:    isAdult,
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

// PluginSourceChannels returns a sorted, cursor-paginated page of sanitized
// channels with opaque livetv-ref:// references. Imported channels use ch:<id>;
// excluded-group channels (included only when both includeExcluded and
// opts.IncludeExcluded are true) use xt:<streamID> or m3u:<hex16>. Private,
// PIN-locked, age-rated, and (unless includeAdult is true) adult channels are
// omitted.
func (s *Service) PluginSourceChannels(ctx context.Context, sourceID string, includeAdult bool, includeExcluded bool, opts PluginChannelsOptions) (PluginChannelsPage, error) {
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

	wantExcluded := includeExcluded && opts.IncludeExcluded
	var exclEntries []excludedCatalogEntry
	if wantExcluded {
		doc, exists, err := s.loadExcludedCatalog(ctx, sourceID)
		if err != nil {
			s.o.Logger.Warn("load plugin excluded catalog", "sourceId", sourceID, "err", err)
		} else if !exists {
			doc, exists, err = s.refreshExcludedCatalogOnDemand(ctx, sourceID)
			if err != nil {
				s.o.Logger.Warn("refresh plugin excluded catalog", "sourceId", sourceID, "err", err)
			}
		}
		if exists && doc != nil {
			exclEntries = doc.Entries
		}
	}

	type candidate struct {
		idx      int
		excluded bool
	}
	candID := func(c candidate) string {
		if c.excluded {
			return exclEntries[c.idx].RefID
		}
		return list[c.idx].ID
	}

	top := make([]candidate, 0, capTop)
	siftUp := func(pos int) {
		for pos > 0 {
			parent := (pos - 1) / 2
			if candID(top[parent]) >= candID(top[pos]) {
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
			if right := left + 1; right < n && candID(top[right]) > candID(top[left]) {
				largest = right
			}
			if candID(top[pos]) >= candID(top[largest]) {
				break
			}
			top[pos], top[largest] = top[largest], top[pos]
			pos = largest
		}
	}
	pushCandidate := func(c candidate) {
		if len(top) < capTop {
			top = append(top, c)
			siftUp(len(top) - 1)
		} else {
			top[0] = c
			siftDown(0)
		}
	}

	for _, i := range positions {
		if i < 0 || i >= len(list) || list[i].SourceID != sourceID {
			continue
		}
		if opts.Cursor != "" && list[i].ID <= opts.Cursor {
			continue
		}
		if len(top) >= capTop && list[i].ID >= candID(top[0]) {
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
		pushCandidate(candidate{idx: i})
	}

	startIdx := 0
	if opts.Cursor != "" {
		startIdx = sort.Search(len(exclEntries), func(i int) bool {
			return exclEntries[i].RefID > opts.Cursor
		})
	}
	for i := startIdx; i < len(exclEntries); i++ {
		ex := exclEntries[i]
		if len(top) >= capTop && ex.RefID >= candID(top[0]) {
			break
		}
		if !matchesGroup(ex.Group) {
			continue
		}
		if excludedEntryIsAdult(ex, entry) && !includeAdult {
			continue
		}
		if strings.TrimSpace(s.channelContentRating(ctx, Channel{SourceID: sourceID, Group: ex.Group, Name: ex.Name}, nil)) != "" {
			continue
		}
		pushCandidate(candidate{idx: i, excluded: true})
	}

	truncated := len(top) > limit
	sort.Slice(top, func(i, j int) bool { return candID(top[i]) < candID(top[j]) })
	if truncated {
		top = top[:limit]
	}

	out := make([]PluginChannelInfo, 0, len(top))
	for _, c := range top {
		if c.excluded {
			ex := exclEntries[c.idx]
			logo := ex.Logo
			if liveTVLogoUsesHosts(entry.logoHosts, Channel{StreamURL: ex.StreamURL}, logo) {
				logo = ""
			}
			out = append(out, PluginChannelInfo{
				ID:        ex.RefID,
				SourceID:  sourceID,
				Name:      ex.Name,
				Group:     ex.Group,
				Number:    ex.Number,
				Logo:      logo,
				GuideID:   ex.GuideID,
				TvgName:   ex.TvgName,
				Adult:     excludedEntryIsAdult(ex, entry),
				Enabled:   true,
				Excluded:  true,
				StreamRef: FormatLiveTVRefURL(sourceID, ex.RefID),
			})
			continue
		}
		ch := list[c.idx]
		logo := ch.Logo
		if liveTVLogoUsesHosts(entry.logoHosts, ch, logo) {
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

type adultTargetSource struct {
	src       Source
	grantable bool
}

type adultTargetExcluded struct {
	doc    *excludedCatalogDoc
	exists bool
}

// LiveTVRefAdultChecker checks whether livetv-ref:// URLs target adult
// channels, opening each target source's metadata and excluded catalog at most
// once per checker lifetime (for example, across a single plugin channel Fetch).
type LiveTVRefAdultChecker struct {
	s              *Service
	sources        map[string]adultTargetSource
	channelsLoaded bool
	channelsByID   map[string]Channel
	excluded       map[string]adultTargetExcluded
}

// NewLiveTVRefAdultChecker returns a batch checker bound to s.
func (s *Service) NewLiveTVRefAdultChecker() *LiveTVRefAdultChecker {
	return &LiveTVRefAdultChecker{s: s}
}

// TargetsAdult reports whether rawRef is a livetv-ref:// pointing at a channel
// that counts as adult on its grantable IPTV source. Not-found targets return
// (false, nil); read errors are returned without being cached so callers fail
// instead of treating unreadable metadata as non-adult.
func (c *LiveTVRefAdultChecker) TargetsAdult(ctx context.Context, rawRef string) (bool, error) {
	if c == nil || c.s == nil {
		return false, nil
	}
	targetSourceID, entryID, ok := ParseLiveTVRefURL(rawRef)
	if !ok {
		return false, nil
	}
	if c.sources == nil {
		c.sources = map[string]adultTargetSource{}
	}
	ts, loaded := c.sources[targetSourceID]
	if !loaded {
		targetSrc, err := c.s.storedSourceByID(ctx, targetSourceID)
		if errors.Is(err, core.ErrNotFound) {
			c.sources[targetSourceID] = adultTargetSource{}
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if _, ok := isGrantableIPTVSource(c.s, targetSrc); ok {
			ts = adultTargetSource{src: targetSrc, grantable: true}
		}
		c.sources[targetSourceID] = ts
	}
	if !ts.grantable {
		return false, nil
	}
	if strings.HasPrefix(entryID, "ch:") {
		if !c.channelsLoaded {
			list, _, err := c.s.channelSnapshot(ctx)
			if err != nil {
				return false, err
			}
			c.channelsLoaded = true
			c.channelsByID = make(map[string]Channel, len(list))
			for _, ch := range list {
				c.channelsByID[ch.ID] = ch
			}
		}
		ch, found := c.channelsByID[entryID[3:]]
		if !found || ch.SourceID != targetSourceID {
			return false, nil
		}
		return c.s.channelIsAdultForPlugin(ch, ts.src), nil
	}
	if strings.HasPrefix(entryID, "xt:") || strings.HasPrefix(entryID, "m3u:") {
		if c.excluded == nil {
			c.excluded = map[string]adultTargetExcluded{}
		}
		exDoc, seen := c.excluded[targetSourceID]
		if !seen {
			doc, exists, err := c.s.loadExcludedCatalog(ctx, targetSourceID)
			if err != nil {
				return false, err
			}
			if exists && doc != nil {
				exDoc = adultTargetExcluded{doc: doc, exists: true}
			}
			c.excluded[targetSourceID] = exDoc
		}
		if !exDoc.exists || exDoc.doc == nil {
			return false, nil
		}
		ex, found := findExcludedEntry(*exDoc.doc, entryID)
		if !found {
			return false, nil
		}
		return excludedEntryIsAdultForSource(ex, ts.src), nil
	}
	return false, nil
}

// LiveTVRefTargetsAdult reports whether rawRef is a livetv-ref:// pointing at
// a channel that counts as adult on its grantable IPTV source. Used during
// plugin channel import so ProviderAdult propagates even when the plugin emits
// the channel in an ordinary group or omits an explicit adult flag.
func (s *Service) LiveTVRefTargetsAdult(ctx context.Context, rawRef string) (bool, error) {
	return s.NewLiveTVRefAdultChecker().TargetsAdult(ctx, rawRef)
}

// resolveLiveTVRef resolves an opaque livetv-ref://<targetSourceID>/<entryID>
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
	allowed, includeAdult, includeExcluded := authz(ctx, pluginID, targetSourceID)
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
	if strings.HasPrefix(entryID, "xt:") || strings.HasPrefix(entryID, "m3u:") {
		if !includeExcluded {
			return "", nil, "", nil, core.ErrNotAvailable
		}
		doc, exists, err := s.loadExcludedCatalog(ctx, targetSourceID)
		if err != nil {
			return "", nil, "", nil, core.ErrNotAvailable
		}
		var ex excludedCatalogEntry
		found := false
		if exists && doc != nil {
			ex, found = findExcludedEntry(*doc, entryID)
		}
		if !exists || !found {
			if refDoc, loaded, refErr := s.refreshExcludedCatalogOnDemand(ctx, targetSourceID); refErr == nil && loaded && refDoc != nil {
				ex, found = findExcludedEntry(*refDoc, entryID)
			}
		}
		if !found {
			return "", nil, "", nil, core.ErrNotAvailable
		}
		isAdult := excludedEntryIsAdultForSource(ex, targetSrc)
		if isAdult && !includeAdult {
			return "", nil, "", nil, core.ErrNotAvailable
		}
		if isAdult && !s.adultChannel(ctx, c) {
			return "", nil, "", nil, core.ErrNotAvailable
		}
		if strings.TrimSpace(s.channelContentRating(ctx, Channel{SourceID: targetSourceID, Group: ex.Group, Name: ex.Name}, nil)) != "" {
			return "", nil, "", nil, core.ErrNotAvailable
		}
		if !validHTTP(ex.StreamURL) {
			return "", nil, "", nil, core.ErrNotAvailable
		}
		a, err := s.sourceAuth(ctx, targetSourceID)
		if err != nil {
			return "", nil, "", nil, err
		}
		return strings.TrimSpace(ex.StreamURL), a.header(), targetSourceID, nil, nil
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
