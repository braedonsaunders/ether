package releaseparse

import (
	"slices"
	"strings"
	"unicode"

	"github.com/braedonsaunders/ether/internal/core"
)

// cinemaWords say, alone or as two words, that a copy is from a cinema or from
// before the release.
var cinemaWords = []string{
	"CAM", "CAMRIP", "HDCAM", "HD CAM", "HQCAM", "HQ CAM", "NEWCAM",
	"TS", "HDTS", "HD TS", "TSRIP", "TS RIP", "TELESYNC", "TC", "HDTC", "HD TC", "TCRIP", "TC RIP", "TELECINE",
	"CAM2DVD", "TS2DVD", "TC2DVD",
	"PDVD", "PREDVD", "PRE DVD", "PREDVDRIP", "HDPRE", "HQ PRE",
	"SCR", "SCREENER", "DVDSCR", "BDSCR", "WEBSCR", "DVDSCREENER", "R5", "R6", "WORKPRINT",
}

// NamesCinema reports whether any word of a release's or a file's name says that,
// whatever other source it names beside it. Parse, which has to name one source,
// goes by the stronger claim. A word that one of the film's own titles has too says
// nothing.
func NamesCinema(name string, titles ...string) bool {
	switch info := Parse(name); {
	case info.Source == core.SourceCam, info.Source == core.SourceScreener:
		return true
	}
	words := func(s string) string {
		return " " + strings.Join(strings.FieldsFunc(strings.ToUpper(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }), " ") + " "
	}
	has := words(name)
	return slices.ContainsFunc(cinemaWords, func(word string) bool {
		word = " " + word + " "
		return strings.Contains(has, word) && !slices.ContainsFunc(titles, func(title string) bool { return strings.Contains(words(title), word) })
	})
}
