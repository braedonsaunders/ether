package releaseparse

import (
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// ReleaseCut names the cut of the title t that a release has: one of the editions that
// are cuts, any other "<word> Cut", or the owner's own label. Two releases have the same
// cut if it is equal. It is empty where nothing names one, and for the theatrical cut,
// which is the same; said is whether the names say anything of it. The name of the
// title's own file decides if it does, for a torrent can have several cuts; file is
// empty where that is not known.
func ReleaseCut(name, file string, t *core.Title) (cut string, said bool) {
	if t == nil {
		t = &core.Title{}
	}
	of := func(name string) saidCut {
		key := strings.Join([]string{name, string(t.Type), t.Title, t.OriginalTitle, t.EnglishTitle, t.ShowTitle, t.ShowOriginalTitle, t.ShowEnglishTitle}, "\x00")
		return memoized(saidCuts, key, func(string) (c saidCut) { c.cut, c.said = namedCut(name, t); return c })
	}
	if file != "" {
		if c := of(path.Base(strings.ReplaceAll(file, "\\", "/"))); c.said {
			return c.cut, true
		}
	}
	c := of(name)
	return c.cut, c.said
}

type saidCut struct {
	cut  string
	said bool
}

// saidCuts keeps the answers by the name and the titles.
var saidCuts = newMemo[saidCut]()

func namedCut(name string, t *core.Title) (cut string, said bool) {
	if _, tag := splitEditionTag(name); tag != "" {
		words := paddedWords(tag)
		if !onlyEditions(words) {
			return strings.TrimSpace(words), true
		}
		if cut, said = cutIn(words); said {
			return cut, true
		}
	}
	words := besideTitles(name, t)
	if cut, said = cutIn(words); !said {
		cut = otherCut(strings.Fields(words))
	}
	return cut, said || cut != ""
}

var sameWords = strings.NewReplacer(" director s cut ", " directors cut ", " dir cut ", " directors cut ", " u s cut ", " us cut ", " u k cut ", " uk cut ", " alternative cut ", " alternate cut ")

// paddedWords are the words of s with a space on both sides of each.
func paddedWords(s string) string {
	return sameWords.Replace(" " + strings.Join(normalizeTitleFields(s), " ") + " ")
}

func cutIn(words string) (cut string, said bool) {
	for _, p := range editionPatterns {
		if p.cut && slices.ContainsFunc(p.needles, func(n string) bool { return strings.Contains(words, paddedWords(n)) }) {
			return p.name, true
		}
	}
	if strings.Contains(words, " dc ") {
		return "Director's Cut", true
	}
	return "", strings.Contains(words, " theatrical ")
}

// otherCut is the first "<word> cut" of words that no edition is known by, as in "us cut".
func otherCut(words []string) string {
	for i := 1; i < len(words); i++ {
		w := words[i-1]
		if words[i] == "cut" && w != "the" && strings.Trim(w, "abcdefghijklmnopqrstuvwxyz") == "" && !onlyEditions(" "+w+" ") &&
			!hasAudioOrLanguageTag(w) && !streamingServices[strings.ToUpper(w)] && !slices.Contains(boundaryKeywords, strings.ToUpper(w)) {
			return w + " cut"
		}
	}
	return ""
}

// reGroupDC is the release group DC, which the parser takes for a cut.
var reGroupDC = regexp.MustCompile(`(?i)-DC(\.\w{2,4})?$`)

var rePassedOver = regexp.MustCompile(`^(?:edition|cut|version|anniversary|collection|4k|uhd|dc|\d+(?:st|nd|rd|th))$`)

// onlyEditions reports whether a tag has nothing but editions that are known, as in
// "Extended Cut IMAX" and "40th Anniversary Edition".
func onlyEditions(words string) bool {
	for _, p := range editionPatterns {
		for _, n := range p.needles {
			words = strings.ReplaceAll(words, paddedWords(n), "  ")
		}
	}
	return !slices.ContainsFunc(strings.Fields(words), func(w string) bool { return !rePassedOver.MatchString(w) })
}

// besideTitles are the words of a name that are of no title: those behind its title,
// without the episode's own, and what its title has more than the name of t ("The
// Signal Extended (1999)").
func besideTitles(name string, t *core.Title) string {
	info, tail := parseWithTail(reGroupDC.ReplaceAllString(name, "$1"))
	rest := paddedWords(tail)
	names := []string{t.Title, t.OriginalTitle, t.EnglishTitle}
	if t.Type == core.TypeEpisode {
		if i := slices.IndexFunc(names, func(own string) bool { return own != "" && strings.Contains(rest, paddedWords(own)) }); i >= 0 {
			rest = strings.Replace(rest, paddedWords(names[i]), " ", 1)
		}
		names = []string{t.ShowTitle, t.ShowOriginalTitle, t.ShowEnglishTitle}
	}
	title := normalizeTitleFields(info.Title)
	for n := len(title); n > 0; n-- {
		if slices.ContainsFunc(names, func(known string) bool { return TitlesMatch(strings.Join(title[:n], " "), known) }) {
			return " " + strings.Join(title[n:], " ") + rest
		}
	}
	return rest
}
