package plex

import (
	"cmp"
	"context"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

var playlistSortDefs = []sortDef{{"titleSort", "Name", "asc"}, {"addedAt", "Date Added", "desc"}, {"lastViewedAt", "Last Played", "desc"}, {"viewCount", "Play Count", "desc"}, {"duration", "Duration", "desc"}, {"mediaCount", "Item Count", "desc"}}

func playlistSorts(active string, enabled bool) []model.Sort {
	key, dir := parseSortParam(active)
	var out []model.Sort
	for _, d := range playlistSortDefs {
		row := model.Sort{Key: d.key, DescKey: d.key + ":desc", Title: d.title, DefaultDirection: d.defDir}
		if d.key == "titleSort" {
			row.Default = "asc"
		}
		row.Active = model.Ptr(enabled && (key == d.key || key == "" && d.key == "titleSort"))
		if *row.Active {
			if dir == "" {
				dir = d.defDir
			}
			row.ActiveDirection = dir
		}
		out = append(out, row)
	}
	return out
}

func playlistMeta(r *http.Request) *model.Meta {
	q := r.URL.Query()
	keep := url.Values{}
	for _, key := range []string{"playlistType", "sectionID", "type"} {
		if q.Has(key) {
			keep[key] = q[key]
		}
	}
	key := r.URL.Path
	if enc := keep.Encode(); enc != "" {
		key += "?" + enc
	}
	return &model.Meta{Type: []model.MetaType{{Key: key, Type: "playlist", Title: "Playlists", Active: r.URL.Path == "/playlists", Sort: playlistSorts(q.Get("sort"), r.URL.Path == "/playlists")}}}
}

func (s *Server) handlePlaylistSorts(w http.ResponseWriter, r *http.Request) {
	mc := &model.MediaContainer{}
	for _, d := range playlistSortDefs {
		mc.Directory = append(mc.Directory, model.Directory{Key: d.key, Title: d.title})
	}
	mc.Size = len(mc.Directory)
	s.write(w, r, mc)
}

func (s *Server) playlistListingMetadata(ctx context.Context, pl *frontend.Playlist) model.Metadata {
	var st frontend.WatchStatus
	var hasState bool
	pr := FromContext(ctx)
	if s.state() != nil && pr != nil && pr.User != nil {
		if loaded, err := s.state().Get(ctx, pr.User.ID, pl.Key); err == nil {
			st, hasState = loaded, true
		}
	}
	return s.playlistListingMetadataWithState(ctx, pl, s.playlistType(ctx, pl), st, hasState, s.playlistRuntimeRows(ctx, pl.Items))
}

func (s *Server) playlistListingMetadataWithState(ctx context.Context, pl *frontend.Playlist, playlistType string, st frontend.WatchStatus, hasState bool, known map[frontend.RatingKey]frontend.Title) model.Metadata {
	md := s.playlistMetadataOfType(ctx, pl, playlistType, known)
	md.ViewCount = 1
	md.LastViewedAt = md.AddedAt
	if hasState && (!st.UpdatedAt.IsZero() || st.ViewCount > 0 || !st.LastViewedAt.IsZero()) {
		md.ViewCount = st.ViewCount
		md.LastViewedAt = unixOrZero(st.LastViewedAt)
		md.ViewOffset = st.ViewOffset.Milliseconds()
		md.UserRating = st.UserRating
		md.LastRatedAt = unixOrZero(st.LastRatedAt)
	}
	return md
}

// These parameters are parsed even on endpoints which ignore their values.
func playlistQueryStatus(q url.Values, items bool) int {
	if q.Has("parentIndex") {
		return 500
	}
	for _, key := range []string{"limit", "parent"} {
		if q.Has(key) {
			if _, err := strconv.Atoi(q.Get(key)); err != nil {
				return 500
			}
		}
	}
	if q.Has("resolution") {
		for _, v := range strings.Split(q.Get("resolution"), ",") {
			switch v {
			case "sd", "480", "576", "720", "1080", "2k", "4k", "8k":
			default:
				return 500
			}
		}
	}
	if q.Has("type") {
		if _, err := strconv.Atoi(q.Get("type")); err != nil {
			if items {
				return 400
			}
			return 500
		}
	}
	if v := q.Get("sort"); v != "" {
		for _, part := range strings.Split(v, ",") {
			key, dir := parseSortParam(part)
			good := false
			for _, d := range playlistSortDefs {
				if key == d.key {
					good = true
				}
			}
			if items {
				for _, d := range sortDefs {
					if key == d.key {
						good = true
					}
				}
			}
			if !good || dir != "" && dir != "asc" && dir != "desc" {
				return 500
			}
		}
	}
	return 0
}

func (s *Server) writePlaylistListing(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	pr := FromContext(ctx)
	q := r.URL.Query()
	if status := playlistQueryStatus(q, false); status != 0 {
		writeHTTPError(w, status)
		return
	}
	mc := &model.MediaContainer{}
	if q.Get("includeMeta") == "1" {
		mc.Meta = playlistMeta(r)
	}
	var rows []model.Metadata
	allowedType := func(typ string) bool {
		return q.Get("playlistType") == "" || slices.Contains(strings.Split(q.Get("playlistType"), ","), typ)
	}
	allowedKind := !q.Has("type") || q.Get("type") == "15" || q.Get("type") == "-1"
	titleContains := func(title string) bool {
		return strings.Contains(strings.ToLower(title), strings.ToLower(q.Get("title")))
	}
	if s.playlists() != nil && pr.User != nil {
		pls, err := s.playlists().List(ctx, pr.User.ID)
		if err != nil {
			s.writeErr(w, r, err)
			return
		}
		// Resolve explicit playlist members in batches for section and type filters.
		var keys []frontend.RatingKey
		var playlistKeys []frontend.RatingKey
		for i := range pls {
			if pls[i].UserID == pr.User.ID {
				keys = append(keys, pls[i].Items...)
				playlistKeys = append(playlistKeys, pls[i].Key)
			}
		}
		pluginTitles := s.playlistPluginTitles(ctx, keys)
		known := s.playlistRuntimeRows(ctx, keys)
		if known == nil {
			known = make(map[frontend.RatingKey]frontend.Title, len(pluginTitles))
		}
		for key, title := range pluginTitles {
			known[key] = title
		}
		var entrySecs map[frontend.RatingKey]Section
		if section := q.Get("sectionID"); section != "" {
			entrySecs = s.playlistEntrySections(withPreferredSections(ctx, sectionIDList(section)...), keys, pluginTitles)
		}
		tracks := s.playlistTrackTypes(ctx, pluginTitles)
		var states map[frontend.RatingKey]frontend.WatchStatus
		if len(playlistKeys) > 0 && s.state() != nil {
			states, _ = s.state().GetMany(ctx, pr.User.ID, playlistKeys)
		}
		for i := range pls {
			pl := &pls[i]
			if pl.UserID != pr.User.ID {
				continue
			}
			typ := playlistMembershipType(pl.Items, tracks)
			if smartAudioSection(pl.SmartURI) != 0 {
				typ = "audio"
			}
			if !allowedKind || !allowedType(typ) {
				continue
			}
			if q.Get("smart") == "1" && !pl.Smart || q.Get("smart") == "0" && pl.Smart {
				continue
			}
			if !titleContains(pl.Title) {
				continue
			}
			if section := q.Get("sectionID"); section != "" && !s.playlistInSection(pl, section, entrySecs) {
				continue
			}
			st, hasState := states[pl.Key]
			rows = append(rows, s.playlistListingMetadataWithState(ctx, pl, typ, st, hasState, known))
		}
	}
	if allowedKind && allowedType("audio") && q.Get("smart") != "1" {
		sections := sectionIDList(q.Get("sectionID"))
		for _, sec := range s.userSections(pr.User) {
			if string(sec.Type) != plexBaseArtist || q.Get("sectionID") != "" && !slices.Contains(sections, sec.ID) {
				continue
			}
			for _, level := range sec.ListLevels {
				page, err := s.exp().LibraryItems(ctx, pr.User, plexDevice(pr), sec.IDString(), frontend.ItemQuery{
					Level: level, Limit: maxExpand, NoTotal: true, SuppressExpand: true, PluginScanLimit: maxExpand,
				})
				if err != nil {
					s.writeErr(w, r, err)
					return
				}
				for _, title := range page.Items {
					if kindTypeForBase(plexBaseArtist, string(title.Type), &title) == "playlist" && titleContains(title.Title) {
						rows = append(rows, s.metadata(ctx, pr, &title, renderOpts{storedOnly: true}))
					}
				}
			}
		}
	}
	key, dir := parseSortParam(q.Get("sort"))
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		order := 0
		switch key {
		case "mediaCount":
			order = *a.LeafCount - *b.LeafCount
		case "duration":
			if a.Duration < b.Duration {
				order = -1
			} else if a.Duration > b.Duration {
				order = 1
			}
		case "addedAt":
			if a.AddedAt < b.AddedAt {
				order = -1
			} else if a.AddedAt > b.AddedAt {
				order = 1
			}
		case "lastViewedAt":
			if a.LastViewedAt < b.LastViewedAt {
				order = -1
			} else if a.LastViewedAt > b.LastViewedAt {
				order = 1
			}
		case "viewCount":
			order = a.ViewCount - b.ViewCount
		default:
			if key == "" && *a.Smart != *b.Smart {
				return *a.Smart
			}
			order = strings.Compare(strings.ToLower(cmp.Or(a.TitleSort, a.Title)), strings.ToLower(cmp.Or(b.TitleSort, b.Title)))
		}
		if order == 0 {
			return a.RatingKey < b.RatingKey
		}
		if dir == "desc" {
			return order > 0
		}
		return order < 0
	})
	total := len(rows)
	lo, hi := pr.window(total)
	mc.Metadata = rows[lo:hi]
	mc.Size = len(mc.Metadata)
	if pr.HasPage {
		mc.SetPage(lo, total)
	}
	s.write(w, r, mc)
}

func playlistKeyMediaType(key frontend.RatingKey) frontend.MediaType {
	if key.Kind() == frontend.KindMovie {
		return frontend.TypeMovie
	}
	return frontend.TypeShow
}

func playlistItemsMeta(r *http.Request, types map[frontend.MediaType]bool) *model.Meta {
	q := r.URL.Query()
	selected := q.Get("type")
	base := r.URL.Path
	out := &model.Meta{Type: []model.MetaType{{Key: base, Type: "mixed", Title: "All", Active: selected == "" || selected == "-1"}}}
	for _, tab := range []struct {
		t     frontend.MediaType
		title string
	}{{frontend.TypeMovie, "Movies"}, {frontend.TypeEpisode, "Episodes"}, {frontend.TypeSeason, "Seasons"}, {frontend.TypeShow, "TV Shows"}} {
		if !types[tab.t] {
			continue
		}
		number := strconv.Itoa(typeNumber(tab.t))
		out.Type = append(out.Type, model.MetaType{Key: base + "?type=" + number, Type: string(tab.t), Title: tab.title, Active: selected == number})
	}
	return out
}

// playlistRows is one page of a stored playlist's items: the window's
// rendered rows, and the totals the container reports for every item.
type playlistRows struct {
	rows         []model.Metadata
	total, lo    int
	durationSec  int64 // the sum of every item's duration in whole seconds
	types        map[frontend.MediaType]bool
	playlistType string
}

type playlistTitleRowsCatalog interface {
	PlaylistTitleRows(context.Context, []frontend.RatingKey, frontend.TitleFacts) (map[frontend.RatingKey]frontend.Title, error)
	frontend.CachedTitleBatchReader
}

func (s *Server) storedPlaylistTitles(ctx context.Context, pr *Request, keys []frontend.RatingKey, cat playlistTitleRowsCatalog) ([]frontend.Title, error) {
	var catalogue, plugin []frontend.RatingKey
	for _, key := range keys {
		if s.isExpKindKey(key) {
			plugin = append(plugin, key)
		} else {
			catalogue = append(catalogue, key)
		}
	}
	vis := s.visibilityCtx(ctx)
	rows, err := cat.PlaylistTitleRows(ctx, catalogue, vis.TitleFacts(pr.User))
	if err != nil {
		return nil, err
	}
	pluginRows := s.kindItemsBatch(ctx, pr, plugin)
	titles := make([]frontend.Title, 0, len(keys))
	for _, key := range keys {
		row, ok := rows[key]
		if s.isExpKindKey(key) {
			row, ok = pluginRows[key]
		}
		if ok {
			titles = append(titles, row)
		}
	}
	return s.visibleTitlesWithCtx(ctx, vis, pr.User, titles), nil
}

// playlistItemRows lists a playlist's items and renders only the page the
// client asked for: a 3000-item playlist read 50 at a time renders 50 rows,
// not every item for each page.
func (s *Server) playlistItemRows(ctx context.Context, pr *Request, pl *frontend.Playlist, q url.Values) (playlistRows, error) {
	ctx = frontend.WithCatalogViewer(ctx, pr.User)
	var titles []frontend.Title
	catalogue, compact := s.catalog().(playlistTitleRowsCatalog)
	compact = compact && pl.SmartURI == ""
	if pl.SmartURI != "" {
		all := *pr
		all.HasPage, all.Start, all.Size = true, 0, maxExpand
		var err error
		titles, _, _, err = s.smartPlaylistBrowse(ctx, &all, pl.SmartURI)
		if err != nil {
			return playlistRows{}, err
		}
	} else if compact {
		var err error
		titles, err = s.storedPlaylistTitles(ctx, pr, pl.Items, catalogue)
		if err != nil {
			return playlistRows{}, err
		}
	} else {
		titles = s.visibleTitlesWithCtx(ctx, s.visibilityCtx(ctx), pr.User, s.getTitles(ctx, pl.Items))
	}
	types := map[frontend.MediaType]bool{}
	for _, t := range titles {
		typ := frontend.MediaType(s.plexTypeFor(ctx, &t))
		types[typ] = true
		if typ == frontend.TypeEpisode {
			types[frontend.TypeSeason] = true
			types[frontend.TypeShow] = true
		}
	}
	want := typeFromParam(q.Get("type"))
	unknown := q.Has("type") && want == "" && q.Get("type") != "-1"
	// Resolve parent identities once, retaining first appearance rather than sorting membership.
	selected := make([]frontend.Title, 0, len(titles))
	seen := map[frontend.RatingKey]bool{}
	var parentKeys []frontend.RatingKey
	for _, t := range titles {
		if unknown {
			continue
		}
		typ := frontend.MediaType(s.plexTypeFor(ctx, &t))
		if typ == frontend.TypeEpisode && (want == frontend.TypeShow || want == frontend.TypeSeason) {
			key := t.ShowKey
			if want == frontend.TypeSeason {
				key = titleParent(&t)
			}
			if seen[key] {
				continue
			}
			seen[key] = true
			if compact && !s.isExpKindKey(key) {
				parentKeys = append(parentKeys, key)
				selected = append(selected, frontend.Title{Key: key})
				continue
			}
			if parent, err := s.metadataTitle(ctx, pr, key); err == nil {
				selected = append(selected, *parent)
			}
		} else if want == "" || want == typ {
			selected = append(selected, t)
		}
	}
	if len(parentKeys) > 0 {
		parents, err := catalogue.PlaylistTitleRows(ctx, parentKeys, s.visibilityCtx(ctx).TitleFacts(pr.User))
		if err != nil {
			return playlistRows{}, err
		}
		resolved := selected[:0]
		for _, t := range selected {
			if t.Type != "" {
				resolved = append(resolved, t)
			} else if parent, ok := parents[t.Key]; ok {
				resolved = append(resolved, parent)
			}
		}
		selected = resolved
	}
	// Reuse SQL browse predicates with an explicit key bound. This cannot scan the
	// library; the stored list is the only candidate set, and its order is restored.
	filterQuery := url.Values{}
	for key, vals := range q {
		switch key {
		case "sort", "limit", "type", "includeMeta", "X-Plex-Container-Start", "X-Plex-Container-Size":
			continue
		}
		if !queryParamIgnored(key) {
			filterQuery[key] = vals
		}
	}
	if len(filterQuery) > 0 && len(selected) > 0 {
		allowed := map[frontend.RatingKey]bool{}
		groups := map[frontend.MediaType][]frontend.RatingKey{}
		for _, t := range selected {
			groups[t.Type] = append(groups[t.Type], t.Key)
		}
		for typ, keys := range groups {
			sec, ok := s.sectionFor(typ)
			if !ok {
				continue
			}
			br := s.parseBrowse(ctx, sec, typ, pr.User, filterQuery, filterQuery.Encode())
			br.q.Filter.IncludeKeys = keys
			br.q.Limit = maxExpand
			page, err := s.catalog().Browse(ctx, br.q)
			if err != nil {
				return playlistRows{}, err
			}
			for _, t := range page.Items {
				allowed[t.Key] = true
			}
		}
		kept := selected[:0]
		for _, t := range selected {
			if allowed[t.Key] {
				kept = append(kept, t)
			}
		}
		selected = kept
	}
	// Duplicate plain members retain their distinct stable item identities.
	ids := map[frontend.RatingKey][]int64{}
	for i, key := range pl.Items {
		id := int64(i + 1)
		if i < len(pl.ItemIDs) {
			id = pl.ItemIDs[i]
		}
		ids[key] = append(ids[key], id)
	}
	itemIDs := make([]int64, len(selected))
	if pl.SmartURI == "" && want != frontend.TypeShow && want != frontend.TypeSeason {
		for i := range selected {
			if q := ids[selected[i].Key]; len(q) > 0 {
				itemIDs[i], ids[selected[i].Key] = q[0], q[1:]
			}
		}
	}
	playlistType := "video"
	if len(types) == 1 && types[plexBaseTrack] {
		playlistType = "audio"
	}
	out := playlistRows{total: len(selected), types: types, playlistType: playlistType}
	lo, hi := pr.window(len(selected))
	out.lo = lo
	page := selected[lo:hi]
	if compact && len(page) > 0 {
		// Membership decisions used partial rows. Only the page needs artwork,
		// credits and other presentation fields.
		details, err := catalogue.CachedGetMany(ctx, titleKeys(page))
		if err != nil {
			return playlistRows{}, err
		}
		page = append([]frontend.Title(nil), page...)
		for i := range page {
			if t, ok := details[page[i].Key]; ok {
				page[i] = t
			}
		}
	}
	if len(selected) > 0 {
		// As the full render was: an empty window of a non-empty list is an
		// empty, not absent, row list.
		out.rows = make([]model.Metadata, len(page))
	}
	state := s.stateFor(ctx, pr, page)
	// Each row's Playable check (resumed tracks) reads its series from one
	// batch of rows.
	ctx = s.withSeriesRows(ctx, pr.User, page)
	ctx = s.withCachedPlexMeta(ctx, page)
	var slotPage *slotMediaPage
	if len(page) > 1 {
		slotPage = &slotMediaPage{}
	}
	for i := range page {
		md := &out.rows[i]
		s.metadataInto(ctx, pr, &page[i], renderOpts{media: true, state: state, slotPage: slotPage}, md)
		if id := itemIDs[lo+i]; id != 0 {
			md.PlaylistItemID = id
		}
	}
	s.finishSlotPage(ctx, pr, slotPage)
	// Off-page entries contribute their stored runtime without loading media.
	for i, title := range selected {
		if i >= lo && i < hi && out.rows[i-lo].Duration > 0 {
			out.durationSec += out.rows[i-lo].Duration / 1000
		} else if title.Runtime > 0 {
			out.durationSec += ms(title.Runtime) / 1000
		} else {
			out.durationSec += s.playlistDuration([]frontend.RatingKey{title.Key}) / 1000
		}
	}
	return out, nil
}

func playlistHasItemFilters(q url.Values) bool {
	for key := range q {
		switch key {
		case "sort", "limit", "type", "includeMeta", "X-Plex-Container-Start", "X-Plex-Container-Size":
			continue
		default:
			if !strings.HasPrefix(key, "X-Plex-") {
				return true
			}
		}
	}
	return false
}

func (s *Server) smartPlaylistSQLAvailable() bool {
	c, ok := s.catalog().(frontend.SQLPlaylistBrowseCatalog)
	return ok && c.BrowsePlaylistInSQL()
}

func (s *Server) writeSmartPlaylistItems(w http.ResponseWriter, r *http.Request, pl *frontend.Playlist) {
	ctx := r.Context()
	pr := FromContext(ctx)
	q := r.URL.Query()
	source, err := s.smartPlaylistRequest(ctx, pr, pl.SmartURI)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	if source.invalidSort {
		writeHTTPError(w, 500)
		return
	}
	if source.none {
		source.q.Filter.IncludeKeys = []frontend.RatingKey{}
	}
	if source.unwatched != nil || source.inProgress != nil || source.lastViewedAfter > 0 || source.lastViewedBefore > 0 {
		uid := int64(0)
		if pr.User != nil && s.state() != nil {
			uid = pr.User.ID
		}
		state := frontend.FilterGroup{UserID: uid, Unwatched: source.unwatched, InProgress: source.inProgress, LastViewedAfter: source.lastViewedAfter, LastViewedBefore: source.lastViewedBefore}
		if source.q.Filter.Group == nil {
			source.q.Filter.Group = &state
		} else {
			source.q.Filter.Group = &frontend.FilterGroup{Operator: "and", Children: []frontend.FilterGroup{*source.q.Filter.Group, state}}
		}
	}
	if source.sortLastViewed {
		source.q.SortLastViewed = true
		source.q.Desc = source.lastViewedDesc
		if pr.User != nil && s.state() != nil {
			source.q.SortViewerID = pr.User.ID
		}
	}

	if pr.User != nil && source.q.Filter.Type == frontend.TypeEpisode {
		policy := frontend.Filter{MaxContentRating: pr.User.MaxContentRating, SaferPlexRating: s.needPlexRatingFilter(pr.User)}
		if blocks, ok := s.policy().(frontend.BrowseBlocksPolicy); ok {
			policy.ExcludeGenres, policy.ExcludeKeywords = blocks.BrowseBlocks(pr.User)
		}
		if share, ok := s.policy().(frontend.BrowseShareFilterPolicy); ok {
			policy, _ = s.exp().MergeShareFilter(policy, share.BrowseShareFilter(pr.User, frontend.TypeEpisode))
		}
		source.q.Filter.ChildVisibility = &policy
	}
	typ := source.q.Filter.Type
	if q.Has("type") && q.Get("type") != "-1" {
		typ = typeFromParam(q.Get("type"))
		if typ == "" {
			s.write(w, r, &model.MediaContainer{})
			return
		}
	}
	sec, _ := s.sectionFor(typ)
	filters := url.Values{}
	for key, val := range q {
		switch key {
		case "sort", "limit", "type":
			continue
		}
		filters[key] = val
	}
	outer := s.parseBrowse(ctx, sec, typ, pr.User, filters, filters.Encode())
	outer.q.PlaylistSource = &source.q
	outer.q.PlaylistSourceLimit = source.limit
	titles, total, offset, err := s.browse(ctx, pr, outer)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	storedOnly := typ == frontend.TypeEpisode
	sqlAvailability, _ := s.catalog().(frontend.SQLAvailabilityCatalog)
	rows := s.renderTitles(ctx, pr, titles, renderOpts{media: true, storedOnly: storedOnly, availabilityInSQL: sqlAvailability != nil && sqlAvailability.BrowseAvailabilityInSQL()})
	mc := &model.MediaContainer{RatingKey: pl.Key.String(), Title1: pl.Title, PlaylistType: "video", Smart: model.Ptr(true), LeafCount: model.Ptr(total), Metadata: rows, Size: len(rows)}
	if total > 0 || pl.PosterTag != "" {
		mc.Composite = playlistComposite(pl)
	}
	for _, md := range rows {
		mc.Duration += md.Duration / 1000
	}
	if q.Get("includeMeta") == "1" {
		types := map[frontend.MediaType]bool{source.q.Filter.Type: true}
		if source.q.Filter.Type == frontend.TypeEpisode {
			types[frontend.TypeShow] = true
			types[frontend.TypeSeason] = true
		}
		mc.Meta = playlistItemsMeta(r, types)
	}
	if pr.HasPage {
		mc.SetPage(offset, total)
	}
	s.write(w, r, mc)
}
