package releaseparse

import (
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// Marks of the country in which a series is made, as release names put them behind
// its title.
var countryMarks = map[string][]string{
	"us": {"US", "United States of America", "United States"}, "uk": {"GB", "UK", "United Kingdom"}, "gb": {"GB", "UK", "United Kingdom"},
	"au": {"AU", "Australia"}, "nz": {"NZ", "New Zealand"}, "ca": {"CA", "Canada"}, "ie": {"IE", "Ireland"}, "za": {"ZA", "South Africa"},
	"be": {"BE", "Belgium"}, "nl": {"NL", "Netherlands"}, "de": {"DE", "Germany"}, "fr": {"FR", "France"}, "se": {"SE", "Sweden"},
	"dk": {"DK", "Denmark"}, "fi": {"FI", "Finland"}, "no": {"NO", "Norway"},
}

// CountryMark splits a trailing country mark from a release's series title.
func CountryMark(title string) (stem string, countries []string, ok bool) {
	fields := strings.Fields(title)
	if len(fields) < 2 {
		return "", nil, false
	}
	countries, ok = countryMarks[strings.ToLower(fields[len(fields)-1])]
	return strings.Join(fields[:len(fields)-1], " "), countries, ok
}

// MarkedSeriesMatches reports a title that is want with the mark of a country in
// which that series is made.
func MarkedSeriesMatches(title, want string, countries []string) bool {
	stem, marked, ok := CountryMark(title)
	return ok && slices.ContainsFunc(marked, func(country string) bool { return slices.Contains(countries, country) }) && TitlesMatch(stem, want)
}

// DatedSeriesMatches reports a daily broadcast under a shorter name of the series
// want: "Sam Pell" for "Late Harbour with Sam Pell". One word is too little to know it.
func DatedSeriesMatches(info core.ReleaseInfo, want string) bool {
	if _, dated := SingleBroadcastDate(info); !dated {
		return false
	}
	short, full := strings.Fields(NormalizeTitle(info.Title)), strings.Fields(NormalizeTitle(want))
	if len(short) < 2 || len(short) >= len(full) {
		return false
	}
	for i := range full[:len(full)-len(short)+1] {
		if slices.Equal(full[i:i+len(short)], short) {
			return true
		}
	}
	return false
}

// BroadcastWords are the words behind the date of a daily broadcast, before the
// release metadata: its guest or its title.
func BroadcastWords(name string) []string {
	stem := normalizeSpanishCapRange(name)
	spaced := spacify(stem)
	date, ok := parseAirDate(stem, spaced)
	if !ok || date.spacedEnd >= len(spaced) {
		return nil
	}
	words, _, boundary := splitEpisodeTail(strings.Fields(strings.Trim(spaced[date.spacedEnd:], " -")))
	if !boundary {
		return nil
	}
	return words
}

// EpisodeNamed reports an episode's title that has those words in it, one after the
// other: "Ann Quay" in "Ann Quay, Tom Orrin".
func EpisodeNamed(title string, words []string) bool {
	want, full := strings.Fields(NormalizeTitle(strings.Join(words, " "))), strings.Fields(NormalizeTitle(title))
	if len(want) == 0 || len(strings.Join(want, "")) < 4 {
		return false
	}
	for i := 0; i+len(want) <= len(full); i++ {
		if slices.Equal(full[i:i+len(want)], want) {
			return true
		}
	}
	return false
}
