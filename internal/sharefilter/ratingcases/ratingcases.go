// Package ratingcases is what the tests of the rating rule ask, and what the
// right answer is. It repeats nothing of internal/sharefilter: a reader who
// disagrees with an answer should disagree with this file first.
package ratingcases

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/braedonsaunders/ether/internal/contentrating"
)

// Values are what a share or an app can name.
var Values = []string{"G", "PG", "PG-13", "R", "NC-17", "TV-Y", "TV-Y7", "TV-G", "TV-PG", "TV-14", "TV-MA", "NR", "None", "18", "de/18", "gb/15", "X", "nc17", "Rated R"}

// Lists are Values as a share sends more than one.
var Lists = []string{"R%2CNC-17", "TV-MA%2CNC-17", "TV-MA%2CNC-17%2CR%2CX%2CNR", "G%2CPG%2CPG-13"}

// american is every American rating, and its level: 1 for all ages, 5 for adults.
var american = map[string]int{
	"G": 1, "TVG": 1, "TVY": 1, "APPROVED": 1, "PASSED": 1,
	"PG": 2, "TVPG": 2, "TVY7": 2, "TVY7FV": 2, "GP": 2,
	"PG13": 3, "TV14": 3,
	"R": 4, "TVMA": 4, "RESTRICTED": 4,
	"NC17": 5, "X": 5, "XXX": 5, "RX": 5, "TVX": 5, "AO": 5, "ADULTSONLY": 5,
}

// Spelled is Stored in capitals, in small letters and between spaces, too.
func Spelled() []string {
	var out []string
	for _, rating := range Stored() {
		for _, form := range []string{rating, strings.ToLower(rating), strings.ToUpper(rating), " " + rating + " "} {
			if !slices.Contains(out, form) {
				out = append(out, form)
			}
		}
	}
	return out
}

// Stored is every rating of the tables with and without its country, plain
// ages, other spellings, and what sources send besides.
func Stored() []string {
	seen := map[string]bool{}
	var out []string
	add := func(rating string) {
		if !seen[rating] {
			seen[rating] = true
			out = append(out, rating)
		}
	}
	for level := contentrating.Unrated; level <= contentrating.Adult; level++ {
		for _, label := range slices.Concat(contentrating.Equivalents(level), contentrating.OverrideLabelsForLevel(level)) {
			add(label)
			if _, bare, ok := strings.Cut(label, "/"); ok {
				add(bare)
				add("us/" + bare)
			}
		}
	}
	for age := range 22 {
		for _, form := range []string{"%d", "%d+", "+%d", "de/%d", "us/%d", "Rated %d"} {
			add(fmt.Sprintf(form, age))
		}
	}
	for _, rating := range []string{"G", "TV-G", "TV-Y", "Approved", "Passed", "PG", "TV-PG", "TV-Y7", "TV-Y7-FV", "GP", "PG-13", "TV-14", "R", "TV-MA", "NC-17", "X", "TV-X", "AO", "Restricted", "Adults Only"} {
		for _, form := range []string{rating, "us/" + rating, "Rated " + rating, "Rated " + rating + " for violence", "rated-" + rating} {
			add(form)
			add(strings.ToLower(form))
			add(strings.ReplaceAll(form, "-", ""))
			add(strings.ReplaceAll(form, "-", " "))
			add(strings.ReplaceAll(form, "-", "_"))
			add(strings.ReplaceAll(form, "-", "."))
		}
	}
	for _, odd := range []string{"", " ", "NR", "Unrated", "not rated", "Not-Rated", "N/A", "?", "XXX", "PH X", "U/A 16+", "us-ca/R", "xx/18", "zz/unknown", "/18", "18/", "R+", "Exempt from rating", "R for language", "NC - 17", "TV - MA", "Rx",
		"Rx - Hentai", "R+ - Mild Nudity", "R - 17+ (violence & profanity)", "PG-13 - Teens 13 or older", "PG - Children", "G - All Ages", "Q - Unknown", "PG‑13"} {
		add(odd)
	}
	return out
}

// LeftOut says whether "not value" leaves a stored rating out, when nothing
// else is known of the title.
//
// The same rating is out, however it is spelled. If the value is American, a
// rating of the same level is out unless it is an American rating, too; for
// TV-MA the adult level is out with it. The adult level is one: any of its
// ratings is out for any other. NR leaves out every rating without a level in
// the tables, "Rated R" with them.
func LeftOut(value, rating string) bool {
	return LeftOutAt(value, rating, 0)
}

// Level is what a rating says, 0 for nothing.
func Level(rating string) int {
	word, rated := plain(rating)
	if american[word] != 0 {
		return american[word]
	} else if rated {
		return ages[word]
	}
	return int(contentrating.EnforceLevelOf(rating))
}

// LeftOutAt is LeftOut for a title with a level given beside its rating, 0 for
// none.
func LeftOutAt(value, rating string, beside int) bool {
	value, _ = plain(value)
	word, _ := plain(rating)
	if value == "NR" || value == "NONE" {
		return beside == 0 && contentrating.EnforceLevelOf(rating) == 0 || slices.Contains([]string{"NR", "NOTRATED", "UNRATED", "N/A"}, word)
	}
	if word == value || word == "RESTRICTED" && value == "R" {
		return true
	}
	limit, level := american[value], cmp.Or(beside, Level(rating))
	if limit == 0 {
		return false
	}
	if own := american[word]; own == 5 {
		level = 5
	} else if own != 0 {
		return false // an American rating stands for itself
	}
	return level != 0 && (level == limit || value == "TVMA" && level == 5)
}

var ages = func() map[string]int {
	out := map[string]int{}
	for age := range 22 {
		out[fmt.Sprint(age)] = int(contentrating.AgeLevel(age))
	}
	return out
}()

// plain takes the spelling, "us/" and a reason ("Rated … for", "… - ") off a
// rating.
func plain(rating string) (word string, rated bool) {
	if front, _, ok := strings.Cut(rating, " - "); ok {
		if word, _ := plain(front); american[word] != 0 {
			return word, true
		}
	}
	word = strings.Map(func(r rune) rune {
		if strings.ContainsRune(" -_.+", r) {
			return -1
		}
		return unicode.ToUpper(r)
	}, rating)
	word = strings.TrimPrefix(word, "US/")
	if rest, ok := strings.CutPrefix(word, "RATED"); ok {
		word, _, _ = strings.Cut(rest, "FOR")
		return word, true
	}
	return word, false
}
