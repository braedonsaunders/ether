package selection

import (
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
)

// EffectiveLocale returns the canonical viewer locale, falling back to the
// server's default catalog language and finally "en".
func EffectiveLocale(viewerLang, defaultLang string) string {
	if loc := Locale(viewerLang); loc != "" {
		return loc
	}
	if loc := Locale(defaultLang); loc != "" {
		return loc
	}
	return "en"
}

// MatchesViewerLocale reports whether candidateLang is a non-empty language tag
// matching viewerLocale (same base language and compatible script). Textless
// candidates (empty candidateLang) never match.
func MatchesViewerLocale(viewerLocale, candidateLang string) bool {
	if candidateLang == "" {
		return false
	}
	want := Locale(viewerLocale)
	cand := Locale(candidateLang)
	if want == "" || cand == "" {
		return false
	}
	return match(want, cand)
}

// PickTitledLandscape selects the best existing titled landscape artwork in the
// viewer's language from TMDB language-tagged backdrops and connected provider
// landscape thumbs (such as fanart.tv moviethumb/tvthumb).
//
// A backdrop or thumb without a language (ISO639 == "") is textless: it is
// never treated as titled artwork, so Wide and Hero cards fall back to the
// server-composited backdrop + logo instead.
func PickTitledLandscape(viewerLocale string, images *core.ArtworkImages, validPath func(string) bool) (path, lang string) {
	if images == nil {
		return "", ""
	}
	want := Locale(viewerLocale)
	if want == "" {
		return "", ""
	}

	var best core.ArtworkImageFile
	for _, f := range slices.Concat(images.Backdrops, images.Thumbs) {
		if f.FilePath == "" || !MatchesViewerLocale(want, f.ISO639) ||
			validPath != nil && !validPath(f.FilePath) ||
			f.Width > 0 && f.Height > 0 && f.Width <= f.Height {
			continue
		}
		if best.FilePath == "" || f.VoteAvg > best.VoteAvg || f.VoteAvg == best.VoteAvg && f.Width > best.Width {
			best = f
		}
	}
	return best.FilePath, best.ISO639
}
