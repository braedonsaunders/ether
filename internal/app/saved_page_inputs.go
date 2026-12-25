package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"github.com/braedonsaunders/ether/internal/core"
)

// savedPageInputs names what a viewer's pages are made with by its content, for a page that
// is kept beyond a start (frontend.Host.SavedPageInputs). Whoever adds a right that is only
// counted in memory (frontend.PageFreshness) adds here what it counts.
func (a *App) savedPageInputs(ctx context.Context, viewer *core.Viewer) (rights, layout string, err error) {
	if a.cfg == nil || a.libraries == nil || a.safety == nil || a.personalize == nil || viewer == nil {
		return "", "", core.ErrNotAvailable
	}
	libraries, err := a.libraries.ListCurrent(ctx)
	if err != nil {
		return "", "", err
	}
	if rights, err = namedInputs(a.cfg.Get(), libraries, a.safety.Get(viewer.ID)); err != nil {
		return "", "", err
	}
	layout, err = a.homeLayoutName(ctx)
	return rights, layout, err
}

func (a *App) homeLayoutName(ctx context.Context) (string, error) {
	page, _ := a.personalize.Page(ctx, core.PageHome)
	return namedInputs(page)
}

func namedInputs(inputs ...any) (string, error) {
	sum := sha256.New()
	if err := json.NewEncoder(sum).Encode(inputs); err != nil {
		return "", err
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

// shownRows is frontend.Host.ShownRows.
func (a *App) shownRows(ctx context.Context, viewer *core.Viewer, ids []string) (map[string]string, string) {
	if a.personalize == nil || viewer == nil {
		return nil, ""
	}
	names := a.personalize.ShownHomeRows(ctx, viewer, ids)
	layout, err := a.homeLayoutName(ctx)
	if err != nil {
		return nil, ""
	}
	return names, layout
}
