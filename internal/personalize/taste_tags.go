package personalize

import (
	"context"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

type tasteTags struct {
	from *Taste
	tags []string
}

// TasteTags names what the viewer likes, for choosing between a title's saved
// images. A page asks once per card, so the names are worked out once per
// taste model. A viewer without a model yet gets one built in the background.
func (e *Engine) TasteTags(ctx context.Context, user *core.User) []string {
	if user == nil || user.ID <= 0 {
		return nil
	}
	ctx = withTasteDetail(core.WithCatalogViewer(ctx, user))
	ts := e.detailedTaste(ctx, e.readyViewerModel(ctx, user))
	if ts == nil {
		e.ensureModel(user.ID)
		return nil
	}
	e.tasteTagsMu.Lock()
	kept := e.tasteTags[user.ID]
	e.tasteTagsMu.Unlock()
	if kept.from == ts {
		return kept.tags
	}
	kept = tasteTags{from: ts, tags: profileTags(ts.Profile(nil))}
	e.tasteTagsMu.Lock()
	if e.tasteTags == nil {
		e.tasteTags = map[int64]tasteTags{}
	}
	e.tasteTags[user.ID] = kept
	e.tasteTagsMu.Unlock()
	return kept.tags
}

func profileTags(p *core.TasteProfile) []string {
	var tags []string
	for _, g := range p.Genres {
		if g.Weight > 0 {
			tags = append(tags, strings.ToLower(g.Name))
		}
	}
	for _, person := range p.People {
		if person.Weight > 0 {
			tags = append(tags, strings.ToLower(person.Name))
		}
	}
	for _, kw := range p.Keywords {
		if kw.Weight > 0 {
			tags = append(tags, strings.ToLower(kw.Name))
		}
	}
	return tags
}
