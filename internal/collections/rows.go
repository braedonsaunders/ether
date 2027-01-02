package collections

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
)

// rowItems is how many titles a collection row carries per media type.
const rowItems = 24

// rowPageKeys caps keys for a Home or section shelf. Mixed collections keep up
// to rowItems movies and up to rowItems shows so neither section's shelf is
// starved when the other media type clusters near the front of the list.
func rowPageKeys(keys []core.RatingKey, mediaType string) ([]core.RatingKey, bool) {
	if mediaType != MediaMixed {
		if len(keys) <= rowItems {
			return keys, false
		}
		return keys[:rowItems], true
	}
	var movies, shows, other int
	var dropped bool
	out := make([]core.RatingKey, 0, min(len(keys), rowItems*3))
	for _, k := range keys {
		switch k.Kind() {
		case core.KindMovie:
			if movies >= rowItems {
				dropped = true
				continue
			}
			movies++
		case core.KindShow:
			if shows >= rowItems {
				dropped = true
				continue
			}
			shows++
		default:
			if other >= rowItems {
				dropped = true
				continue
			}
			other++
		}
		out = append(out, k)
	}
	return out, dropped
}

// homeRowWait bounds how long a single collection row may block a page's
// row assembly before its build finishes in the background.
var homeRowWait = 500 * time.Millisecond

// previewRowWait is the same for the console's preview, which has no next read that
// would bring a row left out. It only ends a read that hangs.
const previewRowWait = 30 * time.Second

// rowWait is how long this request waits for one row.
func rowWait(ctx context.Context) time.Duration {
	if core.UnhurriedRows(ctx) && core.PublishedCollectionReads(ctx) {
		return previewRowWait
	}
	return homeRowWait
}

// LayoutRow serves a collection or plugin list a Recommendations page
// places as a row: a collection by public id, or a plugin list by
// core.PluginListRowID, read directly with no collection behind it.
// Private ownership and viewer content limits apply; the page row supplies
// placement and schedule.
func (s *Service) LayoutRow(ctx context.Context, user *core.User, hc core.HubContext, id string) (*core.CollectionRow, error) {
	if strings.HasPrefix(strings.TrimSpace(id), "plugin:") {
		return s.pluginListRow(ctx, user, id)
	}
	row, err := s.notedRow(ctx, id)
	if err != nil {
		return nil, err
	}
	return s.layoutStoredRow(ctx, user, row)
}

// LayoutRowsMaterialized reports whether LayoutMaterializedRow serves all of these. One it
// can't serve sends the whole page another way, and then none of the others is read here.
func (s *Service) LayoutRowsMaterialized(ctx context.Context, ids []string) bool {
	for _, id := range ids {
		if strings.HasPrefix(id, "plugin:") {
			return false
		}
		row, err := s.notedRow(ctx, id)
		if err != nil && !errors.Is(err, core.ErrNotFound) || err == nil && !materialized(row) {
			return false
		}
	}
	return true
}

func materialized(row *specRow) bool {
	if row.spec.Refresh == RefreshLive || row.partialBuild || row.lastBuilt.IsZero() || row.buildHash == "" {
		return false
	}
	_, dynamic := etherSource(row.spec)
	return !dynamic && !rowNeedsPluginServing(row.spec)
}

// LayoutMaterializedRow serves complete, scheduled membership directly. Live
// and partial collections still use the placed-row refresh path, which can
// do source work that a client read cannot do.
func (s *Service) LayoutMaterializedRow(ctx context.Context, user *core.User, id string) (*core.CollectionRow, bool) {
	if strings.HasPrefix(id, "plugin:") {
		return nil, false
	}
	row, err := s.notedRow(ctx, id)
	if errors.Is(err, core.ErrNotFound) {
		return nil, true
	}
	if err != nil || !materialized(row) {
		return nil, false
	}
	if !visible(row, user) {
		return nil, true
	}
	out, err := s.layoutStoredRow(core.WithPublishedCollectionReads(core.WithLocalResponse(ctx)), user, row)
	return out, err == nil
}

func (s *Service) layoutStoredRow(ctx context.Context, user *core.User, row *specRow) (*core.CollectionRow, error) {
	if !visible(row, user) {
		return nil, core.ErrNotFound
	}
	keys, err := s.layoutRowKeys(ctx, user, row, rowItems+1)
	if err != nil {
		return nil, err
	}
	return buildLayoutRow(ctx, row, keys, func(ctx context.Context, keys []core.RatingKey) ([]core.Title, error) {
		if titles, ok := sharedRowTitles(ctx, keys); ok {
			return titles, nil
		}
		return s.memberTitles(ctx, keys, false)
	})
}

// layoutRowKeys lists the row's members in order. A plain collection, and one
// that is read from its beginning, reads only the first limit keys; any other
// one hydrates and filters its whole list.
func (s *Service) layoutRowKeys(ctx context.Context, user *core.User, row *specRow, limit int) ([]core.RatingKey, error) {
	rctx, rcancel := context.WithTimeout(ctx, rowWait(ctx))
	defer rcancel()
	_, hasScopes := core.CollectionRowScopesFrom(ctx)
	if core.PublishedCollectionReads(ctx) && !hasScopes && s.plainMemberViewer(user) && s.plainPersistedMembers(row) {
		return s.mirror.CollectionMemberPrefix(rctx, row.id, limit)
	}
	if _, facet := localFacetSpec(row.spec); facet && limit < maxMembers && !hasScopes && windowed(row.spec) {
		w, err := s.openBeginning(rctx, row, 2*limit)
		if err != nil {
			return nil, err
		}
		keys, _, err := s.firstMembers(rctx, &w, user, limit, nil)
		return keys, err
	}
	return s.serve(rctx, row, user, !core.PublishedCollectionReads(ctx))
}

func buildLayoutRow(ctx context.Context, row *specRow, keys []core.RatingKey, load func(context.Context, []core.RatingKey) ([]core.Title, error)) (*core.CollectionRow, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	items, scoped, more, err := layoutRowTitles(ctx, keys, row.spec.MediaType, load)
	if err != nil {
		return nil, err
	}
	hub := core.Hub{ID: "collection." + row.publicID(), Title: row.spec.Name, Style: "shelf", PreviewOnFocus: row.spec.PreviewOnFocus, RankedTop10: row.spec.RankedTop10, Promoted: true, Items: items, More: more, Key: row.key(), Context: "hub.home.collection"}
	switch row.spec.MediaType {
	case MediaMovie:
		hub.Type = core.TypeMovie
	case MediaShow:
		hub.Type = core.TypeShow
	default:
		if isPluginMediaType(row.spec.MediaType) {
			hub.Type = core.MediaType(row.spec.MediaType)
		}
	}
	return &core.CollectionRow{Hub: hub, CollectionID: row.publicID(), Scoped: scoped}, nil
}

// LayoutUnwatchedHomeRow selects a collection's Home row from its built pool
// before applying the shelf window. The second return value distinguishes a
// fully watched row from one that should keep its ordinary layout.
func (s *Service) LayoutUnwatchedHomeRow(ctx context.Context, user *core.User, id string, watched core.TitleWatchLookup) (*core.CollectionRow, bool, error) {
	if user == nil || user.ID <= 0 || watched == nil || strings.HasPrefix(id, "plugin:") {
		return nil, false, nil
	}
	row, err := s.rowByID(ctx, id)
	if err != nil {
		return nil, false, err
	}
	if !visible(row, user) || row.lastBuilt.IsZero() {
		return nil, false, nil
	}
	ctx = core.WithPublishedCollectionReads(core.WithLocalResponse(ctx))
	ctx, cancel := context.WithTimeout(ctx, rowWait(ctx))
	defer cancel()
	keys, err := s.layoutRowKeys(ctx, user, row, maxMembers)
	if err != nil || len(keys) == 0 {
		return nil, false, err
	}
	_, scoped := core.CollectionRowScopesFrom(ctx)
	const watchBatch = 2 * rowItems
	unwatched := make([]core.RatingKey, 0, min(len(keys), watchBatch))
	selected := make(map[core.RatingKey]core.Title, cap(unwatched))
	// A mixed row has a window for each kind (rowPageKeys).
	kind := func(key core.RatingKey) core.KeyKind {
		if k := key.Kind(); row.spec.MediaType == MediaMixed && (k == core.KindMovie || k == core.KindShow) {
			return k
		}
		return 0
	}
	kept := map[core.KeyKind]int{}
	for batch := range slices.Chunk(keys, watchBatch) {
		// The common case needs one batch. Keep walking when the viewer
		// has watched its leading titles or a library may match later keys.
		if !scoped {
			batch = slices.DeleteFunc(slices.Clone(batch), func(key core.RatingKey) bool { return kept[kind(key)] > rowItems })
			if len(batch) == 0 {
				continue
			}
		}
		titles, err := s.memberTitles(ctx, batch, false)
		if err != nil {
			return nil, false, err
		}
		seen, err := watched(ctx, user, titles)
		if err != nil {
			return nil, false, err
		}
		for _, title := range titles {
			if !seen[title.Key] {
				unwatched = append(unwatched, title.Key)
				selected[title.Key] = title
				kept[kind(title.Key)]++
			}
		}
	}
	out, err := buildLayoutRow(ctx, row, unwatched, func(_ context.Context, keys []core.RatingKey) ([]core.Title, error) {
		return titlesForRowKeys(keys, selected), nil
	})
	return out, err == nil, err
}

// LayoutPublishedRow reads an already materialized collection without
// waiting for the collection index or starting its refresh.
func (s *Service) LayoutPublishedRow(ctx context.Context, user *core.User, hc core.HubContext, id string) (*core.CollectionRow, error) {
	return s.LayoutRow(core.WithPublishedCollectionReads(core.WithLocalResponse(ctx)), user, hc, id)
}

// layoutRowTitles hydrates the union of the windows requested by the page.
func layoutRowTitles(ctx context.Context, keys []core.RatingKey, media string, load func(context.Context, []core.RatingKey) ([]core.Title, error)) ([]core.Title, *core.ScopedCollectionItems, bool, error) {
	scopes, ok := core.CollectionRowScopesFrom(ctx)
	if !ok {
		page, dropped := rowPageKeys(keys, media)
		items, err := load(ctx, page)
		return items, nil, dropped || len(keys) > len(items), err
	}
	selected, err := scopes.Select(ctx, keys, rowItems)
	if err != nil {
		return nil, nil, false, err
	}
	var page []core.RatingKey
	var more bool
	if scopes.IncludeDefault {
		page, more = rowPageKeys(keys, media)
	}
	union := make([]core.RatingKey, 0, len(page)+len(selected.Keys))
	seen := make(map[core.RatingKey]bool, cap(union))
	for _, window := range [][]core.RatingKey{page, selected.Keys} {
		for _, key := range window {
			if !seen[key] {
				seen[key] = true
				union = append(union, key)
			}
		}
	}
	titles, err := load(ctx, union)
	if err != nil {
		return nil, nil, false, err
	}
	byKey := make(map[core.RatingKey]core.Title, len(titles))
	for _, title := range titles {
		byKey[title.Key] = title
	}
	items := titlesForRowKeys(page, byKey)
	scoped := &core.ScopedCollectionItems{
		Titles:    titlesForRowKeys(selected.Keys, byKey),
		Libraries: make(map[core.LibraryID][]core.RatingKey, len(scopes.Libraries)),
	}
	for i, id := range scopes.Libraries {
		scoped.Libraries[id] = selected.Scopes[i]
	}
	return items, scoped, more || len(page) > len(items), nil
}

func titlesForRowKeys(keys []core.RatingKey, byKey map[core.RatingKey]core.Title) []core.Title {
	out := make([]core.Title, 0, len(keys))
	for _, key := range keys {
		if title, ok := byKey[key]; ok {
			out = append(out, title)
		}
	}
	return out
}

// NoteLayoutRows reads the definitions of the rows of a page at once, for
// LayoutRowInputRevision and LayoutMaterializedRow in the same request.
func (s *Service) NoteLayoutRows(ctx context.Context, ids []string) context.Context {
	var numbers []int64
	for _, id := range ids {
		if n, err := strconv.ParseInt(id, 10, 64); err == nil {
			numbers = append(numbers, n)
		}
	}
	rows, err := s.readRowsByIDs(ctx, numbers, true)
	if err != nil || len(rows) == 0 {
		return ctx
	}
	return context.WithValue(ctx, notedRowsKey{}, rows)
}

type notedRowsKey struct{}

type sharedTitlesKey struct{}
type sharedTitles struct {
	asked map[core.RatingKey]bool
	byKey map[core.RatingKey]core.Title
}

// ShareLayoutRows reads together what LayoutRow reads for each of these rows: their
// definitions, the first titles of their genres and networks, and those titles. A page has
// dozens of rows, and each asked five questions of its own. What can't be read here, or not
// within limit, LayoutRow reads for itself.
func (s *Service) ShareLayoutRows(ctx context.Context, limit time.Duration, user *core.User, ids []string) (shared context.Context) {
	if !reqmemo.Active(ctx) {
		ctx = reqmemo.With(ctx)
	}
	defer func() {
		if v := recover(); v != nil {
			s.log.Error("collections: reading the rows of a page together panicked", "panic", v, "stack", string(debug.Stack()))
			shared = ctx
		}
	}()
	read, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	rows, _ := s.NoteLayoutRows(read, ids).Value(notedRowsKey{}).(map[int64]*specRow)
	if len(rows) == 0 {
		return ctx
	}
	ctx = context.WithValue(ctx, notedRowsKey{}, rows)
	var facets []*specRow
	for _, row := range rows {
		if _, facet := localFacetSpec(row.spec); facet && windowed(row.spec) && visible(row, user) {
			facets = append(facets, row)
		}
	}
	if len(facets) < 2 {
		return ctx
	}
	windows, err := s.openFirst(read, facets, 2*(rowItems+1))
	if err != nil {
		return ctx
	}
	var shown []core.RatingKey
	for i, row := range facets {
		keys, _, err := s.firstMembers(read, &windows[i], user, rowItems+1, nil)
		if err != nil {
			return ctx
		}
		page, _ := rowPageKeys(keys, row.spec.MediaType)
		shown = append(shown, page...)
	}
	shown = uniqueKeys(shown)
	titles, err := s.memberTitles(read, shown, false)
	if err != nil {
		return ctx
	}
	cards := sharedTitles{asked: make(map[core.RatingKey]bool, len(shown)), byKey: make(map[core.RatingKey]core.Title, len(titles))}
	for _, key := range shown {
		cards.asked[key] = true
	}
	for _, title := range titles {
		cards.byKey[title.Key] = title
	}
	return context.WithValue(ctx, sharedTitlesKey{}, cards)
}

func sharedRowTitles(ctx context.Context, keys []core.RatingKey) ([]core.Title, bool) {
	shared, ok := ctx.Value(sharedTitlesKey{}).(sharedTitles)
	if !ok || slices.ContainsFunc(keys, func(key core.RatingKey) bool { return !shared.asked[key] }) {
		return nil, false
	}
	return titlesForRowKeys(keys, shared.byKey), true
}

func (s *Service) notedRow(ctx context.Context, id string) (*specRow, error) {
	if rows, ok := ctx.Value(notedRowsKey{}).(map[int64]*specRow); ok {
		if n, err := strconv.ParseInt(id, 10, 64); err == nil && rows[n] != nil {
			return rows[n], nil
		}
	}
	return s.rowByID(ctx, id)
}

// LayoutRowInputRevision identifies the saved definition and its access
// policy. It does not evaluate rules or open a source.
func (s *Service) LayoutRowInputRevision(ctx context.Context, user *core.User, id string) (string, error) {
	if strings.HasPrefix(id, "plugin:") {
		return id, nil
	}
	row, err := s.notedRow(ctx, id)
	if err != nil {
		return "", err
	}
	if !visible(row, user) {
		return "", core.ErrNotFound
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(row.rawSpec))), nil
}
