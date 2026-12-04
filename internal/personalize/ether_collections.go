package personalize

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
)

const etherCollectionPrefix = "ether-row-"
const etherSourcePrefix = "ether-row:"

type etherCollections interface {
	RegisterEtherRow(core.RowSourceInfo, func(context.Context, *core.User, core.RowSource) ([][]core.Title, error)) error
	EnsureEtherRow(context.Context, string, string, core.CollectionSource) error
	EtherRowSpec(context.Context, string) *core.CollectionSpec
	FilterEtherRow(context.Context, core.CollectionSpec, *core.User, time.Time, []core.Title) ([]core.Title, error)
}

type rawEtherRowsKey struct{}

func editableEtherSource(kind string) bool {
	switch kind {
	case SourceSurface, SourceCollection, SourceCollectionCards, KindLive, KindPlaylists, KindLibraryPlaylists:
		return false
	}
	return !strings.HasPrefix(kind, "surface:")
}

func etherRowCollectionID(kind string) string {
	if strings.ContainsAny(kind, ":/") {
		sum := sha256.Sum256([]byte(kind))
		return fmt.Sprintf("%splugin-%x", etherCollectionPrefix, sum[:12])
	}
	return etherCollectionPrefix + kind
}

// InitializeEtherCollections installs the shipped title sources before the
// console registers their descriptors.
func (e *Engine) InitializeEtherCollections(ctx context.Context) error {
	if _, ok := e.opts.Collections.(etherCollections); !ok {
		return nil
	}
	for _, info := range e.SourceInfos() {
		if err := e.registerEtherCollection(ctx, info); err != nil {
			return err
		}
	}
	return nil
}

// MigrateEtherRowOptions runs once the built-in and plugin sources are
// available. Row, placement and viewer override IDs stay the same.
func (e *Engine) MigrateEtherRowOptions(ctx context.Context) error {
	if _, ok := e.opts.Collections.(etherCollections); !ok {
		return nil
	}
	for _, lib := range e.pageLibraries(ctx) {
		if _, err := e.shelfCollections(ctx, lib.Shelves); err != nil {
			return err
		}
	}
	e.saveMu.Lock()
	defer e.saveMu.Unlock()
	e.mu.Lock()
	pages := maps.Clone(e.pages)
	e.mu.Unlock()
	for _, p := range pages {
		p, split := splitAvailabilityRows(clonePage(p))
		changed, err := e.bindEtherCollections(ctx, &p)
		if err != nil {
			return err
		}
		if !changed && !split {
			continue
		}
		p.Revision++
		if err := e.store.savePage(ctx, p); err != nil {
			return err
		}
		e.mu.Lock()
		e.pages[p.Key] = p
		e.layoutVer++
		e.mu.Unlock()
	}
	return nil
}

func (e *Engine) registerEtherCollection(ctx context.Context, info core.RowSourceInfo) error {
	cs, ok := e.opts.Collections.(etherCollections)
	if !ok || !editableEtherSource(info.Kind) {
		return nil
	}
	if err := cs.RegisterEtherRow(info, e.rawEtherTitles); err != nil {
		return err
	}
	params := map[string]string{}
	for _, p := range info.Params {
		if !p.Required {
			continue
		}
		if p.Default != "" {
			params[p.Key] = p.Default
		} else if len(p.Choices) > 0 {
			params[p.Key] = p.Choices[0].Value
		} else {
			return nil // shelves get one collection for each declared shelf
		}
	}
	return cs.EnsureEtherRow(ctx, etherRowCollectionID(info.Kind), info.Title, core.CollectionSource{Kind: etherSourcePrefix + info.Kind, Params: params})
}

func etherVariantID(kind string, params map[string]string) string {
	raw, _ := json.Marshal(params) // string maps always marshal
	sum := sha256.Sum256(raw)
	return fmt.Sprintf("%s--%x", etherRowCollectionID(kind), sum[:12])
}

func (e *Engine) shelfCollections(ctx context.Context, shelves []core.ParamOption) (map[string]string, error) {
	cs, ok := e.opts.Collections.(etherCollections)
	if !ok || len(shelves) == 0 {
		return nil, nil
	}
	out := map[string]string{}
	for _, shelf := range shelves {
		params := map[string]string{"shelf": shelf.Value}
		id := etherVariantID(SourceShelf, params)
		if cs.EtherRowSpec(ctx, id) == nil {
			if err := cs.EnsureEtherRow(ctx, id, shelf.Label, core.CollectionSource{Kind: etherSourcePrefix + SourceShelf, Params: params}); err != nil {
				return nil, err
			}
		}
		out[shelf.Value] = id
	}
	return out, nil
}

func (e *Engine) bindEtherCollections(ctx context.Context, p *core.RowPage) (bool, error) {
	cs, ok := e.opts.Collections.(etherCollections)
	if !ok {
		return false, nil
	}
	var changed bool
	for i := range p.Rows {
		src := &p.Rows[i].Source
		info, known := e.sourceInfo(src.Kind)
		if !known || !editableEtherSource(src.Kind) {
			if src.CollectionID != "" && known {
				return false, &ValidationError{Problems: []Problem{{"source.collectionId", "This row does not use an Ether collection"}}}
			}
			continue
		}
		if src.CollectionID != "" {
			sp := cs.EtherRowSpec(ctx, src.CollectionID)
			if sp == nil || len(sp.Sources) != 1 || sp.Sources[0].Kind != etherSourcePrefix+src.Kind {
				return false, &ValidationError{Problems: []Problem{{"source.collectionId", "Choose a collection for this row type"}}}
			}
			continue
		}
		params := map[string]string{}
		var variants []string
		for _, p := range info.Params {
			v := src.Params[p.Key]
			if v == "" || v == p.Default {
				continue
			}
			params[p.Key] = v
			label := v
			for _, c := range p.Choices {
				if c.Value == v {
					label = c.Label
					break
				}
			}
			variants = append(variants, label)
		}
		if len(params) == 0 {
			continue
		}
		id := etherVariantID(src.Kind, params)
		if err := cs.EnsureEtherRow(ctx, id, info.Title+" · "+strings.Join(variants, " · "), core.CollectionSource{Kind: etherSourcePrefix + src.Kind, Params: params}); err != nil {
			return false, err
		}
		src.CollectionID, src.Params = id, nil
		for _, param := range info.Params {
			if param.Required {
				if src.Params == nil {
					src.Params = map[string]string{}
				}
				src.Params[param.Key] = params[param.Key]
			}
		}
		changed = true
	}
	return changed, nil
}

func (e *Engine) resolveEtherOptions(ctx context.Context, p core.RowPage) core.RowPage {
	cs, ok := e.opts.Collections.(etherCollections)
	if !ok || ctx.Value(rawEtherRowsKey{}) != nil {
		return p
	}
	if !reqmemo.Active(ctx) {
		ctx = reqmemo.With(ctx)
	}
	p.Rows = slices.Clone(p.Rows)
	for i := range p.Rows {
		src := &p.Rows[i].Source
		if !editableEtherSource(src.Kind) {
			continue
		}
		id := src.CollectionID
		if id == "" {
			id = etherRowCollectionID(src.Kind)
		}
		sp := cs.EtherRowSpec(ctx, id)
		if sp == nil || len(sp.Sources) != 1 || sp.Sources[0].Kind != etherSourcePrefix+src.Kind {
			continue
		}
		if len(sp.Sources[0].Params) > 0 || src.CollectionID != "" {
			// A dedicated collection owns content options. Required selector
			// fields remain on the saved page so its picker can show them.

			params := make(map[string]string, len(sp.Sources[0].Params))
			maps.Copy(params, sp.Sources[0].Params)
			if src.CollectionID != "" {
				maps.Copy(params, src.Params)
			} else {
				info, _ := e.sourceInfo(src.Kind)
				for _, param := range info.Params {
					if value := src.Params[param.Key]; value != "" && value != param.Default {
						params[param.Key] = value
					}
				}
			}
			src.Params = params
		}
	}
	return p
}

// rawEtherTitles runs the normal row producers against a one-row draft. A
// context marker prevents the draft from applying its own saved collection.
func (e *Engine) rawEtherTitles(ctx context.Context, viewer *core.User, src core.RowSource) ([][]core.Title, error) {
	ctx = context.WithValue(ctx, rawEtherRowsKey{}, true)
	if viewer == nil {
		viewer = &core.User{}
	}
	key := core.PageHome
	if src.Kind == SourceShelf {
		for _, lib := range e.pageLibraries(ctx) {
			if slices.ContainsFunc(lib.Shelves, func(p core.ParamOption) bool { return p.Value == src.Params["shelf"] }) {
				key = e.pageKeyFor(ctx, "library:"+strconv.Itoa(int(lib.ID)))
				break
			}
		}
	}
	row := core.Row{ID: stableRowID(key, src.Kind), Source: src}
	draft := core.RowPage{Key: key, Mode: core.PageCurated, Rows: []core.Row{row}}
	hc := core.HubContext{Device: core.DeviceWeb, Now: e.now().In(e.loc)}
	hc.Daypart, hc.Weekend = core.DaypartAt(hc.Now), core.IsWeekend(hc.Now)
	rows, err := e.previewRows(withDraftPage(ctx, draft), viewer, hc, key, 200)
	if err != nil {
		return nil, err
	}
	var out [][]core.Title
	for _, r := range rows {
		if !r.Hidden && len(r.Items) > 0 {
			out = append(out, r.Items)
		}
	}
	return out, nil
}

// editedEtherSpec finds the configured collection for a specific generated
// shelf. A plain built-in has the same pipeline as Ether's original row.
func editedEtherSpec(ctx context.Context, cs etherCollections, pl *pagePlan, row core.HomeRow) *core.CollectionSpec {
	src, param := sourceOf(row.HubID, row.Kind)
	var id string
	if p := pl.match(row); p != nil && p.row != nil {
		src = p.row.Source.Kind
		id = p.row.Source.CollectionID
		param = p.row.Source.Param("shelf", param)
	}
	if !editableEtherSource(src) {
		return nil
	}
	if id == "" {
		id = etherRowCollectionID(src)
		if src == SourceShelf && param != "" {
			id = etherVariantID(src, map[string]string{"shelf": param})
		}
	}
	sp := cs.EtherRowSpec(ctx, id)
	if sp == nil || len(sp.Rules)+len(sp.Exclude) == 0 && sp.Sort == "source" && sp.Limit == 0 &&
		sp.Rotate == nil && sp.MediaType == "mixed" {
		return nil
	}
	out := *sp
	out.ID = id
	return &out
}

func (e *Engine) applyEtherCollections(ctx context.Context, pl *pagePlan, user *core.User, hc core.HubContext, rows []core.HomeRow) []core.HomeRow {
	cs, ok := e.opts.Collections.(etherCollections)
	if !ok || ctx.Value(rawEtherRowsKey{}) != nil {
		return rows
	}
	if !reqmemo.Active(ctx) {
		ctx = reqmemo.With(ctx)
	}
	for i := range rows {
		r := &rows[i]
		if len(r.Items) == 0 || r.Hub.CollectionEdited {
			continue
		}
		sp := editedEtherSpec(ctx, cs, pl, *r)
		if sp == nil {
			continue
		}
		items, err := cs.FilterEtherRow(ctx, *sp, user, hc.Now, r.Items)
		if err != nil {
			e.log.Warn("recommendations: could not evaluate row collection", "id", sp.ID, "err", err)
			items = nil
		}
		r.Items, r.Hub.Items = items, items
		r.Hub.ItemCount = len(items)
		r.Hub.CollectionEdited = true
		r.Hub.More = false
	}
	return rows
}

// etherCandidateFilters only resolves specs for the candidate rows that
// already exist. A nil result leaves the normal assembly and memo untouched.
func (e *Engine) etherCandidateFilters(ctx context.Context, a *assembly, rows ...[]*candRow) map[string]*core.CollectionSpec {
	cs, ok := e.opts.Collections.(etherCollections)
	if !ok || ctx.Value(rawEtherRowsKey{}) != nil {
		return nil
	}
	if !reqmemo.Active(ctx) {
		ctx = reqmemo.With(ctx)
	}
	var out map[string]*core.CollectionSpec
	for _, group := range rows {
		for _, c := range group {
			id := a.hubID(c)
			sp := editedEtherSpec(ctx, cs, a.plan, core.HomeRow{HubID: id, Kind: c.kind})
			if sp != nil {
				if out == nil {
					out = map[string]*core.CollectionSpec{}
				}
				out[id] = sp
			}
		}
	}
	return out
}

func (e *Engine) filterEtherCandidates(ctx context.Context, sp *core.CollectionSpec, user *core.User, hc core.HubContext, ordered []candItem) []candItem {
	cs := e.opts.Collections.(etherCollections)
	if len(ordered) == 0 {
		return ordered
	}
	titles := make([]core.Title, len(ordered))
	byKey := make(map[core.RatingKey]candItem, len(ordered))
	for i, item := range ordered {
		titles[i] = item.t
		byKey[item.t.Key] = item
	}
	items, err := cs.FilterEtherRow(ctx, *sp, user, hc.Now, titles)
	if err != nil {
		e.log.Warn("recommendations: could not evaluate row collection", "id", sp.ID, "err", err)
		return nil
	}
	out := make([]candItem, 0, len(items))
	for _, item := range items {
		out = append(out, byKey[item.Key])
	}
	return out
}

// ApplyEtherHubCollection filters Plex's already scoped hub before it creates
// the paging snapshot. Hub identity and wire metadata stay with the producer.
func (e *Engine) ApplyEtherHubCollection(ctx context.Context, user *core.User, hc core.HubContext, hub core.Hub) core.Hub {
	if len(hub.Items) == 0 || hub.CollectionEdited {
		return hub
	}
	section := e.pageSection("", hc.SectionID)
	if hc.SectionID != 0 && !hc.HomeScoped {
		section = fmt.Sprintf("library:%d", hc.SectionID)
	}
	pl := e.planFor(ctx, userID(user), section)
	row := rowsFromHubs([]core.Hub{hub})[0]
	e.hubMu.RLock()
	kind := e.hubKinds[hub.ID]
	e.hubMu.RUnlock()
	if kind != "" {
		row.Kind = kind
	}
	return e.applyEtherCollections(ctx, pl, user, hc, []core.HomeRow{row})[0].Hub
}

var _ core.HomeCollectionSource = (*Engine)(nil)
