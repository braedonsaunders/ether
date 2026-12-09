package builtin_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/agent"
	"github.com/braedonsaunders/ether/internal/agent/builtin"
	"github.com/braedonsaunders/ether/internal/agent/tools"
	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/personalize"
	"github.com/braedonsaunders/ether/internal/store"
)

type fakeHomeEnv struct {
	*fakeEnv
	viewers         map[int64]core.User
	summaries       map[int64]builtin.ViewerSummary
	tastes          map[int64]*core.TasteProfile
	catalogRules    map[int64]catalog.ViewerRules
	pages           map[core.PageKey]core.RowPage
	knownColls      map[string]bool
	deletedSpecs    []string
	failSaveErr     error
	savedCalls      int
	variantCalls    int
	lastVariantID   int64
	resetCalls      int
	draftCalls      int
	listViewerCalls int
	previewCalls    []time.Time
}

func newFakeHomeEnv() (*fakeHomeEnv, builtin.Deps) {
	base, d := newFakeEnv()
	h := &fakeHomeEnv{
		fakeEnv: base,
		viewers: map[int64]core.User{
			1: {ID: 1, Username: "owner", Title: "Owner", IsOwner: true},
			2: {ID: 2, Username: "alex", Title: "Alex", MaxContentRating: "R"},
			3: {ID: 3, Username: "sam", Title: "Sam", MaxContentRating: "PG-13"},
		},
		summaries: map[int64]builtin.ViewerSummary{
			1: {ID: 1, Username: "owner", Title: "Owner", IsOwner: true, Active: true, Origin: "plex"},
			2: {ID: 2, Username: "alex", Title: "Alex", Active: true, Origin: "plex", MaxContentRating: "R", Plays30d: 42, HoursWatched30d: 31.5},
			3: {ID: 3, Username: "sam", Title: "Sam", Active: true, Origin: "plexHome", MaxContentRating: "PG-13", Plays30d: 8, HoursWatched30d: 5.0},
		},
		tastes: map[int64]*core.TasteProfile{
			2: {
				UserID:     2,
				Confidence: 0.85,
				Genres:     []core.TasteWeight{{Name: "Sci-Fi", Weight: 0.9}, {Name: "Thriller", Weight: 0.7}},
				Keywords:   []core.TasteWeight{{Name: "time travel", Weight: 0.6}},
				Overrides:  []core.TasteOverride{{Kind: "genre", Value: "Horror", Weight: -0.8}},
			},
			3: {UserID: 3, Confidence: 0.3},
		},
		catalogRules: map[int64]catalog.ViewerRules{
			2: {Mode: "inherit", Exclusions: []core.LibraryExclusion{}, Exemptions: []string{}},
			3: {Mode: "inherit", Exclusions: []core.LibraryExclusion{}, Exemptions: []string{}},
		},
		knownColls: map[string]bool{
			"nature-1": true,
			"xmas-1":   true,
		},
		pages: map[core.PageKey]core.RowPage{
			core.PageHome: {
				Key:       core.PageHome,
				ListOrder: true,
				Revision:  3,
				Rows: []core.Row{
					{
						ID:        "rcontw123",
						Source:    core.RowSource{Kind: "continue-watching"},
						Name:      "Continue Watching",
						Placement: core.RowPlacement{Mode: core.PlacementAuto, Audience: core.Audience{Mode: core.AudienceEveryone}},
					},
					{
						ID:        "rtrend123",
						Source:    core.RowSource{Kind: "trending"},
						Name:      "Trending Now",
						Placement: core.RowPlacement{Mode: core.PlacementAuto, Audience: core.Audience{Mode: core.AudienceEveryone}},
					},
				},
			},
		},
	}
	d.Viewers = h
	d.Pages = h
	d.Collections = h
	return h, d
}

func newHomeReplayHarness(t *testing.T) (*fakeHomeEnv, *tools.Catalogue, *agent.Service, *agent.Store) {
	t.Helper()
	h, d := newFakeHomeEnv()
	cat := tools.NewCatalogue()
	if err := cat.Register(builtin.All(d)...); err != nil {
		t.Fatal(err)
	}
	db := store.OpenTest(t)
	st := agent.NewStore(db)
	svc := agent.New(agent.Options{Catalogue: cat, Store: st})
	return h, cat, svc, st
}

func (h *fakeHomeEnv) ListViewers(_ context.Context) ([]builtin.ViewerSummary, error) {
	h.listViewerCalls++
	out := make([]builtin.ViewerSummary, 0, len(h.summaries))
	for _, id := range []int64{1, 2, 3} {
		out = append(out, h.summaries[id])
	}
	return out, nil
}

func (h *fakeHomeEnv) GetViewer(_ context.Context, id int64) (*core.User, *builtin.ViewerSummary, error) {
	u, ok := h.viewers[id]
	if !ok {
		return nil, nil, core.ErrNotFound
	}
	sum := h.summaries[id]
	uCopy := u
	sumCopy := sum
	return &uCopy, &sumCopy, nil
}

func (h *fakeHomeEnv) Taste(_ context.Context, user *core.User) (*core.TasteProfile, error) {
	if tp, ok := h.tastes[user.ID]; ok {
		cp := *tp
		cp.Overrides = append([]core.TasteOverride(nil), tp.Overrides...)
		return &cp, nil
	}
	return &core.TasteProfile{UserID: user.ID}, nil
}

func (h *fakeHomeEnv) SetTasteOverrides(_ context.Context, user *core.User, overrides []core.TasteOverride) (*core.TasteProfile, error) {
	h.writes++
	tp := h.tastes[user.ID]
	if tp == nil {
		tp = &core.TasteProfile{UserID: user.ID}
		h.tastes[user.ID] = tp
	}
	tp.Overrides = append([]core.TasteOverride(nil), overrides...)
	cp := *tp
	return &cp, nil
}

func (h *fakeHomeEnv) CatalogRules(_ context.Context, viewerID int64) (catalog.ViewerRules, error) {
	return h.catalogRules[viewerID], nil
}

func (h *fakeHomeEnv) ValidateCatalogRules(_ context.Context, rules catalog.ViewerRules) error {
	rules.Exclusions = core.NormalizeLibraryRules(rules.Exclusions)
	switch rules.Mode {
	case "", "inherit", "exempt":
		return nil
	case "custom":
		if core.HasLibraryScopedRules(rules.Exclusions) {
			return fmt.Errorf("only library rules can use library scope")
		}
		_, err := libraryfilter.CompilePolicy(rules.Exclusions, rules.VisibilityDefault)
		return err
	default:
		return fmt.Errorf("invalid catalogue rule mode")
	}
}

func (h *fakeHomeEnv) SetCatalogRules(_ context.Context, viewerID int64, rules catalog.ViewerRules) error {
	if err := h.ValidateCatalogRules(context.Background(), rules); err != nil {
		return err
	}
	h.writes++
	h.catalogRules[viewerID] = rules
	return nil
}

func (h *fakeHomeEnv) Draft(_ context.Context, raw, mediaType string) (*core.CollectionSpec, []string, error) {
	h.draftCalls++
	var parsed struct {
		Name      string `json:"name"`
		MediaType string `json:"mediaType"`
	}
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return nil, nil, err
	}
	if parsed.Name == "" {
		parsed.Name = "Draft Collection"
	}
	mt := parsed.MediaType
	if mt == "" {
		mt = mediaType
	}
	if mt == "" {
		mt = "movie"
	}
	return &core.CollectionSpec{
		Name:      parsed.Name,
		MediaType: mt,
		Match:     "all",
		Limit:     25,
	}, nil, nil
}

func (h *fakeHomeEnv) Preview(_ context.Context, sp core.CollectionSpec, _ int) (*core.CollectionPreview, error) {
	return &core.CollectionPreview{
		Total: 12,
		Items: []core.Title{{Key: 501, Title: sp.Name + " Sample", Type: core.TypeMovie, Year: 2025, Rating: 8.4}},
	}, nil
}

func (h *fakeHomeEnv) CreateSpec(_ context.Context, sp core.CollectionSpec) (*core.CollectionSpec, error) {
	h.writes++
	if sp.ID == "" {
		sp.ID = fmt.Sprintf("coll_%d", len(h.createdSpecs)+1)
	}
	h.createdSpecs = append(h.createdSpecs, sp)
	h.knownColls[sp.ID] = true
	cp := sp
	return &cp, nil
}

func (h *fakeHomeEnv) DeleteSpec(_ context.Context, id string) error {
	h.deletedSpecs = append(h.deletedSpecs, id)
	delete(h.knownColls, id)
	for i, sp := range h.createdSpecs {
		if sp.ID == id {
			h.createdSpecs = append(h.createdSpecs[:i], h.createdSpecs[i+1:]...)
			return nil
		}
	}
	return core.ErrNotFound
}

func (h *fakeHomeEnv) ListPages(_ context.Context) ([]core.PageSummary, error) {
	hp := h.pages[core.PageHome]
	return []core.PageSummary{
		{Key: core.PageHome, Name: "Home", RowCount: len(hp.Rows), Saved: true, Apps: []string{"vela", "plex", "mediaBrowser", "silo"}},
	}, nil
}

func (h *fakeHomeEnv) PageDocument(_ context.Context, key core.PageKey) (core.PageDocument, error) {
	libs := []core.PageLibrary{
		{ID: 1, Name: "Movies", Experience: "watch", MediaType: core.TypeMovie},
		{ID: 2, Name: "TV Shows", Experience: "watch", MediaType: core.TypeShow},
	}
	if libID, _, isLib := key.Library(); isLib {
		var found *core.PageLibrary
		for i := range libs {
			if libs[i].ID == libID {
				cp := libs[i]
				found = &cp
				break
			}
		}
		p, ok := h.pages[key]
		if !ok {
			p = core.RowPage{Key: key, ListOrder: true}
		}
		return core.PageDocument{
			Page:      p,
			Saved:     ok,
			Library:   found,
			Libraries: libs,
		}, nil
	}
	p, ok := h.pages[key]
	if !ok {
		return core.PageDocument{}, core.ErrNotFound
	}
	return core.PageDocument{
		Page:      p,
		Saved:     true,
		Libraries: libs,
	}, nil
}

func (h *fakeHomeEnv) PageSources(_ context.Context, _ core.PageKey) (core.PageSources, error) {
	return core.PageSources{
		Sources: []core.PageSource{
			{RowSourceInfo: core.RowSourceInfo{Kind: core.RowSourceCollection, Title: "Collection"}, Available: true},
			{RowSourceInfo: core.RowSourceInfo{Kind: "trending", Title: "Trending"}, Available: true},
		},
		Collections: []core.CollectionRef{
			{ID: "nature-1", Name: "Nature & Ocean", Count: 34, MediaType: "mixed"},
			{ID: "xmas-1", Name: "Christmas Classics", Count: 22, MediaType: "movie"},
		},
	}, nil
}

func (h *fakeHomeEnv) ValidatePage(_ context.Context, p core.RowPage, pendingCollectionRowIDs map[string]bool) error {
	if err := p.ValidateStructure(); err != nil {
		return err
	}
	for _, r := range p.Rows {
		if r.Source.Kind == core.RowSourceCollection && !pendingCollectionRowIDs[r.ID] {
			id := r.Source.Param("collection", "")
			if id == "" || !h.knownColls[id] {
				return fmt.Errorf("row %q references unknown collection %q", r.Name, id)
			}
		}
	}
	return nil
}

func (h *fakeHomeEnv) PreviewPage(_ context.Context, viewer *core.User, key core.PageKey, req core.PagePreviewRequest) (*core.PagePreview, error) {
	h.previewCalls = append(h.previewCalls, req.At)
	page := h.pages[key]
	if req.Page != nil {
		page = *req.Page
	}
	var viewerID int64
	if viewer != nil {
		viewerID = viewer.ID
	}
	var variant *core.PageVariant
	if viewerID > 0 {
		variant = page.VariantFor(viewerID)
	}
	var rows []core.HomeRow
	for i, r := range page.Rows {
		if !r.Placement.Audience.Includes(viewerID) {
			continue
		}
		hidden := false
		if variant != nil {
			for _, o := range variant.Rows {
				if o.Row == r.ID && o.Placement != nil && o.Placement.Mode == core.PlacementHide {
					hidden = true
				}
			}
		}
		if r.Placement.When != nil && !r.Placement.When.Allows(req.At) {
			hidden = true
		}
		rows = append(rows, core.HomeRow{
			RowID:  r.ID,
			HubID:  r.Source.Kind + ":" + r.ID,
			Title:  r.Name,
			Kind:   r.Source.Kind,
			Slot:   i + 1,
			Hidden: hidden,
			Items:  []core.Title{{Key: 101, Title: "Sample Movie", Type: core.TypeMovie, Year: 2025}},
		})
	}
	visible := 0
	for _, r := range rows {
		if !r.Hidden {
			visible++
		}
	}
	return &core.PagePreview{
		Summary:     core.PreviewCounts{Rows: visible},
		Rows:        rows,
		GeneratedAt: req.At,
	}, nil
}

func (h *fakeHomeEnv) SavePage(_ context.Context, p core.RowPage) (core.RowPage, error) {
	if h.failSaveErr != nil {
		return core.RowPage{}, h.failSaveErr
	}
	if cur, ok := h.pages[p.Key]; ok && p.Revision != cur.Revision {
		return core.RowPage{}, personalize.ErrPageConflict
	}
	h.writes++
	h.savedCalls++
	p.Revision++
	h.pages[p.Key] = p
	return p, nil
}

func (h *fakeHomeEnv) SavePageVariant(_ context.Context, p core.RowPage, viewer int64) (core.RowPage, error) {
	if h.failSaveErr != nil {
		return core.RowPage{}, h.failSaveErr
	}
	if cur, ok := h.pages[p.Key]; ok && p.Revision != cur.Revision {
		return core.RowPage{}, personalize.ErrPageConflict
	}
	h.writes++
	h.variantCalls++
	h.lastVariantID = viewer
	p.Revision++
	h.pages[p.Key] = p
	return p, nil
}

func (h *fakeHomeEnv) ResetPage(_ context.Context, _ core.PageKey) error {
	h.writes++
	h.resetCalls++
	return nil
}

func TestHomeScreenToolsScopeAndAudience(t *testing.T) {
	_, d := newFakeHomeEnv()
	cat := tools.NewCatalogue()
	if err := cat.Register(builtin.All(d)...); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	nonOwnerConsole := tools.Principal{ViewerID: 2, IsOwner: false, Surface: "console"}
	nonOwnerMCP := tools.Principal{ViewerID: 2, IsOwner: false, Surface: "mcp", Scopes: []string{"full"}}
	ownerMCPRead := tools.Principal{ViewerID: 1, IsOwner: true, Surface: "mcp", Scopes: []string{"read"}}
	ownerMCPFull := tools.Principal{ViewerID: 1, IsOwner: true, Surface: "mcp", Scopes: []string{"full"}}

	cases := []struct {
		name     string
		readOnly bool
	}{
		{"viewers_list", true},
		{"viewer_profile", true},
		{"pages_list", true},
		{"page_get", true},
		{"page_sources", true},
		{"page_preview", true},
		{"page_apply", false},
		{"page_reset", false},
		{"viewer_catalog_rules_set", false},
		{"viewer_taste_set", false},
	}
	for _, tc := range cases {
		if _, ok := cat.Lookup(ctx, nonOwnerConsole, tc.name); ok {
			t.Errorf("%s visible to non-owner console principal", tc.name)
		}
		if _, ok := cat.Lookup(ctx, nonOwnerMCP, tc.name); ok {
			t.Errorf("%s visible to non-owner MCP principal", tc.name)
		}
		if _, ok := cat.Lookup(ctx, ownerMCPRead, tc.name); ok != tc.readOnly {
			t.Errorf("%s visibility under MCP read scope = %v, want %v", tc.name, ok, tc.readOnly)
		}
		if tl, ok := cat.Lookup(ctx, ownerMCPFull, tc.name); !ok || tl.ReadOnly != tc.readOnly {
			t.Errorf("%s under MCP full scope: ok=%v readOnly=%v", tc.name, ok, tl.ReadOnly)
		}
	}
}

func TestHomeScreenReadAndPreviewTools(t *testing.T) {
	h, d := newFakeHomeEnv()
	cat := tools.NewCatalogue()
	if err := cat.Register(builtin.All(d)...); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	p := tools.Principal{ViewerID: 1, IsOwner: true, Surface: "console"}

	// viewers_list with query
	res, err := callTool(t, cat, ctx, p, "viewers_list", map[string]any{"query": "sam"})
	if err != nil {
		t.Fatal(err)
	}
	viewers := res.Data["viewers"].([]map[string]any)
	if len(viewers) != 1 || viewers[0]["username"] != "sam" {
		t.Fatalf("unexpected viewers_list result: %+v", viewers)
	}

	// viewer_profile
	res, err = callTool(t, cat, ctx, p, "viewer_profile", map[string]any{"viewerId": 2})
	if err != nil {
		t.Fatal(err)
	}
	if res.Data["maxContentRating"] != "R" || res.Data["taste"] == nil || res.Data["catalogRules"] == nil {
		t.Fatalf("unexpected viewer_profile data: %+v", res.Data)
	}

	// pages_list & page_get (page_get skips ListViewers when there are no variants)
	if _, err := callTool(t, cat, ctx, p, "pages_list", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	beforeViewerCalls := h.listViewerCalls
	if _, err := callTool(t, cat, ctx, p, "page_get", map[string]any{"page": "home"}); err != nil {
		t.Fatal(err)
	}
	if h.listViewerCalls != beforeViewerCalls {
		t.Fatalf("page_get with no variants should not call ListViewers (got %d -> %d)", beforeViewerCalls, h.listViewerCalls)
	}

	// Nonexistent library page rejected across page tools
	for _, toolName := range []string{"page_get", "page_sources", "page_preview"} {
		if _, err := callTool(t, cat, ctx, p, toolName, map[string]any{"page": "library:999/recommended"}); err == nil {
			t.Errorf("%s accepted nonexistent library page", toolName)
		}
	}

	srcRes, err := callTool(t, cat, ctx, p, "page_sources", map[string]any{"page": "home", "query": "nature"})
	if err != nil {
		t.Fatal(err)
	}
	colls := srcRes.Data["collections"].([]core.CollectionRef)
	if len(colls) != 1 || colls[0].ID != "nature-1" {
		t.Fatalf("expected filtered nature collection, got %+v", colls)
	}

	// page_preview with a Christmas date, holiday-scheduled row, and inline new collection
	prevRes, err := callTool(t, cat, ctx, p, "page_preview", map[string]any{
		"page": "home",
		"at":   "2026-12-20",
		"newCollections": []any{
			map[string]any{
				"tempId":    "xmas_new",
				"mediaType": "movie",
				"draft":     `{"name":"Cozy Christmas Picks"}`,
			},
		},
		"addRows": []any{
			map[string]any{
				"sourceKind":    "collection",
				"collectionRef": "xmas_new",
				"name":          "Cozy Christmas Picks",
				"position":      float64(1),
			},
			map[string]any{
				"sourceKind":   "collection",
				"collectionId": "xmas-1",
				"name":         "Holiday Spotlight",
				"when":         map[string]any{"holidays": []any{"christmas"}},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(h.previewCalls) != 1 || h.previewCalls[0].Month() != time.December {
		t.Fatalf("expected December preview timestamp, got %+v", h.previewCalls)
	}
	if prevRes.Data["newCollectionPreviews"] == nil {
		t.Fatalf("expected newCollectionPreviews in page_preview response")
	}
	if h.writes != 0 {
		t.Fatalf("read/preview tools mutated state: writes=%d", h.writes)
	}
}

func TestPageApplyChristmasEveryoneAndReplay(t *testing.T) {
	h, cat, svc, st := newHomeReplayHarness(t)
	ctx := context.Background()
	p := tools.Principal{ViewerID: 1, IsOwner: true, Surface: "console"}

	input := map[string]any{
		"page":     "home",
		"viewerId": float64(0),
		"summary":  "Christmas Home screen for everyone",
		"newCollections": []any{
			map[string]any{
				"tempId":    "xmas_top",
				"mediaType": "movie",
				"draft":     `{"name":"Top Rated Christmas"}`,
			},
		},
		"addRows": []any{
			map[string]any{
				"sourceKind":    "collection",
				"collectionRef": "xmas_top",
				"name":          "Top Rated Christmas",
				"position":      float64(1),
				"look":          map[string]any{"style": "hero", "card": "landscape"},
				"when":          map[string]any{"holidays": []any{"christmas"}},
			},
			map[string]any{
				"sourceKind":   "collection",
				"collectionId": "xmas-1",
				"name":         "Holiday Classics",
				"when":         map[string]any{"holidays": []any{"christmas"}},
			},
		},
	}

	// Reject unknown collection ID before proposing.
	if _, err := callTool(t, cat, ctx, p, "page_apply", map[string]any{
		"page": "home",
		"addRows": []any{map[string]any{
			"sourceKind": "collection", "collectionId": "does-not-exist", "name": "Missing",
		}},
	}); err == nil {
		t.Fatal("expected unknown collectionId to be rejected before proposal")
	}

	// Approve through real agent.Service.DecideApproval (validates Proposal.Input
	// against InputSchema after JSON roundtrip, replays tool without calling Draft again).
	proposeAndApprove(t, cat, svc, st, "page_apply", input)

	if h.draftCalls != 1 {
		t.Fatalf("expected Draft to run once during proposal and be skipped on replay, got %d", h.draftCalls)
	}
	if h.savedCalls != 1 || len(h.createdSpecs) != 1 {
		t.Fatalf("unexpected apply outcome: savedCalls=%d created=%d", h.savedCalls, len(h.createdSpecs))
	}
	savedPage := h.pages[core.PageHome]
	if savedPage.Rows[0].Name != "Top Rated Christmas" || savedPage.Rows[0].Source.Param("collection", "") != "coll_1" {
		t.Fatalf("expected created collection bound at position 1, got %+v", savedPage.Rows[0])
	}

	// Rollback: if SavePage fails after CreateSpec, the newly created collection is deleted.
	h.failSaveErr = errors.New("simulated save failure")
	res, err := callTool(t, cat, ctx, p, "page_apply", map[string]any{
		"page": "home",
		"newCollections": []any{map[string]any{
			"tempId": "rollback_coll", "mediaType": "movie", "draft": `{"name":"Should Roll Back"}`,
		}},
		"addRows": []any{map[string]any{
			"sourceKind": "collection", "collectionRef": "rollback_coll", "name": "Should Roll Back",
		}},
	})
	if err != nil {
		t.Fatalf("propose failed: %v", err)
	}
	if _, err := res.Proposal.Apply(ctx); err == nil {
		t.Fatal("expected Apply to fail when SavePage fails")
	}
	if len(h.deletedSpecs) != 1 || len(h.createdSpecs) != 1 {
		t.Fatalf("expected rolled-back collection to be deleted, deleted=%v remaining=%+v", h.deletedSpecs, h.createdSpecs)
	}
}

func TestPageApplyViewerScopedCurationAndReset(t *testing.T) {
	h, cat, svc, st := newHomeReplayHarness(t)
	ctx := context.Background()
	p := tools.Principal{ViewerID: 1, IsOwner: true, Surface: "console"}

	// Seed a private row belonging to Alex (viewer 2) and an existing non-hide
	// override for Sam (viewer 3) on rtrend123.
	home := h.pages[core.PageHome]
	home.Rows = append(home.Rows, core.Row{
		ID:     "ralexonly",
		Source: core.RowSource{Kind: "collection", Params: map[string]string{"collection": "xmas-1"}},
		Name:   "Alex Secret Picks",
		Placement: core.RowPlacement{
			Mode:     core.PlacementAuto,
			Audience: core.Audience{Mode: core.AudienceOnly, Viewers: []int64{2}},
		},
	})
	home.Variants = []core.PageVariant{{
		Viewer: 3,
		Rows: []core.RowOverride{{
			Row:       "rtrend123",
			Placement: &core.RowPlacement{Mode: core.PlacementPinned, Position: 2},
		}},
	}}
	h.pages[core.PageHome] = home

	// Cross-viewer isolation: viewer 3 cannot update or remove viewer 2's private row.
	if _, err := callTool(t, cat, ctx, p, "page_apply", map[string]any{
		"page":         "home",
		"viewerId":     float64(3),
		"removeRowIds": []any{"ralexonly"},
	}); err == nil {
		t.Fatal("expected viewer 3 removeRowIds on viewer 2 private row to fail")
	}
	if _, err := callTool(t, cat, ctx, p, "page_apply", map[string]any{
		"page":     "home",
		"viewerId": float64(3),
		"updateRows": []any{map[string]any{
			"rowId": "ralexonly", "mode": "hide",
		}},
	}); err == nil {
		t.Fatal("expected viewer 3 updateRows on viewer 2 private row to fail")
	}

	// Curate Sam's (viewer 3) Home screen via real DecideApproval replay.
	proposeAndApprove(t, cat, svc, st, "page_apply", map[string]any{
		"page":             "home",
		"viewerId":         float64(3),
		"hideAllOtherRows": true,
		"summary":          "Nature-only Home screen for Sam",
		"addRows": []any{
			map[string]any{
				"sourceKind":   "collection",
				"collectionId": "nature-1",
				"name":         "Nature & Ocean",
				"position":     float64(1),
			},
		},
	})
	if h.variantCalls != 1 || h.lastVariantID != 3 {
		t.Fatalf("expected SavePageVariant for viewer 3, got calls=%d viewer=%d", h.variantCalls, h.lastVariantID)
	}
	page := h.pages[core.PageHome]
	vr := page.VariantFor(3)
	if vr == nil || vr.OnlyFixed == nil || !*vr.OnlyFixed {
		t.Fatalf("expected viewer 3 OnlyFixed=true, got %+v", vr)
	}
	// Only the 2 rows visible to viewer 3 should be hidden (not Alex's private row),
	// and viewer 3's prior non-hide override on rtrend123 must be overwritten with hide.
	if len(vr.Rows) != 2 {
		t.Fatalf("expected exactly 2 hidden rows for viewer 3 (excluding Alex's private row), got %+v", vr.Rows)
	}
	for _, ov := range vr.Rows {
		if ov.Row == "ralexonly" {
			t.Fatalf("viewer 3 variant leaked/hid viewer 2's private row: %+v", vr.Rows)
		}
		if ov.Placement == nil || ov.Placement.Mode != core.PlacementHide {
			t.Fatalf("expected hide override for %s, got %+v", ov.Row, ov)
		}
	}
	if page.Rows[0].Placement.Audience.Mode != core.AudienceOnly || page.Rows[0].Placement.Audience.Viewers[0] != 3 {
		t.Fatalf("expected viewer-only row for viewer 3, got %+v", page.Rows[0].Placement.Audience)
	}

	// Reset viewer 3 variant via real DecideApproval replay; Alex's private row stays intact.
	proposeAndApprove(t, cat, svc, st, "page_reset", map[string]any{
		"page":     "home",
		"viewerId": float64(3),
	})
	afterReset := h.pages[core.PageHome]
	if afterReset.VariantFor(3) != nil || len(afterReset.Rows) != 3 {
		t.Fatalf("expected viewer 3 customizations removed and Alex's row preserved, got rows=%d variant=%+v", len(afterReset.Rows), afterReset.VariantFor(3))
	}
}

func TestViewerCatalogRulesAndTasteTools(t *testing.T) {
	h, cat, svc, st := newHomeReplayHarness(t)
	ctx := context.Background()
	p := tools.Principal{ViewerID: 1, IsOwner: true, Surface: "console"}

	// Reject owner restriction
	if _, err := callTool(t, cat, ctx, p, "viewer_catalog_rules_set", map[string]any{
		"viewerId": float64(1), "mode": "custom", "visibilityDefault": "hide",
	}); err == nil || !strings.Contains(err.Error(), "owner") {
		t.Fatalf("expected owner rejection, got %v", err)
	}

	// Reject library scope
	if _, err := callTool(t, cat, ctx, p, "viewer_catalog_rules_set", map[string]any{
		"viewerId": float64(3), "mode": "custom", "visibilityDefault": "show",
		"exclusions": []any{map[string]any{
			"mediaType": "mixed", "match": "any", "action": "hide", "scope": "library",
			"rules": []any{map[string]any{"field": "genre", "op": "is", "value": "Horror"}},
		}},
	}); err == nil || !strings.Contains(err.Error(), "library scope") {
		t.Fatalf("expected library scope rejection, got %v", err)
	}

	// Valid allowlist rules for Sam through real DecideApproval replay
	proposeAndApprove(t, cat, svc, st, "viewer_catalog_rules_set", map[string]any{
		"viewerId":          float64(3),
		"mode":              "custom",
		"visibilityDefault": "hide",
		"exclusions": []any{
			map[string]any{
				"name":      "Allow Nature & Documentary",
				"action":    "show",
				"mediaType": "mixed",
				"match":     "any",
				"rules": []any{
					map[string]any{"field": "genre", "op": "in", "value": []any{"Documentary"}},
					map[string]any{"field": "keyword", "op": "in", "value": []any{"nature", "ocean", "wildlife"}},
				},
			},
		},
	})
	if h.catalogRules[3].VisibilityDefault != "hide" || len(h.catalogRules[3].Exclusions) != 1 {
		t.Fatalf("expected saved catalog rules, got %+v", h.catalogRules[3])
	}

	// viewer_taste_set replay integrity: merge=true resolves the final override list
	// at proposal time so concurrent edits before approval cannot change what is written.
	tl, ok := cat.Lookup(ctx, p, "viewer_taste_set")
	if !ok {
		t.Fatal("viewer_taste_set not found")
	}
	tasteRes, err := tl.Execute(ctx, p, map[string]any{
		"viewerId": float64(2),
		"overrides": []any{
			map[string]any{"kind": "genre", "value": "Science", "weight": 0.9},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if tasteRes.Proposal == nil {
		t.Fatal("expected proposal")
	}
	// Simulate concurrent mutation to viewer 2's taste overrides before approval.
	h.tastes[2].Overrides = append(h.tastes[2].Overrides, core.TasteOverride{Kind: "genre", Value: "Comedy", Weight: 0.5})

	th, err := st.CreateThread(ctx, "taste")
	if err != nil {
		t.Fatal(err)
	}
	msg, err := st.AppendMessage(ctx, th.ID, "assistant", json.RawMessage(`[]`))
	if err != nil {
		t.Fatal(err)
	}
	rawDetails, _ := json.Marshal(tasteRes.Proposal.Details)
	appr, err := st.CreateApproval(ctx, agent.Approval{
		ThreadID:    th.ID,
		MessageID:   msg.ID,
		ToolName:    "viewer_taste_set",
		Category:    tasteRes.Proposal.Category,
		Description: tasteRes.Proposal.Description,
		Details:     rawDetails,
		Input:       tasteRes.Proposal.Input,
	})
	if err != nil {
		t.Fatal(err)
	}
	decided, err := svc.DecideApproval(ctx, p, appr.ID, "approved", "")
	if err != nil || decided.Status != "approved" {
		t.Fatalf("DecideApproval(viewer_taste_set) failed: err=%v status=%q reason=%q", err, decided.Status, decided.FailureReason)
	}
	if len(h.tastes[2].Overrides) != 2 {
		t.Fatalf("expected exact 2 overrides from proposal (no concurrent drift), got %+v", h.tastes[2].Overrides)
	}
}
