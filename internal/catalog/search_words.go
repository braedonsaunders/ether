package catalog

import (
	"math"
	"slices"
	"unicode"
)

// nextSearchPrefix returns the first string after all that begin with prefix, in
// the order of their bytes, or "" when there is none.
func nextSearchPrefix(prefix string) string {
	runes := []rune(prefix)
	for len(runes) > 0 {
		r := runes[len(runes)-1]
		switch {
		case r < 0xD7FF, r >= 0xE000 && r < unicode.MaxRune:
			runes[len(runes)-1] = r + 1
			return string(runes)
		case r == 0xD7FF:
			runes[len(runes)-1] = 0xE000
			return string(runes)
		default:
			runes = runes[:len(runes)-1]
		}
	}
	return ""
}

// quantizeSearchImpactRank is a title's popularity as search ranks it, in
// thousandths of a score.
func quantizeSearchImpactRank(popularity float64, votes int) int64 {
	return int64(math.Floor(1000.0*popularityPrior(float64(float32(popularity)), votes) + 1e-9))
}

// One- and two-deletion signatures locate plausible distinct vocabulary words.
// Two-deletion signatures apply only to medium-length words (7..16 runes) so
// long compound tokens stay linear.
func spellingSignatures(word string, edits int) []string {
	runes := []rune(word)
	edits = min(edits, 2)
	if len(runes) < 7 || len(runes) > 16 {
		edits = min(edits, 1)
	}
	seen := map[string]struct{}{word: {}}
	for i := range runes {
		if edits == 0 {
			break
		}
		seen[string(runes[:i])+string(runes[i+1:])] = struct{}{}
		if edits == 1 {
			continue
		}
		for j := i + 1; j < len(runes); j++ {
			seen[string(runes[:i])+string(runes[i+1:j])+string(runes[j+1:])] = struct{}{}
		}
	}
	out := make([]string, 0, len(seen))
	for signature := range seen {
		out = append(out, signature)
	}
	slices.Sort(out)
	return out
}
