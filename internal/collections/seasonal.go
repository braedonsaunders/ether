package collections

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

const seasonalSlugPrefix = "home-holiday-"

// LayoutSeasonalRow materializes a collection only when an active Home slot
// asks for it. Its stable ID makes concurrent requests safe across nodes.
func (s *Service) LayoutSeasonalRow(ctx context.Context, user *core.User, hc core.HubContext, template string) (*core.CollectionRow, error) {
	id := seasonalSlugPrefix + template
	row, err := s.rowByID(ctx, id)
	if errors.Is(err, core.ErrNotFound) {
		if err = s.ensureSeasonalCollection(ctx, id, template); err == nil {
			row, err = s.rowByID(ctx, id)
		}
	}
	if err != nil {
		return nil, err
	}
	// Refresh an existing build on demand at the template's usual cadence.
	// First builds use the normal collection serving path below.
	if !row.lastBuilt.IsZero() && s.due(row) {
		bctx, cancel := context.WithTimeout(ctx, homeRowWait)
		_, _ = s.build(bctx, row)
		cancel()
	}
	return s.LayoutRow(ctx, user, hc, id)
}

// seasonalSpecJSON is the document LayoutSeasonalRow saves for a holiday
// template. Only holidays with a built-in template have one.
func seasonalSpecJSON(template string) (string, error) {
	if !slices.ContainsFunc(core.Holidays, func(h core.HolidayInfo) bool {
		return template != "" && core.SeasonalTemplate(h.ID) == template
	}) {
		return "", core.ErrNotFound
	}
	i := slices.IndexFunc(templateDefs, func(d templateDef) bool { return d.id == template })
	if i < 0 {
		return "", core.ErrNotFound
	}
	def := templateDefs[i]
	spec := cloneSpec(def.spec)
	spec.TemplateID, spec.Description = template, def.desc
	spec.BrowseInApps = false
	Normalize(&spec)
	return specJSON(spec)
}

// seasonalInputRevision is the revision of a Home seasonal slot's template.
// Before the slot first loads, the holiday collection is not saved yet, so
// the revision comes from the document LayoutSeasonalRow will save; once it
// is saved, from the saved document. Both read the same JSON, so saving the
// collection does not move the slot to a new owner-row scope. It never
// writes: materializing stays on the background publication.
func (s *Service) seasonalInputRevision(ctx context.Context, user *core.User, template string) (string, error) {
	row, err := s.rowByID(ctx, seasonalSlugPrefix+template)
	switch {
	case err == nil:
		if !visible(row, user) {
			return "", core.ErrNotFound
		}
		return fmt.Sprintf("%x", sha256.Sum256([]byte(row.rawSpec))), nil
	case !errors.Is(err, core.ErrNotFound):
		return "", err
	}
	raw, err := seasonalSpecJSON(template)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(raw))), nil
}

func (s *Service) ensureSeasonalCollection(ctx context.Context, slug, template string) error {
	raw, err := seasonalSpecJSON(template)
	if err != nil {
		return err
	}
	id, now := etherRowStableID(slug), s.now().Unix()
	args := append([]any{id, slug, now, now}, specDocumentArgs(raw)...)
	if _, err := s.db.ExecContext(ctx, `INSERT INTO collections_specs(id,slug,builtin,created_at,updated_at,spec_json,browse_group,browse_rank,browse_type,browse_mode,card_name_folded)
		VALUES(?,?,1,?,?,?,?,?,?,?,?) ON CONFLICT(id) DO NOTHING`, args...); err != nil {
		return fmt.Errorf("save holiday collection: %w", err)
	}
	s.forgetRowMemo(ctx)
	return nil
}

func (row *specRow) seasonal() bool {
	return row.builtin && strings.HasPrefix(row.slug, seasonalSlugPrefix)
}
