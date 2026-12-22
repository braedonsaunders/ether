package silo

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/quality"
)

// listedSourceVersions reads the catalogue versions for one item without
// opening a source or asking a provider to resolve one.
func (i *instance) listedSourceVersions(r *http.Request, scope frontend.VersionScope, detail frontend.ItemDetail) ([]frontend.Version, error) {
	versions := selectableVersions(detail.Versions)
	if len(versions) == 0 && !detail.Title.Key.IsPluginKey() && i.host.Editions != nil {
		listed, err := i.host.Editions.Editions(r.Context(), scope.Viewer, scope.Device, detail.Title.Key)
		if err != nil {
			return nil, err
		}
		versions = selectableVersions(listed)
	}
	return versions, nil
}

func selectableVersions(versions []frontend.Version) []frontend.Version {
	out := make([]frontend.Version, 0, len(versions))
	for _, version := range versions {
		if version.ID != "" {
			out = append(out, version)
		}
	}
	return out
}

// Browse lists authorized version selectors only. Opening a leaf source
// belongs to playback. A catalog item never plans or probes; watch and the
// versions list do when the catalogue has no probed copy.
func (i *instance) sourceVersions(r *http.Request, scope frontend.VersionScope, detail frontend.ItemDetail, versions []frontend.Version) ([]frontend.Version, []frontend.SourceOffer, error) {
	// Existing Silo clients decode file IDs as integers. Only clients that
	// can return the complete string opt into the write-free format.
	if r.Header.Get("X-Silo-Source-Offers") != "token-v1" {
		r = r.WithContext(frontend.WithLegacySourceOffers(r.Context()))
	}
	if i.host.SourceOffers == nil {
		return nil, nil, frontend.ErrSourceGone
	}
	// A plugin library item has no catalogue editions and no detail source:
	// the broker plans it only through a version handle from its own menu.
	if len(versions) == 0 && detail.Title.Key.IsPluginKey() {
		return i.pluginVersions(r, scope, detail)
	}
	if len(versions) > 128 {
		return nil, nil, frontend.ErrSourceGone
	}
	// A background menu refresh can remove a selector between issuing its
	// version handle and authorizing the source offers. Recheck the original
	// candidates once so a stale selector does not discard the valid ones.
	for attempt := 0; ; attempt++ {
		listed, offers, err := i.issueListedSourceOffers(r, scope, detail.Title.Key, versions)
		if errors.Is(err, frontend.ErrNotFound) && attempt == 0 {
			continue
		}
		if err == nil && len(listed) == 0 {
			return i.probedVersion(r, scope, detail)
		}
		return listed, offers, err
	}
}

func (i *instance) issueListedSourceOffers(r *http.Request, scope frontend.VersionScope, key frontend.RatingKey, versions []frontend.Version) ([]frontend.Version, []frontend.SourceOffer, error) {
	if source, ok := i.host.SourceOffers.(frontend.ListedSourceOffers); ok && len(versions) > 0 {
		return source.IssueListedSourceOffers(r.Context(), scope, key, versions)
	}
	targets := make([]frontend.SourceOfferTarget, 0, len(versions))
	if len(versions) > 0 {
		releases := make([]string, 0, len(versions))
		for _, version := range versions {
			releases = append(releases, version.ID)
		}
		batch, ok := i.host.VersionHandles.(frontend.VersionHandleBatch)
		if !ok {
			return nil, nil, frontend.ErrSourceGone
		}
		ctx := frontend.WithQuietIdentity(r.Context())
		var handles map[string]string
		var err error
		if source, ok := i.host.VersionHandles.(frontend.AvailableVersionHandles); ok {
			handles, err = source.IssueAvailableVersions(ctx, scope, key, releases)
			if errors.Is(err, frontend.ErrNotFound) {
				// The former point fallback also admitted no versions.
				err = nil
			}
		} else {
			handles, err = batch.IssueBatch(ctx, scope, key, releases)
			if errors.Is(err, frontend.ErrNotFound) {
				// Older hosts expose only the all-or-nothing batch.
				handles, err = map[string]string{}, nil
				for _, release := range releases {
					if handle, e := i.host.VersionHandles.Issue(ctx, scope, key, release); e == nil && handle != "" {
						handles[release] = handle
					}
				}
			}
		}
		if err != nil {
			return nil, nil, err
		}
		kept := make([]frontend.Version, 0, len(versions))
		for _, version := range versions {
			if handles[version.ID] == "" {
				continue
			}
			kept = append(kept, version)
			target := frontend.SourceOfferTarget{Item: key, VersionHandle: handles[version.ID], EstimatedAudio: frontend.EstimatedAudioLanguages(version.Media)}
			if version.ReleaseID != version.ID && !strings.HasPrefix(version.ReleaseID, frontend.VersionSelectorPrefix) {
				target.ListedRelease = version.ReleaseID
			}
			targets = append(targets, target)
		}
		versions = kept
	}
	if len(targets) == 0 {
		return nil, nil, nil
	}
	offers, err := i.host.SourceOffers.IssueBatch(r.Context(), scope, targets)
	if err != nil {
		return nil, nil, err
	}
	if len(offers) != len(versions) {
		return nil, nil, frontend.ErrSourceGone
	}
	return versions, offers, nil
}

// detailOpensSource is an explicit file request. Catalog item browse stays on
// catalogue editions. Watch and the versions list each open one leaf, because
// playback needs that file id before the client can start.
func detailOpensSource(path string) bool {
	return strings.HasSuffix(path, "/versions") || strings.HasPrefix(path, "/api/v2/watch/")
}

// probedVersion opens one source for watch and the versions list. Item browse
// stays on catalogue data; a leaf open belongs to an explicit file request.
func (i *instance) probedVersion(r *http.Request, scope frontend.VersionScope, detail frontend.ItemDetail) ([]frontend.Version, []frontend.SourceOffer, error) {
	planner, ok := i.host.Sessions.(frontend.DetailPlanner)
	if i.host.SourceOffers == nil || !detailOpensSource(r.URL.Path) {
		return nil, nil, nil
	}
	if date := i.host.FutureRelease(r.Context(), detail.Title, time.Now()); !date.IsZero() {
		return nil, nil, &frontend.UnreleasedError{Title: detail.Title.Title, Date: date}
	}
	if !ok {
		return nil, nil, nil
	}
	plan, err := planner.DetailPlan(r.Context(), frontend.PlanRequest{
		Viewer:   scope.Viewer,
		Device:   scope.Device,
		Protocol: scope.Protocol,
		Item:     detail.Title.Key,
		Caps:     scope.Caps,
		Intent:   frontend.PlayIntent{Options: frontend.DecideOptions{DirectPlay: true, AudioStream: -1, SubtitleStream: -1}},
	})
	if err != nil {
		err = i.host.UnreleasedPlaybackError(r.Context(), frontend.ItemRequest{Viewer: scope.Viewer, Device: scope.Device, Key: detail.Title.Key}, time.Now(), err)
		if errors.Is(err, frontend.ErrUnreleased) {
			return nil, nil, err
		}
	}
	if err != nil || plan.DetailSource == "" || plan.ETag == "" {
		return nil, nil, nil
	}
	offers, err := i.host.SourceOffers.IssueBatch(r.Context(), scope, []frontend.SourceOfferTarget{{
		Item: detail.Title.Key, DetailSource: plan.DetailSource, ETag: plan.ETag,
	}})
	if err != nil {
		return nil, nil, err
	}
	if len(offers) != 1 {
		return nil, nil, frontend.ErrSourceGone
	}
	if detail.CanPlay == nil || *detail.CanPlay {
		plan.Media = frontend.ProjectSourceTracks(r.Context(), i.host.Subtitles, frontend.SourceTrackRequest{
			Access: frontend.SessionAccess{Viewer: scope.Viewer, Device: scope.Device, Protocol: scope.Protocol},
			Title:  &detail.Title, Media: plan.Media,
			ReleaseID: plan.ReleaseID, ReleaseName: plan.ReleaseName, SourceRevision: plan.ETag,
		})
	}
	release := frontend.Release{Name: plan.ReleaseName, Info: quality.VersionReleaseInfo(plan.ReleaseName)}
	display := quality.VariantDisplay(frontend.ReleaseVariant{Release: release, Info: plan.Media}, detail.Title.Type == "movie")
	return []frontend.Version{{ID: plan.DetailSource, Media: plan.Media, Display: display}}, offers, nil
}

// pluginVersions lists a plugin library item's own version menu (its Auto
// slot and the sources its resolver returned) as version-handle offers.
// Without it a plugin item fell through to probedVersion, whose detail-source
// offer the broker refuses for plugin keys, so no plugin item could play.
// The menu asks the plugin's resolver, so like probedVersion it runs only for
// watch and the versions list, never for item browse.
func (i *instance) pluginVersions(r *http.Request, scope frontend.VersionScope, detail frontend.ItemDetail) ([]frontend.Version, []frontend.SourceOffer, error) {
	if i.host.Editions == nil || i.host.VersionHandles == nil || i.host.SourceOffers == nil || !detailOpensSource(r.URL.Path) {
		return nil, nil, nil
	}
	batch, ok := i.host.VersionHandles.(frontend.VersionHandleBatch)
	if !ok {
		return nil, nil, nil
	}
	title := detail.Title
	// Watch and /versions are explicit playback/version requests: clear
	// LocalResponse and tag IndexerPurposePlayback so cold plugin items invoke
	// /resolve instead of returning empty cache-only results.
	vctx := frontend.WithQuietIdentity(frontend.WithoutLocalResponse(frontend.WithIndexerPurpose(r.Context(), frontend.IndexerPurposePlayback)))
	req := frontend.ResolveRequest{Title: &title, Client: scope.Caps, User: scope.Viewer}
	var (
		variants []frontend.ReleaseVariant
		err      error
	)
	if slots, ok := i.host.Editions.(frontend.VersionSlots); ok {
		variants, err = slots.VersionSlots(vctx, req, frontend.MaxVariants, true)
	} else {
		variants, err = i.host.Editions.Variants(vctx, req, frontend.MaxVariants)
	}
	if errors.As(err, new(*frontend.IndexersPausedError)) {
		return nil, nil, err
	}
	if err != nil || len(variants) == 0 {
		return nil, nil, nil
	}
	versions := make([]frontend.Version, 0, len(variants))
	releases := make([]string, 0, len(variants))
	seen := make(map[string]bool, len(variants))
	for _, variant := range variants {
		id := variant.ID
		if id == "" {
			id = variant.Release.ID
		}
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		versions = append(versions, frontend.Version{ID: id, ReleaseID: variant.Release.ID, Name: variant.Label, Edition: variant.Edition, Media: variant.Info, Display: quality.VariantDisplay(variant, title.Type == "movie")})
		releases = append(releases, id)
	}
	if len(versions) == 0 {
		return nil, nil, nil
	}
	handles, err := batch.IssueBatch(vctx, scope, title.Key, releases)
	if err != nil {
		return nil, nil, nil
	}
	targets := make([]frontend.SourceOfferTarget, 0, len(versions))
	kept := versions[:0]
	for _, version := range versions {
		if handles[version.ID] == "" {
			continue
		}
		kept = append(kept, version)
		targets = append(targets, frontend.SourceOfferTarget{Item: title.Key, VersionHandle: handles[version.ID], EstimatedAudio: frontend.EstimatedAudioLanguages(version.Media)})
	}
	if len(targets) == 0 {
		return nil, nil, nil
	}
	offers, err := i.host.SourceOffers.IssueBatch(vctx, scope, targets)
	if err != nil || len(offers) != len(kept) {
		return nil, nil, nil
	}
	return kept, offers, nil
}
