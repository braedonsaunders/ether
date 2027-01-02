package sharefilter

import (
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/contentrating"
)

// A list of ratings leaves titles out ("not NC-17") or lets them in ("only
// G and PG"). Both are decided here, in SQL for pages, totals and pictures and
// in Go for one title, for the catalogue and for plugin libraries.
//
// WHAT IS LEFT OUT. A stored rating stays out when one of these is true of a
// value in the list:
//
//  1. It is the same rating. Capitals, spaces, hyphens, dots, underscores and
//     plus signs don't count, nor does "us/" or "Rated" before it: "NC17",
//     "us/NC-17" and "Rated NC-17 for violence" are NC-17. So does a reason
//     behind a hyphen, as anime lists write it: "R - 17+ (violence)" is R, and
//     their "Rx - Hentai" is of the adult level.
//  2. The value is American and the stored rating is another country's, or
//     names no country ("de/16", "16+"), and both have the same level. For
//     TV-MA the level above counts as well, because American television has
//     nothing above TV-MA.
//  3. The value is NC-17, TV-MA, X, AO or TV-X and the stored rating is of the
//     adult level, American or not.
//  4. The value is NR and the stored rating has no level.
//
// The other American ratings stand for themselves: "not R" leaves PG-13 and
// TV-MA in, and "not NC-17" leaves TV-MA and films without a rating in.
//
// WHAT IS LET IN is narrower: the rating as it is written, a rating stored
// with another country before it and the same level, and for NR a film without
// a rating. Where the two readings differ the title stays out.

// ratingAliases are words sources write for an American rating.
var ratingAliases = map[string][]string{"r": {"restricted"}, "ao": {"adultsonly"}, "x": {"xxx", "rx"}}

// RatingList is what a list of ratings leaves out, in the terms SQL and Go
// share. All words are folded, see foldRating.
type RatingList struct {
	named   []string // the values as given
	words   []string // American spellings and what this release knows a level of
	reasons []string // how an American rating with a reason behind it begins
	levels  []int    // levels that count for ratings outside ownWords
	unrated bool
}

// ownWords are the American ratings that only their own name leaves out.
var ownWords = func() []string {
	var out []string
	for _, level := range contentrating.Levels {
		if level == contentrating.Adult {
			continue
		}
		for _, key := range contentrating.USKeys(level) {
			out = append(out, key, "us/"+key, "rated"+key)
			out = append(out, apart(key)...)
		}
	}
	return out
}()

// NewRatingList reads the values of a list once, for many titles.
func NewRatingList(values []string) RatingList {
	var out RatingList
	american := func(key string) {
		for _, word := range append([]string{key}, ratingAliases[key]...) {
			out.words = append(out.words, word, "us/"+word, "rated"+word)
			out.reasons = append(out.reasons, "rated"+word+"for", word+"|")
			out.words = append(out.words, apart(word)...)
		}
	}
	for _, value := range values {
		value = strings.TrimSpace(value)
		if isNR(value) || strings.EqualFold(value, "N/A") || contentrating.IsNotRated(value) {
			out.unrated = true
			out.words = append(out.words, "nr", "notrated", "unrated", "n/a")
			continue
		}
		for _, key := range foldedForms(value) {
			out.named = append(out.named, key, "us/"+key, "rated"+key)
		}
		plain, _, _ := strings.Cut(foldRating(value), "|")
		if rest, ok := strings.CutPrefix(plain, "rated"); ok {
			plain = rest
		}
		plain = strings.TrimPrefix(plain, "us/")
		level := contentrating.EnforceLevelOf(value)
		country, _, _ := strings.Cut(contentrating.Parse(value).Country, "-")
		for _, l := range contentrating.Levels {
			if slices.Contains(contentrating.USKeys(l), plain) {
				country, level = "US", l
			}
		}
		if country != "US" || level == contentrating.Unrated {
			continue
		}
		american(plain)
		levels := []contentrating.Level{level}
		if plain == "tvma" {
			levels = append(levels, contentrating.Adult)
		}
		for _, l := range levels {
			out.levels = append(out.levels, int(l))
			if l == contentrating.Adult {
				for _, key := range contentrating.USKeys(l) {
					american(key)
				}
			}
			for _, label := range contentrating.OverrideLabelsForLevel(l) {
				out.words = append(out.words, foldedForms(label)...)
			}
			for age := range 22 {
				if contentrating.AgeLevel(age) == l {
					out.words = append(out.words, "rated"+strconv.Itoa(age))
				}
			}
		}
	}
	for _, list := range []*[]string{&out.named, &out.words, &out.reasons} {
		slices.Sort(*list)
		*list = slices.Compact(*list)
	}
	slices.Sort(out.levels)
	out.levels = slices.Compact(out.levels)
	return out
}

// RatingsOutSQL is true for a row whose rating the list leaves out. rating is
// a stored rating without outer spaces in lower case, level its stored level.
func RatingsOutSQL(rating, level string, values []string) (string, []any) {
	list := NewRatingList(values)
	folded := foldRatingSQL(rating)
	// Most rows have no rating or stand on a level that no value of the list has, so the
	// spelling, which costs most, is read last. A row without a rating has no spelling.
	var parts []string
	if len(list.levels) > 0 {
		levels := make([]string, len(list.levels))
		for i, l := range list.levels {
			levels[i] = strconv.Itoa(l)
		}
		parts = append(parts, "("+level+" IN ("+strings.Join(levels, ",")+") AND "+folded+" NOT IN ("+strings.Join(quoted(ownWords), ",")+"))")
	}
	var spelled []string
	var args []any
	in := quoted(list.words)
	for _, value := range list.named {
		in = append(in, "?")
		args = append(args, value)
	}
	if len(in) > 0 {
		spelled = append(spelled, folded+" IN ("+strings.Join(in, ",")+")")
	}
	if len(list.reasons) > 0 {
		reasons := make([]string, len(list.reasons))
		for i, prefix := range list.reasons {
			reasons[i] = folded + " LIKE '" + prefix + "%'"
		}
		spelled = append(spelled, "(("+rating+" LIKE 'rated%' OR "+rating+" LIKE '% - %') AND ("+strings.Join(reasons, " OR ")+"))")
	}
	if len(spelled) > 0 {
		one := strings.Join(spelled, " OR ")
		if !slices.Contains(list.named, "") {
			one = rating + "<>'' AND (" + one + ")"
		}
		parts = append(parts, "("+one+")")
	}
	if list.unrated {
		parts = append(parts, level+"=0")
	}
	if len(parts) == 0 {
		return "1=0", nil
	}
	return "(" + strings.Join(parts, " OR ") + ")", args
}

// RatingsOut is RatingsOutSQL for one title.
func RatingsOut(rating, enforcement string, values []string) bool {
	return NewRatingList(values).LeavesOut(rating, enforcement)
}

// LeavesOut is RatingsOutSQL for one title. enforcement is its American rating
// by level, or empty.
func (list RatingList) LeavesOut(rating, enforcement string) bool {
	level := int(ratingLevel(rating, enforcement))
	if list.unrated && level == 0 {
		return true
	}
	for _, key := range foldedForms(rating) {
		if slices.Contains(list.named, key) || slices.Contains(list.words, key) ||
			slices.ContainsFunc(list.reasons, func(prefix string) bool { return strings.HasPrefix(key, prefix) }) {
			return true
		}
	}
	return slices.Contains(list.levels, level) && !slices.Contains(ownWords, foldRating(rating))
}

// RatingsInSQL is true for a row whose rating the list lets in.
func RatingsInSQL(rating, level string, values []string) (string, []any) {
	without := "(" + rating + "='' OR " + foldRatingSQL(rating) + " IN ('nr','notrated','unrated'))"
	foreign := "(" + without + " OR (" + rating + " LIKE '%/%' AND " + rating + "<>'n/a' AND " +
		rating + " NOT LIKE 'us/%' AND " + rating + " NOT LIKE 'us-__/%'))"
	var parts []string
	var args []any
	for _, value := range values {
		value = strings.TrimSpace(value)
		if isNR(value) {
			parts = append(parts, "("+without+" AND "+level+"=0)")
			continue
		}
		clause := rating + "=?"
		args = append(args, strings.ToLower(value))
		if levels, labels := letInByLevel(value); len(levels) > 0 {
			match := level + " IN (" + strings.TrimSuffix(strings.Repeat("?,", len(levels)), ",") + ")"
			for _, l := range levels {
				args = append(args, int(l))
			}
			if len(labels) > 0 {
				// Labels whose level this release knows and the stored one may not.
				match = "(" + match + " OR (" + level + "=0 AND " + rating + " IN (" + strings.Join(quoted(labels), ",") + ")))"
			}
			clause = "(" + clause + " OR (" + foreign + " AND " + match + "))"
		}
		parts = append(parts, clause)
	}
	if len(parts) == 0 {
		return "1=0", nil
	}
	return "(" + strings.Join(parts, " OR ") + ")", args
}

// RatingsIn is RatingsInSQL for one title.
func RatingsIn(rating, enforcement string, values []string) bool {
	have := strings.TrimSpace(rating)
	level := ratingLevel(rating, enforcement)
	without := have == "" || contentrating.IsNotRated(have)
	country, _, _ := strings.Cut(contentrating.Parse(have).Country, "-")
	foreign := without || strings.Contains(have, "/") && country != "US"
	for _, value := range values {
		value = strings.TrimSpace(value)
		if isNR(value) {
			if without && level == contentrating.Unrated && enforcement == "" {
				return true
			}
			continue
		}
		if strings.EqualFold(have, value) {
			return true
		}
		if levels, _ := letInByLevel(value); foreign && slices.Contains(levels, level) {
			return true
		}
	}
	return false
}

// letInByLevel is what an American value lets in of other countries.
func letInByLevel(value string) (levels []contentrating.Level, labels []string) {
	level := contentrating.EnforceLevelOf(value)
	if level == contentrating.Unrated || contentrating.Parse(value).Country != "US" {
		return nil, nil
	}
	levels = []contentrating.Level{level}
	if strings.EqualFold(value, "TV-MA") {
		levels = append(levels, contentrating.Adult)
	}
	for _, l := range levels {
		labels = append(labels, contentrating.OverrideLabelsForLevel(l)...)
	}
	return levels, labels
}

func ratingLevel(rating, enforcement string) contentrating.Level {
	if level := contentrating.EnforceLevelOf(enforcement); level != contentrating.Unrated {
		return level
	}
	return contentrating.EnforceLevelOf(rating)
}

func isNR(value string) bool {
	return strings.EqualFold(value, "None") || strings.EqualFold(value, "NR")
}

// " - " stands before a reason and stays visible.
var ratingFold = strings.NewReplacer(" - ", "|", " ", "", "-", "", "_", "", ".", "", "+", "")

// foldRating takes the spelling out of a rating, and is foldRatingSQL.
func foldRating(rating string) string {
	return ratingFold.Replace(strings.ToLower(strings.TrimSpace(rating)))
}

// apart is "nc|17" for "nc17": "NC - 17" is one rating without a reason.
func apart(key string) []string {
	for _, board := range []string{"nc", "pg", "tv"} {
		if rest, ok := strings.CutPrefix(key, board); ok && rest != "" {
			return []string{board + "|" + rest}
		}
	}
	return nil
}

// foldedForms adds the form of a database that lowers only A to Z.
func foldedForms(rating string) []string {
	folded := foldRating(rating)
	ascii := ratingFold.Replace(strings.Map(func(r rune) rune {
		if 'A' <= r && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}, strings.TrimSpace(rating)))
	if ascii == folded {
		return []string{folded}
	}
	return []string{folded, ascii}
}

func foldRatingSQL(rating string) string {
	rating = "REPLACE(" + rating + ",' - ','|')"
	for _, sign := range []string{" ", "-", "_", ".", "+"} {
		rating = "REPLACE(" + rating + ",'" + sign + "','')"
	}
	return rating
}

func quoted(words []string) []string {
	out := make([]string, len(words))
	for i, word := range words {
		out[i] = "'" + strings.ReplaceAll(word, "'", "''") + "'"
	}
	return out
}
