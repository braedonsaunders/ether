package app

import (
	"context"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/safety"
	"github.com/braedonsaunders/ether/internal/selfservice"
)

// maxVersionChoices bounds how many remembered versions one request reads.
const maxVersionChoices = 500

// versionChoice is one remembered version on a viewer's "Your choices" list.
// A show the viewer picked a version in is one entry with its episodes.
type versionChoice struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	Kind    string `json:"kind"` // "movie", "show" or "episode"
	Season  int    `json:"season,omitempty"`
	Episode int    `json:"episode,omitempty"`
	Label   string `json:"label"`

	keys []core.RatingKey
}

// selfServiceOwnLimits reports which limits u set themselves: the owner's
// lock on their own page, so an unlocked limit is the viewer's.
func (a *App) selfServiceOwnLimits(u *core.User) safety.OwnLimits {
	if u == nil || u.IsOwner {
		return safety.OwnLimits{}
	}
	doc := a.selfServiceStore().Cached(context.Background(), u.ID)
	return safety.OwnLimits{
		Rating:  !doc.Locked(selfservice.KeyRating, true),
		Hours:   !doc.Locked(selfservice.KeyBedtime, true),
		Blocked: !doc.Locked(selfservice.KeyBlocked, true),
	}
}

// versionChoices lists the versions the viewer picked in any app and Ether
// remembers, newest first. Titles they may not see are left out.
func (a *App) versionChoices(ctx context.Context, st *selfServiceState) []versionChoice {
	out := []versionChoice{}
	if a.resolver == nil {
		return out
	}
	stored := a.resolver.ViewerChoices(st.user.ID)
	if len(stored) > maxVersionChoices {
		stored = stored[:maxVersionChoices]
	}
	if len(stored) == 0 {
		return out
	}
	keys := make([]core.RatingKey, 0, len(stored))
	for _, vc := range stored {
		if !vc.Key.IsPluginKey() {
			keys = append(keys, vc.Key)
		}
	}
	titles := map[core.RatingKey]core.Title{}
	if a.catalog != nil && len(keys) > 0 {
		if found, err := a.catalog.CachedGetMany(ctx, keys); err == nil {
			titles = found
		}
	}
	shows := map[core.RatingKey]int{}
	parents := make([]core.RatingKey, len(stored))
	for i, vc := range stored {
		title, ok := titles[vc.Key]
		if !ok && vc.Key.IsPluginKey() {
			if t, err := a.pluginTitleDetail(ctx, vc.Key); err == nil && t != nil {
				title, ok = *t, true
				titles[vc.Key] = title
			}
		}
		if ok {
			parents[i] = title.ShowKey
		}
		if parents[i] == 0 && vc.Key.Kind() == core.KindEpisode && vc.Key.TMDB() > 0 {
			parents[i] = core.ShowKey(vc.Key.TMDB())
		}
		if vc.Scope == "show" {
			shows[vc.Key] = -1
		}
	}
	adult := a.adultLibraries(ctx)
	hidden := func(t core.Title) bool {
		return a.safety != nil && !a.safety.Allowed(st.allowed, &t) ||
			adult[t.LibraryID] && st.doc.HiddenLibrary(int64(t.LibraryID), true)
	}
	for _, vc := range stored {
		title, known := titles[vc.Key]
		if known && hidden(title) {
			continue
		}
		entry := versionChoice{ID: vc.Key.String(), Label: a.resolver.ViewerChoiceLabel(ctx, vc), keys: []core.RatingKey{vc.Key}}
		switch {
		case vc.Scope == "show":
			entry.Kind, entry.Title = "show", title.Title
			shows[vc.Key] = len(out)
		case title.Type == core.TypeEpisode || vc.Key.Kind() == core.KindEpisode:
			entry.Kind, entry.Title = "episode", title.ShowTitle
			entry.Season, entry.Episode = title.Season, title.Episode
			if !known {
				entry.Season, entry.Episode = vc.Key.Season(), vc.Key.Episode()
			}
		default:
			entry.Kind, entry.Title = "movie", title.Title
		}
		if entry.Title == "" {
			entry.Title = vc.Release.Name
		}
		out = append(out, entry)
	}
	// An episode's pick goes with its show's: one entry clears both.
	index := map[core.RatingKey]int{}
	for i, vc := range stored {
		index[vc.Key] = i
	}
	folded := out[:0]
	for _, entry := range slices.Clone(out) {
		parent := parents[index[entry.keys[0]]]
		if at, ok := shows[parent]; entry.Kind == "episode" && ok && at >= 0 {
			continue
		}
		if entry.Kind == "show" {
			for i, vc := range stored {
				if parents[i] == entry.keys[0] && vc.Key != entry.keys[0] {
					entry.keys = append(entry.keys, vc.Key)
				}
			}
		}
		folded = append(folded, entry)
	}
	return folded
}

// clearVersionChoices puts the listed entries back to automatic. Only the
// viewer's own entries can match; an id that is already gone is ignored.
func (a *App) clearVersionChoices(ctx context.Context, st *selfServiceState, ids []string) error {
	var keys []core.RatingKey
	for _, entry := range a.versionChoices(ctx, st) {
		if slices.Contains(ids, entry.ID) {
			keys = append(keys, entry.keys...)
		}
	}
	if len(keys) == 0 {
		return nil
	}
	_, err := a.resolver.ClearViewerChoiceKeys(ctx, st.user.ID, keys)
	return err
}
