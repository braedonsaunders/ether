package resolver

import (
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// maxLanguageVersions caps the extra per-language entries in Play
// Version, so a long language list cannot crowd out every other choice.
const maxLanguageVersions = 3

// languageVersionLanguages lists the audio languages Play Version offers
// a version for when resolver.languageVersions is on: the viewer's own
// ordered audio languages, else the profile's preferred languages, else
// what ranking already wants. Nil when the setting is off. A profile
// that requires one language offers only that language, since ranking
// rejects every other release anyway.
func (s *Service) languageVersionLanguages(profile core.QualityProfile, user *core.User) []string {
	if !s.resolverCfg().LanguageVersions {
		return nil
	}
	if lang := profileRequiredLanguage(profile); lang != "" {
		return []string{lang}
	}
	var src []string
	switch {
	case user != nil && len(user.AudioLanguages) > 0:
		src = user.AudioLanguages
	case len(profile.PreferredLanguages) > 0:
		src = profile.PreferredLanguages
	default:
		src = wantedAudio(profile, user, s.catalogLanguage())
	}
	langs := normalizeWantedLanguages(src)
	if len(langs) > maxLanguageVersions {
		langs = langs[:maxLanguageVersions]
	}
	return langs
}

// releaseCarriesLanguage reports whether a release reliably carries
// audio in lang, reusing the estimate a detail page already shows:
// concrete declared languages, the original on a DUAL or MULTI copy,
// and a dub named by the indexer's source language. A bare MULTI with
// none of that names no dub and matches only the original.
func releaseCarriesLanguage(rel core.Release, lang, original string) bool {
	if lang == "" {
		return false
	}
	for _, l := range estimateAudioLanguages(rel.Info, original, rel.SourceLanguage) {
		if l != "" && releaseparse.LanguageMatch(l, lang) != releaseparse.LanguageNoMatch {
			return true
		}
	}
	return false
}

// menuAudioCandidates is acceptableVariantAudio plus the releases a
// per-language version needs: a copy in one of langs stays in the menu
// pool even when ranking marked its audio unaccepted, so the language
// entry can be the best such copy. Auto's own pool order is unchanged.
func menuAudioCandidates(ranked []candidate, langs []string, t *core.Title) []candidate {
	if len(langs) == 0 {
		return acceptableVariantAudio(ranked)
	}
	original := titleOriginalLanguage(t)
	for _, c := range ranked {
		if c.langOK {
			out := make([]candidate, 0, len(ranked))
			for _, candidate := range ranked {
				if candidate.langOK {
					out = append(out, candidate)
					continue
				}
				for _, lang := range langs {
					if releaseCarriesLanguage(candidate.rel, lang, original) {
						out = append(out, candidate)
						break
					}
				}
			}
			return out
		}
	}
	return ranked
}

// wantedForLanguage puts a version's own language first, so the
// estimated default audio track of a dual-audio copy is the language
// the version was offered for.
func wantedForLanguage(wanted []string, lang string) []string {
	if lang == "" {
		return wanted
	}
	out := make([]string, 0, len(wanted)+1)
	out = append(out, lang)
	for _, w := range wanted {
		if releaseparse.LanguageMatch(w, lang) == releaseparse.LanguageNoMatch {
			out = append(out, w)
		}
	}
	return out
}

// insertLanguageVersions adds the per-language picks right after Auto
// in a menu pickVariants built, within the shared cap. Slots handle the
// same entries in the per-source and per-resolution modes.
func insertLanguageVersions(t *core.Title, vs []core.ReleaseVariant, pool []candidate, auto core.Release, langs []string, profile core.QualityProfile, allowTaller bool, wanted []string, max int) []core.ReleaseVariant {
	if len(langs) == 0 || len(vs) == 0 {
		return vs
	}
	used := make(map[string]bool, len(vs))
	for _, v := range vs {
		used[v.Release.ID] = true
	}
	eligible := make([]candidate, 0, len(pool))
	for _, c := range pool {
		if !releaseAboveProfile(c.rel, t, profile, allowTaller) {
			eligible = append(eligible, c)
		}
	}
	picks := languageVersionPicks(eligible, auto, langs, t, used)
	if len(picks) == 0 {
		return vs
	}
	out := make([]core.ReleaseVariant, 0, min(len(vs)+len(picks), max))
	out = append(out, vs[0])
	for _, rel := range picks {
		if len(out) >= max {
			break
		}
		pickWanted := wanted
		for _, lang := range langs {
			if releaseCarriesLanguage(rel, lang, titleOriginalLanguage(t)) {
				pickWanted = wantedForLanguage(wanted, lang)
				break
			}
		}
		out = append(out, core.ReleaseVariant{
			ID:      rel.ID,
			Label:   variantLabel(rel, "alt"),
			Edition: rel.Info.Edition,
			Release: rel,
			Info:    estimateVariantInfo(t, sizedForEpisode(rel), pickWanted),
		})
	}
	for _, v := range vs[1:] {
		if len(out) >= max {
			break
		}
		out = append(out, v)
	}
	return out
}

// languagePickLanguages maps each per-language pick's release ID to
// the language it was picked for, using the same selection as
// languageVersionPicks.
func languagePickLanguages(ranked []candidate, auto core.Release, langs []string, t *core.Title) map[string]string {
	used := map[string]bool{}
	if auto.ID != "" {
		used[auto.ID] = true
	}
	out := map[string]string{}
	for _, lang := range langs {
		for _, pick := range languageVersionPicks(ranked, auto, []string{lang}, t, used) {
			out[pick.ID] = lang
		}
	}
	return out
}

// languageVersionPicks returns the best ranked release carrying each
// language Auto does not already carry, in language order, skipping a
// release already used. It only reads the ranked candidates, so a
// detail page spends no extra work building it.
func languageVersionPicks(ranked []candidate, auto core.Release, langs []string, t *core.Title, used map[string]bool) []core.Release {
	if len(langs) == 0 || auto.ID == "" {
		return nil
	}
	original := titleOriginalLanguage(t)
	var out []core.Release
	for _, lang := range langs {
		if len(out) >= maxLanguageVersions {
			break
		}
		if releaseCarriesLanguage(auto, lang, original) {
			continue
		}
		for _, c := range ranked {
			if used[c.rel.ID] || c.rel.ID == auto.ID {
				continue
			}
			if releaseCarriesLanguage(c.rel, lang, original) {
				used[c.rel.ID] = true
				out = append(out, c.rel)
				break
			}
		}
	}
	return out
}
