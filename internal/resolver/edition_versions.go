package resolver

import (
	"context"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

const defaultEdition = "Theatrical"

func menuEdition(rel core.Release) string {
	if rel.ID == "" || core.IsAutoVersionSelector(rel.ID) || core.IsExplicitVersionSlotSelector(rel.ID) {
		return ""
	}
	if rel.Info.Edition == "" {
		return defaultEdition
	}
	return releaseparse.VersionEditionLabel(rel.Info.Edition)
}

// withEditionVersions uses the ranked lists already assembled for this menu.
// The viewer's profile supplies the first pick. A relaxable profile can fill
// an edition that the strict profile could not offer.
func (s *Service) withEditionVersions(ctx context.Context, req core.ResolveRequest, versions []core.ReleaseVariant, strict, pool []candidate, profile core.QualityProfile, wanted []string, searchWarm bool, limit int) []core.ReleaseVariant {
	if len(versions) == 0 || !versions[0].Auto || limit == 1 || req.Client.Download {
		return versions
	}
	seen := make(map[string]bool)
	var picks []core.Release
	add := func(rel core.Release) {
		edition := menuEdition(rel)
		if edition != "" && !seen[edition] {
			seen[edition] = true
			picks = append(picks, rel)
		}
	}
	for _, ranked := range [][]candidate{strict, pool} {
		for _, c := range ranked {
			if !releaseparse.IsStereo(c.rel.Info.Stereo3D) {
				add(c.rel)
			}
		}
	}
	add(versions[0].Release)
	if len(picks) < 2 {
		return versions
	}
	for i := 1; i < len(versions); i++ {
		versions[i].MenuEdition = menuEdition(versions[i].Release)
	}
	for _, rel := range picks {
		// An already-listed copy serves as this edition's choice. Keep its
		// configured selector and any selected language or probe facts.
		if i := slices.IndexFunc(versions[1:], func(v core.ReleaseVariant) bool {
			return v.Release.ID == rel.ID
		}); i >= 0 {
			versions[i+1].EditionSlot = true
			continue
		}
		info, ok := s.probedMediaFor(rel)
		if !ok {
			info = estimateVariantInfo(req.Title, sizedForEpisode(rel), wanted)
		}
		availability, note := s.classifyVariantAvailability(ctx, req.Title.Key, rel, false, searchWarm)
		versions = append(versions, core.ReleaseVariant{
			ID: rel.ID, Release: rel, Info: info, Label: variantLabel(rel, "alt"),
			Edition: rel.Info.Edition, MenuEdition: menuEdition(rel), EditionSlot: true,
			Availability: availability, AvailabilityNote: note,
			AboveProfileLimit: profile.MaxHeight > 0 && rel.Info.Height > profile.MaxHeight,
		})
	}
	labelEditionAuto(versions)
	return versions
}

// Auto's advertised source may change after the ranked menu was built,
// for example on resume or when the last playback decision is known.
func labelEditionAuto(versions []core.ReleaseVariant) {
	if len(versions) == 0 || !versions[0].Auto {
		return
	}
	auto := &versions[0]
	auto.MenuEdition = ""
	if edition := menuEdition(auto.Release); edition != "" && edition != defaultEdition &&
		slices.ContainsFunc(versions[1:], func(v core.ReleaseVariant) bool { return v.MenuEdition != "" }) {
		auto.MenuEdition = edition
	}
}

// List responses project already-ranked edition choices from the detail
// snapshot. A cold list read keeps the existing lightweight menu.
func appendCachedEditionVersions(slots, cached []core.ReleaseVariant) []core.ReleaseVariant {
	for _, version := range cached {
		if version.MenuEdition == "" {
			continue
		}
		i := slices.IndexFunc(slots, func(v core.ReleaseVariant) bool { return v.ID == version.ID })
		switch {
		case i >= 0:
			slots[i].MenuEdition = version.MenuEdition
			slots[i].EditionSlot = version.EditionSlot
			if version.Auto {
				slots[i].Label = version.Label
			}
		case version.EditionSlot:
			slots = append(slots, version)
		}
	}
	return slots
}
