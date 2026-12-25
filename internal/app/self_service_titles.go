package app

import (
	"context"
	"strings"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/selfservice"
)

// selfServiceTitle is one movie or show a viewer can pick to hide.
type selfServiceTitle struct {
	Key   string `json:"key"`
	Title string `json:"title"`
	Year  int    `json:"year,omitempty"`
	Type  string `json:"type"`
}

const maxSelfServiceTitles = 12

// SearchTitles finds movies and shows for the viewer's own hide rules. It is
// the viewer's own search, so it never names a title the owner's rules or a
// parent's limits keep from them.
func (m selfServicePortal) SearchTitles(ctx context.Context, viewerID int64, query string) (any, error) {
	st, err := m.load(ctx, viewerID)
	if err != nil {
		return nil, err
	}
	if st.user.IsOwner || !selfservice.Allowed(selfservice.KeyCatalogue, st.kid) {
		return nil, admin.SelfServiceLocked("A parent or the server owner manages this setting.")
	}
	out := []selfServiceTitle{}
	query = strings.TrimSpace(query)
	if utf8.RuneCountInString(query) > 100 {
		return nil, admin.SelfServiceInvalid("Use a shorter search.")
	}
	if utf8.RuneCountInString(query) >= 2 && m.a.frontends != nil && m.a.frontends.designerExperience != nil {
		page, err := m.a.frontends.designerExperience.Service.Search(ctx, st.allowed, core.Device{ID: "ether-my-settings"}, query, frontend.ItemQuery{
			Types: []core.MediaType{core.TypeMovie, core.TypeShow}, CatalogueOnly: true, Limit: maxSelfServiceTitles,
		})
		if err != nil {
			return nil, err
		}
		out = pickableTitles(page.Page.Items)
	}
	return map[string]any{"titles": out}, nil
}

// pickableTitles keeps the movies and shows a hide rule can name.
func pickableTitles(items []core.Title) []selfServiceTitle {
	out := []selfServiceTitle{}
	for _, t := range items {
		if len(out) == maxSelfServiceTitles {
			break
		}
		if !t.Key.IsTitleKey() || t.Title == "" || (t.Type != core.TypeMovie && t.Type != core.TypeShow) {
			continue
		}
		out = append(out, selfServiceTitle{Key: t.Key.String(), Title: t.Title, Year: t.Year, Type: string(t.Type)})
	}
	return out
}
