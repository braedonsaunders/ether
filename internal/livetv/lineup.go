package livetv

import (
	"context"
	"encoding/json"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The console lineup is 157k channels on a large IPTV source, so the page no
// longer downloads every row or decodes every programme. This file keeps a
// small in-process index of channel identity, refreshed only when the lineup
// changes, and serves pages of full channels from it.

const (
	channelPageDefault = 200
	channelPageMax     = 500
	channelPageChunk   = 400 // ids per IN (...) keeps SQLite under its variable limit
	guideBatch         = 400 // channel pairs per guide query
)

// ChannelSummary is the console lineup identity: everything the list, search
// and guide rows need, without stream URLs, items or programming.
type ChannelSummary struct {
	EventSeen       int64  `json:"eventSeen,omitempty"`
	EventPrimary    string `json:"eventPrimary,omitempty"`
	Timezone        string `json:"timezone,omitempty"`
	labelChecked    bool
	Tidy            *ChannelTidy `json:"tidy,omitempty"`
	ProviderName    string       `json:"providerName,omitempty"`
	PINLocked       bool         `json:"pinLocked,omitempty"`
	PINLockedTitles []string     `json:"pinLockedTitles,omitempty"`
	ID              string       `json:"id"`
	Number          string       `json:"number"`
	Name            string       `json:"name"`
	Kind            string       `json:"kind"`
	Private         bool         `json:"private,omitempty"`
	Enabled         bool         `json:"enabled"`
	HiddenApps      []string     `json:"hiddenApps,omitempty"`
	ShownApps       []string     `json:"shownApps,omitempty"`
	Favorite        bool         `json:"favorite"`
	Rating          string       `json:"rating,omitempty"`
	Logo            string       `json:"logo,omitempty"`
	SourceID        string       `json:"sourceId,omitempty"`
	GuideID         string       `json:"guideId,omitempty"`
	GuideSourceID   string       `json:"guideSourceId,omitempty"`
	Group           string       `json:"group,omitempty"`
	MergedInto      string       `json:"mergedInto,omitempty"`
	ArchiveDays     int          `json:"archiveDays,omitempty"`
	Health          string       `json:"health,omitempty"`
	Failing         string       `json:"failing,omitempty"`
	OwnerGroupIDs   []string     `json:"ownerGroupIds,omitempty"`

	rawHiddenApps []string
	numberKey     numberKey
	inputsKey     string
	styleID       string
	reelID        string
	personal      bool
	ownerLabel    bool
}

type ChannelCounts struct {
	All       int `json:"all"`
	Live      int `json:"live"`
	Favorites int `json:"favorites"`
	Virtual   int `json:"virtual"`
	IPTV      int `json:"iptv"`
	Off       int `json:"off"`
	Missing   int `json:"missing"`
}

type ChannelGroup struct {
	Key      string `json:"key"`
	SourceID string `json:"sourceId,omitempty"`
	Kind     string `json:"kind"`
	Count    int    `json:"count"`
	Start    int    `json:"start"`
}

type ChannelPageQuery struct {
	Limit  int
	Offset int
	Q      string
	Filter string
	Source string
	// Group keeps only channels in this provider lineup group (exact name).
	Group string
	// OwnerGroup keeps only channels in this Your-groups id (or "none" for ungrouped).
	OwnerGroup string
	// App keeps only channels published to this app (or hidden from it when prefixed with "!").
	App string
	// Sort orders matching channels by "number", "name", "id", or "source".
	Sort string
}

type ChannelPage struct {
	Channels   []Channel       `json:"channels"`
	Total      int             `json:"total"`
	Counts     ChannelCounts   `json:"counts"`
	Groups     []ChannelGroup  `json:"groups"`
	Coverage   map[string]bool `json:"coverage"`
	NextNumber string          `json:"nextNumber"`
}

// ChannelSummaries returns the console lineup in display order with current health.
func (s *Service) ChannelSummaries(ctx context.Context) ([]ChannelSummary, error) {
	all, err := s.channelSummaries(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]ChannelSummary, 0, len(all))
	for _, c := range all {
		if c.MergedInto == "" {
			c.Health = s.channelHealth(Channel{ID: c.ID, Kind: c.Kind, inputsKey: c.inputsKey})
			c.Failing = s.channelFailing(Channel{ID: c.ID, inputsKey: c.inputsKey})
			out = append(out, c)
		}
	}
	return out, nil
}

// Equal channel numbers must resolve identically in the list and at tune.
func channelTieLess(a, b ChannelSummary) bool {
	if a.SourceID != b.SourceID {
		return a.SourceID < b.SourceID
	}
	return a.ID < b.ID
}

// A tune can use the sorted rows before the display pass, even while it
// runs. Only read immutable fields by pointer here. Copying an entire row
// would race with the display pass filling in names and group memberships.
func (s *Service) numberCandidates(ctx context.Context, key string) ([]ChannelSummary, error) {
	rev, err := tidyGeneration(ctx, s.o.DB)
	if err != nil {
		return nil, err
	}
	rows, err := s.summaryRows(ctx, rev, false)
	if err != nil {
		return nil, err
	}
	var matches []ChannelSummary
	for i := range rows {
		c := &rows[i]
		if c.Number == key && c.Enabled && c.MergedInto == "" {
			matches = append(matches, ChannelSummary{ID: c.ID})
		}
	}
	return matches, nil
}

// Both views share one backing array. Only one display builder can claim
// it for decoration. A retry after a failed build starts from fresh rows.
func (s *Service) summaryRows(ctx context.Context, rev int64, display bool) ([]ChannelSummary, error) {
	s.summaryMu.Lock()
	defer s.summaryMu.Unlock()
	if s.summaryList != nil && s.summaryRev == rev && (!display || !s.summaryClaimed) {
		if display {
			s.summaryClaimed = true
		}
		return s.summaryList, nil
	}
	rows, err := s.o.DB.QueryContext(ctx, `SELECT data FROM livetv_channels`)
	if err != nil {
		return nil, err
	}
	// After decoration the count is unchanged. Growing from scratch at
	// 200k rows retains several generations of this large backing array.
	out := make([]ChannelSummary, 0, max(1024, len(s.summaryList)))
	for rows.Next() {
		var b []byte
		if err = rows.Scan(&b); err != nil {
			rows.Close()
			return nil, err
		}
		var c ChannelSummary
		if err = json.Unmarshal(b, &c); err != nil {
			rows.Close()
			return nil, err
		}

		// A nil raw list here means the channel inherits all app choices.
		// Preserve that distinction from a summary with no raw snapshot.
		c.rawHiddenApps = c.HiddenApps
		if c.rawHiddenApps == nil {
			c.rawHiddenApps = []string{}
		}
		var stream struct {
			TvgName          string            `json:"tvgName"`
			PlaylistIdentity *playlistIdentity `json:"playlistIdentity"`
			Look             *ChannelLook      `json:"look"`
			StreamURL        string            `json:"streamUrl"`
			StreamSources    []StreamSource    `json:"streamSources"`
			Archive          *ChannelArchive   `json:"archive"`
			Personal         *struct{}         `json:"personal"`
		}
		if err = json.Unmarshal(b, &stream); err != nil {
			rows.Close()
			return nil, err
		}
		if stream.PlaylistIdentity != nil || c.ProviderName != "" {
			c.ownerLabel = ownerNamed(Channel{Name: c.Name, ProviderName: c.ProviderName, Tidy: c.Tidy, Group: c.Group, TvgName: stream.TvgName, PlaylistIdentity: stream.PlaylistIdentity})
		}
		if stream.Look != nil {
			c.styleID = stream.Look.LookID
			c.reelID = stream.Look.ReelID
		}
		c.personal = stream.Personal != nil
		c.ArchiveDays = (Channel{ID: c.ID, StreamSources: stream.StreamSources, Archive: stream.Archive}).ArchiveDays()
		c.inputsKey = inputsSignature(Channel{StreamURL: stream.StreamURL, StreamSources: stream.StreamSources})
		c.numberKey = parseNumberKey(c.Number)
		out = append(out, c)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	// Natural channel number order, matching AllowedChannels across every
	// frontend, then source and ID.
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if cmp := a.numberKey.compare(b.numberKey); cmp != 0 {
			return cmp < 0
		}
		return channelTieLess(a, b)
	})
	s.summaryList, s.summaryRev, s.summaryClaimed = out, rev, display
	return out, nil
}

func (s *Service) channelSummaries(ctx context.Context) ([]ChannelSummary, error) {
	prevGroupRev, prevGroupIdx := s.getOwnerGroupCacheState()
	var rev int64
	var rawGroups, rules string
	labelRev := int64(-1)
	if lookup := s.tidyIndex.Load(); lookup != nil {
		labelRev = lookup.generation
	}
	if err := s.o.DB.QueryRowContext(ctx,
		`SELECT generation, CASE WHEN generation=? THEN '' ELSE COALESCE((SELECT data FROM livetv_owner_groups WHERE id=1),'[]') END,CASE WHEN generation=? THEN '' ELSE COALESCE((SELECT data FROM livetv_cleanup_rules WHERE id=1),'') END FROM livetv_channel_epoch WHERE id=1`,
		prevGroupRev, labelRev,
	).Scan(&rev, &rawGroups, &rules); err != nil {
		return nil, err
	}
	s.lineupMu.Lock()
	if s.lineupIndex != nil && s.lineupRev == rev {
		cached := s.lineupIndex
		s.lineupMu.Unlock()
		if prevGroupIdx == nil || rev != prevGroupRev {
			decoded, err := s.loadOwnerGroupIndexWithTargets(ctx, rev, rawGroups, targetsFromSummaries(cached))
			if err != nil {
				return nil, err
			}
			s.setOwnerGroupCacheState(rev, decoded)
		}
		return cached, nil
	}
	defer s.lineupMu.Unlock()
	if labelRev == rev {
		if err := s.o.DB.QueryRowContext(ctx, "SELECT COALESCE((SELECT data FROM livetv_cleanup_rules WHERE id=1),'')").Scan(&rules); err != nil {
			return nil, err
		}
	}
	out, err := s.summaryRows(ctx, rev, true)
	if err != nil {
		return nil, err
	}

	groupIdx := prevGroupIdx
	if groupIdx == nil || rev != prevGroupRev {
		var targets []channelRuleTarget
		if rawGroups != "[]" && rawGroups != "" {
			targets = targetsFromSummaries(out)
		}
		decoded, err := s.loadOwnerGroupIndexWithTargets(ctx, rev, rawGroups, targets)
		if err != nil {
			return nil, err
		}
		groupIdx = decoded
		s.setOwnerGroupCacheState(rev, groupIdx)
	}
	for i := range out {
		out[i].HiddenApps = groupIdx.effectiveHiddenAppsFor(out[i].SourceID, out[i].Group, out[i].ID, out[i].rawHiddenApps, out[i].ShownApps)
		if out[i].MergedInto == "" {
			for _, group := range groupIdx.groupMemberships(out[i].SourceID, out[i].Group, out[i].ID, true) {
				out[i].OwnerGroupIDs = append(out[i].OwnerGroupIDs, group.ID)
			}
		}
	}

	var labels *tidyLookup
	if rules != "" {
		var p tidyPolicy
		if err := json.Unmarshal([]byte(rules), &p); err != nil {
			return nil, err
		}
		labels, err = s.projectLabels(ctx, out, p)
		if err != nil {
			return nil, err
		}
		labels.generation = rev
		for i := range out {
			c := &out[i]
			c.labelChecked = true
			c.Tidy = labels.byID[c.ID]
			if t := c.Tidy; t != nil {
				if t.CleanName {
					c.Name, c.ProviderName = t.DisplayName, c.Name
				}
			}
		}
	}
	s.tidyIndex.Store(labels)
	s.tidyActive.Store(labels != nil)
	// Cache numeric/name/id/source orders once per lineup generation. Paging
	// never sorts 10,000 channels, and equal keys keep a stable ID tie-break.
	folded := make([]string, len(out))
	for i := range out {
		folded[i] = strings.ToLower(out[i].Name)
	}
	orders := map[string][]int{}
	for _, kind := range []string{"number", "source", "name", "id"} {
		order := make([]int, len(out))
		for i := range order {
			order[i] = i
		}
		switch kind {
		case "", "number":
			sort.SliceStable(order, func(i, j int) bool {
				a, b := out[order[i]], out[order[j]]
				if cmp := a.numberKey.compare(b.numberKey); cmp != 0 {
					return cmp < 0
				}
				return folded[order[i]] < folded[order[j]]
			})
		case "source":
			sort.SliceStable(order, func(i, j int) bool {
				a, b := out[order[i]], out[order[j]]
				if a.SourceID != b.SourceID {
					return a.SourceID < b.SourceID
				}
				return a.numberKey.compare(b.numberKey) < 0
			})
		case "name":
			sort.SliceStable(order, func(i, j int) bool {
				a, b := out[order[i]], out[order[j]]
				na, nb := folded[order[i]], folded[order[j]]
				if na != nb {
					return na < nb
				}
				return a.numberKey.compare(b.numberKey) < 0
			})
		case "id":
			sort.SliceStable(order, func(i, j int) bool {
				return out[order[i]].ID < out[order[j]].ID
			})
		}
		orders[kind] = order
	}
	s.lineupOrders = orders
	s.lineupIndex = out
	s.lineupRev = rev

	return out, nil
}

func summaryGuideSource(c ChannelSummary) string {
	if c.GuideSourceID != "" {
		return c.GuideSourceID
	}
	return c.SourceID
}

// summaryCovered reports a channel whose guide has something to come. One that
// isn't in ends has not been looked at, and only a mapping is known.
func summaryCovered(c ChannelSummary, ends map[guideKey]int64, now time.Time) bool {
	if c.Tidy != nil && c.Tidy.Event != nil {
		return true
	}
	if c.Kind == "virtual" {
		return true
	}
	if c.GuideID == "" {
		return false
	}
	end, looked := ends[guideKey{summaryGuideSource(c), c.GuideID}]
	return !looked || end > now.UnixMilli()
}

func channelCounts(all []ChannelSummary, ends map[guideKey]int64, now time.Time) ChannelCounts {
	var n ChannelCounts
	for _, c := range all {
		if c.MergedInto != "" {
			continue
		}
		n.All++
		if c.Enabled {
			n.Live++
		} else {
			n.Off++
		}
		if c.Favorite {
			n.Favorites++
		}
		switch c.Kind {
		case "virtual":
			n.Virtual++
		case "iptv":
			n.IPTV++
			if c.Enabled && !summaryCovered(c, ends, now) {
				n.Missing++
			}
		}
	}
	return n
}

func channelMatches(c ChannelSummary, q ChannelPageQuery, ends map[guideKey]int64, now time.Time, groupIdx *ownerGroupIndex) bool {
	if c.MergedInto != "" {
		return false
	}
	if q.Group != "" && c.Group != q.Group {
		return false
	}
	if q.OwnerGroup != "" && !groupIdx.inGroup(q.OwnerGroup, c.SourceID, c.Group, c.ID) {
		return false
	}
	if q.App != "" {
		if wantHidden, ok := strings.CutPrefix(q.App, "!"); ok {
			if !slices.Contains(c.HiddenApps, wantHidden) {
				return false
			}
		} else if slices.Contains(c.HiddenApps, q.App) {
			return false
		}
	}
	if q.Source != "" {
		if q.Source == "virtual" {
			if c.Kind != "virtual" {
				return false
			}
		} else if c.SourceID != q.Source {
			return false
		}
	}
	switch q.Filter {
	case "live":
		if !c.Enabled {
			return false
		}
	case "favorites":
		if !c.Favorite {
			return false
		}
	case "virtual":
		if c.Kind != "virtual" {
			return false
		}
	case "iptv":
		if c.Kind != "iptv" {
			return false
		}
	case "missing":
		if !c.Enabled || c.Kind != "iptv" || summaryCovered(c, ends, now) {
			return false
		}
	case "off":
		if c.Enabled {
			return false
		}
	}
	if needle := strings.ToLower(strings.TrimSpace(q.Q)); needle != "" {
		if !strings.Contains(strings.ToLower(c.Number+" "+c.Name+" "+c.Group), needle) && !(automaticName(c.Tidy) && strings.Contains(strings.ToLower(c.ProviderName), needle)) && !channelMatchesText(c.Name, c.Number, c.Group, needle) {
			return false
		}
	}
	return true
}

func channelGroups(all []ChannelSummary, order []int) []ChannelGroup {
	out := []ChannelGroup{}
	for i, at := range order {
		c := all[at]
		key := "virtual"
		kind := "virtual"
		if c.Kind != "virtual" {
			key = "src-" + c.SourceID
			kind = "iptv"
		}
		if len(out) == 0 || out[len(out)-1].Key != key {
			out = append(out, ChannelGroup{Key: key, SourceID: c.SourceID, Kind: kind, Start: i})
		}
		out[len(out)-1].Count++
	}
	return out
}

func nextChannelNumber(all []ChannelSummary) string {
	max := 0
	for _, c := range all {
		if c.MergedInto != "" {
			continue
		}
		if n, err := strconv.ParseFloat(c.Number, 64); err == nil && int(n) > max {
			max = int(n)
		}
	}
	return strconv.Itoa(max + 1)
}

// ChannelPage returns one page of full channel records for the console list
// and guide, plus the totals and groups the page needs to lay out the rest.
func (s *Service) ChannelPage(ctx context.Context, q ChannelPageQuery) (ChannelPage, error) {
	// Builds or refreshes the immutable lineup index read under lineupMu below.
	if _, err := s.channelSummaries(ctx); err != nil {
		return ChannelPage{}, err
	}
	_, groupIdx := s.getOwnerGroupCacheState()
	ends, err := s.knownGuideEnds(ctx)
	if err != nil {
		return ChannelPage{}, err
	}
	now := s.o.Now()
	if q.Limit <= 0 {
		q.Limit = channelPageDefault
	}
	if q.Limit > channelPageMax {
		q.Limit = channelPageMax
	}
	if q.Offset < 0 {
		q.Offset = 0
	}
	kind := q.Sort
	if kind == "" {
		kind = "number"
	}
	s.lineupMu.Lock()
	candidates := s.lineupOrders[kind]
	// A concurrent generation rebuild may replace the cache after our index
	// read. Re-read the matching immutable index and its order together.
	all := s.lineupIndex
	if candidates == nil {
		candidates = s.lineupOrders["number"]
	}
	s.lineupMu.Unlock()
	order := make([]int, 0, len(candidates))
	for _, i := range candidates {
		if channelMatches(all[i], q, ends, now, groupIdx) {
			order = append(order, i)
		}
	}
	start := min(q.Offset, len(order))
	end := min(start+q.Limit, len(order))
	page := ChannelPage{
		Channels:   []Channel{},
		Total:      len(order),
		Counts:     channelCounts(all, ends, now),
		Groups:     channelGroups(all, order),
		Coverage:   map[string]bool{},
		NextNumber: nextChannelNumber(all),
	}
	ids := make([]string, 0, end-start)
	for _, at := range order[start:end] {
		c := all[at]
		ids = append(ids, c.ID)
		page.Coverage[c.ID] = c.Kind == "virtual" || summaryCovered(c, ends, now)
	}
	full, err := s.channelsByIDs(ctx, ids)
	if err != nil {
		return ChannelPage{}, err
	}
	for _, at := range order[start:end] {
		c := all[at]
		// A concurrent delete can leave a summary without its row. Keep the
		// slice aligned for the client rather than shifting later rows.
		v, ok := full[c.ID]
		if !ok {
			v = channelFromSummary(c)
		}
		v.HiddenApps = groupIdx.effectiveHiddenApps(v)
		v.Health, v.Failing = s.channelHealth(v), s.channelFailing(v)
		page.Channels = append(page.Channels, v)
	}
	return page, nil
}

// channelsByIDs reads the full records for a page, in chunks that SQLite's
// bind-variable limit allows.
func (s *Service) channelsByIDs(ctx context.Context, ids []string) (map[string]Channel, error) {
	return s.channelsWithGuides(ctx, ids, s.readChannelsByIDs)
}

func (s *Service) channelsWithGuides(ctx context.Context, ids []string, read func(context.Context, []string, map[string]Channel) (map[string]Channel, error)) (map[string]Channel, error) {
	out := make(map[string]Channel, len(ids))
	pending := make([]string, 0, len(ids))
	s.virtualGuide.mu.RLock()
	for _, id := range ids {
		if entry := s.virtualGuide.entries[id]; entry != nil {
			out[id] = entry.channel
		} else {
			pending = append(pending, id)
		}
	}
	s.virtualGuide.mu.RUnlock()
	if len(pending) == 0 {
		return out, nil
	}
	return read(ctx, pending, out)
}

func (s *Service) readChannelsByIDs(ctx context.Context, ids []string, out map[string]Channel) (map[string]Channel, error) {
	rows, err := s.readRawChannelsByIDs(ctx, ids, out)
	if err != nil {
		return nil, err
	}
	return rows, s.presentLabels(ctx, rows)
}
func (s *Service) readRawChannelsByIDs(ctx context.Context, ids []string, out map[string]Channel) (map[string]Channel, error) {
	dialect := store.DialectOf(s.o.DB)
	for batch := range slices.Chunk(ids, channelPageChunk) {
		var query string
		var args []any
		if dialect == store.Postgres {
			payload, err := json.Marshal(batch)
			if err != nil {
				return nil, err
			}
			// Keep the requested IDs on the outside of primary-key lookups.
			// PostgreSQL can scan the lineup for an equivalent IN predicate.
			query = `SELECT c.id, c.data
				FROM (SELECT DISTINCT value AS id FROM json_array_elements_text(CAST(? AS json))) wanted
				CROSS JOIN LATERAL (
					SELECT id, data FROM livetv_channels WHERE id=wanted.id LIMIT 1
				) c`
			args = []any{string(payload)}
		} else {
			vela := core.LiveApp(ctx) == "vela"
			mark := "?"
			if vela {
				mark = "(?)"
			}
			marks := make([]string, 0, len(batch))
			args = make([]any, 0, len(batch))
			for _, id := range batch {
				marks = append(marks, mark)
				args = append(args, id)
			}
			if vela {
				// Vela bootstrap can scan the lineup with a large IN list on SQLite.
				// Drive the join from the page keys and look up each primary key.
				query = `WITH wanted(id) AS (VALUES ` + strings.Join(marks, ",") + `)
					SELECT c.id, c.data FROM (SELECT DISTINCT id FROM wanted) AS w
					CROSS JOIN livetv_channels AS c ON c.id = w.id`
			} else {
				query = `SELECT id, data FROM livetv_channels WHERE id IN (` + strings.Join(marks, ",") + `)`
			}
		}
		rows, err := store.QueryRead(ctx, store.CatalogueReader(ctx, s.o.DB), query, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			var b []byte
			if err = rows.Scan(&id, &b); err != nil {
				rows.Close()
				return nil, err
			}
			var c Channel
			if c, err = s.records.unpack(id, b); err != nil {
				rows.Close()
				return nil, err
			}
			out[id] = c
		}
		if err = rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}

// virtualChannels returns only virtual channels' full records. The scheduler
// only needs those; loading 157k IPTV rows every 30 seconds was pure waste.
func (s *Service) virtualChannels(ctx context.Context) ([]Channel, error) {
	all, err := s.channelSummaries(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0)
	for _, c := range all {
		if c.Kind == "virtual" {
			ids = append(ids, c.ID)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	full, err := s.channelsWithGuides(ctx, ids, s.ownChannels)
	if err != nil {
		return nil, err
	}
	out := make([]Channel, 0, len(ids))
	for _, c := range all {
		if c.Kind == "virtual" {
			if v, ok := full[c.ID]; ok {
				out = append(out, v)
			}
		}
	}
	return out, nil
}

// StyleChannelIDs reads the invalidated lineup index, never programme payloads.
func (s *Service) StyleChannelIDs(ctx context.Context) (map[string][]string, error) {
	channels, err := s.channelSummaries(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for _, c := range channels {
		id := c.styleID
		if id != "" {
			out[id] = append(out[id], c.ID)
		}
	}
	return out, nil
}

func (s *Service) ReelChannelIDs(ctx context.Context) (map[string][]string, error) {
	channels, err := s.channelSummaries(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for _, c := range channels {
		if c.reelID != "" {
			out[c.reelID] = append(out[c.reelID], c.ID)
		}
	}
	return out, nil
}
