package releaseparse

import (
	"slices"
	"strings"
)

// filmTitleFillers are words that release names leave out of a title or write in
// another way.
var filmTitleFillers = map[string]bool{"the": true, "a": true, "an": true, "and": true}

// otherWorks are words that make a longer name something else than the film.
var otherWorks = map[string]bool{
	"making": true, "behind": true, "inside": true, "trailer": true, "teaser": true, "look": true, "special": true, "interview": true,
	"parody": true, "soundtrack": true, "featurette": true, "documentary": true, "story": true, "vs": true, "versus": true, "return": true, "sequel": true,
}

// SameFilmWords compares two titles that differ at most in "and", "&" and a lost
// apostrophe ("Anna Peter s Winter" for "Anna & Peter's Winter").
func SameFilmWords(got, want string) bool {
	words := func(title string) string {
		return strings.Join(slices.DeleteFunc(strings.Fields(NormalizeTitle(title)), func(word string) bool { return word == "and" }), "")
	}
	g, w := words(got), words(want)
	return len(w) >= 5 && g == w
}

// FilmTitleWithin compares a release's title with a film's more loosely than
// TitlesMatch, for names long enough that nothing else is likely to be meant. It lets
// pass: "and", "&", articles and a lost apostrophe; up to three words of a series or
// an original title in front; and the number of a part behind a title that has a
// subtitle. The caller has to make sure that no other film has exactly this name.
func FilmTitleWithin(got, want string) bool {
	g, w := filmTitleWords(got), filmTitleWords(want)
	if len(g) == 0 || len(w) < 2 {
		return false
	}
	spoken := len(normalizeTitleFields(want))
	same := func(words []string) bool { return strings.Join(words, "") == strings.Join(w, "") }
	if spoken >= 3 && same(g) {
		return true
	}
	if n := len(g); n > 2 && strings.Contains(want, ":") && g[n-2] == "pt" && (g[n-1] == "1" || g[n-1] == "2") && !slices.Contains(w, "pt") && same(g[:n-2]) {
		return true
	}
	if spoken < 4 {
		return false
	}
	for front := 1; front <= 3 && front < len(g); front++ {
		if !slices.ContainsFunc(g[:front], func(word string) bool { return otherWorks[word] }) && same(g[front:]) {
			return true
		}
	}
	return false
}

func filmTitleWords(title string) []string {
	return slices.DeleteFunc(canonicalTokens(strings.Join(normalizeTitleFields(title), " ")), func(word string) bool { return filmTitleFillers[word] })
}

// FilmTitles returns a release's title as it was read, and without the language and
// the edition that some names put between the title and the year.
func FilmTitles(title string) []string {
	titles := []string{title}
	for range 4 {
		short, ok := StripTrailingLanguage(title)
		if !ok {
			short, ok = stripTrailingEdition(title)
		}
		if !ok {
			break
		}
		title = short
		titles = append(titles, title)
	}
	return titles
}

var trailingEditions = [][]string{
	{"directors", "cut"}, {"director", "s", "cut"}, {"final", "cut"}, {"extended", "cut"}, {"theatrical", "cut"}, {"extended", "edition"}, {"special", "edition"}, {"anniversary", "edition"},
	{"remastered"}, {"restored"}, {"extended"}, {"uncut"}, {"unrated"}, {"imax"}, {"criterion"}, {"theatrical"}, {"proper"}, {"repack"}, {"internal"}, {"multi"}, {"dubbed"}, {"subbed"},
}

func stripTrailingEdition(title string) (string, bool) {
	words := strings.Fields(strings.ReplaceAll(title, ".", " "))
	for _, edition := range trailingEditions {
		at := len(words) - len(edition)
		if at > 0 && slices.EqualFunc(words[at:], edition, strings.EqualFold) {
			return strings.Join(words[:at], " "), true
		}
	}
	return title, false
}
